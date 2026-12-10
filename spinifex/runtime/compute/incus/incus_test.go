package incus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testID      = "i-0123456789abcdef0"
	testName    = "spx-i-0123456789abcdef0"
	testFP      = "a1b2c3d4e5f6a7b8"
	testProject = "lab"
)

type fakeContainer struct {
	status  string
	config  map[string]string
	devices []string
}

// fakeDaemon models the parts of the incus CLI the client uses. fail makes a
// subcommand exit non-zero; hang makes it block until its deadline. For a
// hung init, finishLate also creates the container and leaves its operation
// running, as a daemon does after the client gives up.
type fakeDaemon struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	ops        []listedOperation
	fail       map[string]bool
	hang       map[string]bool
	garbled    map[string]bool
	finishLate bool
	calls      [][]string
	images     []listedImage
}

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{
		containers: map[string]*fakeContainer{},
		fail:       map[string]bool{},
		hang:       map[string]bool{},
		garbled:    map[string]bool{},
		images:     []listedImage{{Fingerprint: testFP + "00", Architecture: "aarch64", Type: "container"}},
	}
}

func (f *fakeDaemon) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	if len(args) < 3 || args[0] != "--project" || args[1] != testProject {
		return nil, []byte("missing project"), errors.New("exit status 1")
	}
	args = args[2:]
	sub := args[0]
	if args[0] == "project" || args[0] == "storage" || args[0] == "image" {
		sub = args[0] + " " + args[1]
	}
	if args[0] == "config" || args[0] == "operation" {
		sub = args[0] + " " + args[1]
		if args[0] == "config" {
			sub += " " + args[2]
		}
	}

	f.mu.Lock()
	hang, fail, garbled := f.hang[sub], f.fail[sub], f.garbled[sub]
	f.mu.Unlock()
	if hang {
		if sub == "init" && f.finishLate {
			f.apply(args)
			f.mu.Lock()
			f.ops = append(f.ops, listedOperation{Status: "Running", Resources: map[string][]string{
				"instances": {"/1.0/instances/" + strings.TrimPrefix(args[2], "local:") + "?project=" + testProject},
			}})
			f.mu.Unlock()
		}
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	if fail {
		return nil, []byte("Error: injected " + sub + " failure"), errors.New("exit status 1")
	}
	if garbled {
		return []byte("not json"), nil, nil
	}
	out, err := f.apply(args)
	if err != nil {
		return nil, []byte("Error: " + err.Error()), errors.New("exit status 1")
	}
	return out, nil, nil
}

func (f *fakeDaemon) apply(args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch args[0] {
	case "list":
		want := strings.TrimSuffix(strings.TrimPrefix(args[2], "^"), "$")
		listed := []listedInstance{}
		for name, c := range f.containers {
			if name == want {
				listed = append(listed, listedInstance{Name: name, Status: c.status, Config: c.config})
			}
		}
		return json.Marshal(listed)
	case "operation":
		return json.Marshal(append([]listedOperation{}, f.ops...))
	case "image":
		if args[1] != "list" || args[2] != "local:"+testFP || args[3] != "--format" || args[4] != "json" {
			return nil, errors.New("image not found")
		}
		return json.Marshal(append([]listedImage{}, f.images...))
	case "project", "storage":
		want := map[string]string{"project": testProject, "storage": "default"}[args[0]]
		if args[1] != "show" || args[2] != "local:"+want {
			return nil, fmt.Errorf("%s not found", args[0])
		}
		return []byte("name: " + want), nil
	case "init":
		name := strings.TrimPrefix(args[2], "local:")
		if _, ok := f.containers[name]; ok {
			return nil, errors.New("instance already exists")
		}
		cfg := map[string]string{}
		for i, a := range args {
			if a == "-c" {
				k, v, _ := strings.Cut(args[i+1], "=")
				cfg[k] = v
			}
		}
		f.containers[name] = &fakeContainer{status: "Stopped", config: cfg}
		return nil, nil
	case "config":
		c, ok := f.containers[strings.TrimPrefix(args[3], "local:")]
		if !ok {
			return nil, errors.New("not found")
		}
		c.devices = append(c.devices, strings.Join(args[4:], " "))
		return nil, nil
	case "start":
		c, ok := f.containers[strings.TrimPrefix(args[1], "local:")]
		if !ok {
			return nil, errors.New("not found")
		}
		c.status = "Running"
		return nil, nil
	case "stop":
		c, ok := f.containers[strings.TrimPrefix(args[2], "local:")]
		if !ok {
			return nil, errors.New("not found")
		}
		c.status = "Stopped"
		return nil, nil
	case "delete":
		name := strings.TrimPrefix(args[2], "local:")
		if _, ok := f.containers[name]; !ok {
			return nil, errors.New("not found")
		}
		delete(f.containers, name)
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %v", args)
}

func (f *fakeDaemon) put(name, status, owner string) {
	cfg := map[string]string{}
	if owner != "" {
		cfg[ownerKey] = owner
	}
	f.containers[name] = &fakeContainer{status: status, config: cfg}
}

func (f *fakeDaemon) subcommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	subs := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		subs = append(subs, c[2])
	}
	return subs
}

func (f *fakeDaemon) called(sub string) bool {
	for _, s := range f.subcommands() {
		if s == sub {
			return true
		}
	}
	return false
}

func testConfig() Config {
	return Config{
		Project:          testProject,
		Pool:             "default",
		ImageFingerprint: testFP,
		GPU:              "pci=0000:5e:00.0",
		NvidiaRuntime:    true,
		OpTimeout:        200 * time.Millisecond,
	}
}

func newTestClient(t *testing.T, f *fakeDaemon) *Client {
	t.Helper()
	c, err := New(testConfig(), f)
	require.NoError(t, err)
	return c
}

func labSpec() Spec { return Spec{InstanceID: testID, VCPUs: 1, MemoryMiB: 4096} }

func TestNew_RejectsUnsafeConfig(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"remote image":       func(c *Config) { c.ImageFingerprint = "images:ubuntu/26.04" },
		"alias image":        func(c *Config) { c.ImageFingerprint = "noble26" },
		"empty project":      func(c *Config) { c.Project = "" },
		"empty pool":         func(c *Config) { c.Pool = "" },
		"gpu option":         func(c *Config) { c.GPU = "pci=0000:5e:00.0,uid=0" },
		"empty gpu":          func(c *Config) { c.GPU = "" },
		"no timeout":         func(c *Config) { c.OpTimeout = 0 },
		"project with colon": func(c *Config) { c.Project = "local:lab" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			mutate(&cfg)
			_, err := New(cfg, newFakeDaemon())
			assert.Error(t, err)
		})
	}
}

func TestCreate_HappyPath(t *testing.T) {
	f := newFakeDaemon()
	c := newTestClient(t, f)

	obs, err := c.Create(context.Background(), labSpec())
	require.NoError(t, err)
	assert.True(t, obs.Running())
	assert.Equal(t, Owned, obs.Presence)

	ct := f.containers[testName]
	require.NotNil(t, ct)
	assert.Equal(t, map[string]string{
		"security.privileged": "false",
		"nvidia.runtime":      "true",
		"limits.cpu":          "1",
		"limits.memory":       "4096MiB",
		ownerKey:              testID,
	}, ct.config)
	assert.Equal(t, []string{"gpu0 gpu gputype=physical pci=0000:5e:00.0"}, ct.devices)

	assert.Equal(t, []string{"list", "init", "config", "start", "list"}, f.subcommands())
	for _, call := range f.calls {
		assert.Equal(t, []string{"--project", testProject}, call[:2])
	}
	init := f.calls[1]
	assert.Equal(t, []string{"init", "local:" + testFP, "local:" + testName, "--no-profiles", "--storage", "default"}, init[2:8])
	assert.Contains(t, init, "--no-profiles")
	assert.NotContains(t, strings.Join(init, " "), "--network")
}

// The client reports running only from the daemon's own status.
func TestCreate_StartedButNotReportedRunning(t *testing.T) {
	f := newFakeDaemon()
	c := newTestClient(t, f)
	c.run = runnerFunc(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		out, errOut, err := f.Run(ctx, args...)
		if args[2] == "start" {
			f.containers[testName].status = "Stopped"
		}
		return out, errOut, err
	})

	obs, err := c.Create(context.Background(), labSpec())
	require.ErrorIs(t, err, ErrNotRunning)
	assert.Equal(t, Owned, obs.Presence)
	assert.False(t, obs.Running())
}

func TestCreate_PartialCreateLeavesOwnedForCleanup(t *testing.T) {
	f := newFakeDaemon()
	f.fail["config device add"] = true
	c := newTestClient(t, f)

	obs, err := c.Create(context.Background(), labSpec())
	require.Error(t, err)
	assert.False(t, IsUncertain(err))
	assert.Equal(t, Owned, obs.Presence, "the caller learns a container exists")
	assert.False(t, f.called("start"))

	require.NoError(t, c.Delete(context.Background(), testID))
	assert.NotContains(t, f.containers, testName)
}

func TestCreate_StartErrorAndTimeout(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		f := newFakeDaemon()
		f.fail["start"] = true
		c := newTestClient(t, f)

		obs, err := c.Create(context.Background(), labSpec())
		require.Error(t, err)
		assert.False(t, IsUncertain(err))
		assert.Contains(t, err.Error(), "injected start failure")
		assert.Equal(t, Owned, obs.Presence)
		require.NoError(t, c.Delete(context.Background(), testID))
	})
	t.Run("timeout", func(t *testing.T) {
		f := newFakeDaemon()
		f.hang["start"] = true
		c := newTestClient(t, f)

		started := time.Now()
		obs, err := c.Create(context.Background(), labSpec())
		require.Error(t, err)
		assert.True(t, IsUncertain(err))
		assert.Less(t, time.Since(started), 2*time.Second, "the call is bounded")
		assert.Equal(t, Owned, obs.Presence)
		assert.False(t, obs.Running())
	})
}

// A create the client gave up on can still finish on the daemon. Until its
// operation ends the outcome stays unsettled, even if the name looks absent.
func TestCreate_TimedOutInitStaysUncertainUntilSettled(t *testing.T) {
	f := newFakeDaemon()
	f.hang["init"] = true
	f.finishLate = true
	c := newTestClient(t, f)

	obs, err := c.Create(context.Background(), labSpec())
	require.Error(t, err)
	assert.True(t, IsUncertain(err))
	assert.Equal(t, Unknown, obs.Presence, "an uncertain create never reads as absent")

	_, settled, err := c.Settle(context.Background(), testID)
	require.NoError(t, err)
	assert.False(t, settled, "an operation still runs on the instance")

	f.mu.Lock()
	f.ops[0].Status = "Success"
	f.mu.Unlock()
	obs, settled, err = c.Settle(context.Background(), testID)
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, Owned, obs.Presence, "the late create is found and owned")
	require.NoError(t, c.Delete(context.Background(), testID))
}

func TestSettle_IgnoresOtherInstancesOperations(t *testing.T) {
	f := newFakeDaemon()
	f.ops = []listedOperation{
		{Status: "Running", Resources: map[string][]string{"instances": {"/1.0/instances/" + testName + "1?project=lab"}}},
		{Status: "Running", Resources: map[string][]string{"instances": {"/1.0/instances/other"}}},
	}
	c := newTestClient(t, f)

	obs, settled, err := c.Settle(context.Background(), testID)
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, Absent, obs.Presence)
}

func TestCreate_RefusesForeignAndExisting(t *testing.T) {
	for name, owner := range map[string]string{"unmarked": "", "other instance": "i-0fedcba987654321"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDaemon()
			f.put(testName, "Running", owner)
			c := newTestClient(t, f)

			_, err := c.Create(context.Background(), labSpec())
			require.ErrorIs(t, err, ErrForeign)
			assert.Equal(t, []string{"list"}, f.subcommands(), "nothing but the inspection ran")
		})
	}
	t.Run("owned", func(t *testing.T) {
		f := newFakeDaemon()
		f.put(testName, "Running", testID)
		c := newTestClient(t, f)
		_, err := c.Create(context.Background(), labSpec())
		require.ErrorIs(t, err, ErrExists)
		assert.Equal(t, []string{"list"}, f.subcommands())
	})
}

func TestForeignObjectIsNeverStoppedOrDeleted(t *testing.T) {
	f := newFakeDaemon()
	f.put(testName, "Running", "")
	c := newTestClient(t, f)

	_, err := c.Stop(context.Background(), testID)
	require.ErrorIs(t, err, ErrForeign)
	require.ErrorIs(t, c.Delete(context.Background(), testID), ErrForeign)
	assert.False(t, f.called("stop"))
	assert.False(t, f.called("delete"))
	assert.Equal(t, "Running", f.containers[testName].status)
}

// A presence outside the known set never reads as absent, owned or foreign.
func TestPresenceString_UnknownByDefault(t *testing.T) {
	assert.Equal(t, "unknown", Unknown.String())
	assert.Equal(t, "unknown", Presence(99).String())
}

// A failed or unreadable inspection is an error and never absence, so no
// cleanup decision rests on it.
func TestUninspectable(t *testing.T) {
	for name, set := range map[string]func(*fakeDaemon){
		"list fails":   func(f *fakeDaemon) { f.fail["list"] = true },
		"list hangs":   func(f *fakeDaemon) { f.hang["list"] = true },
		"list garbled": func(f *fakeDaemon) { f.garbled["list"] = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDaemon()
			f.put(testName, "Running", testID)
			set(f)
			c := newTestClient(t, f)

			obs, err := c.Inspect(context.Background(), testID)
			require.Error(t, err)
			assert.Equal(t, Unknown, obs.Presence)
			require.Error(t, c.Delete(context.Background(), testID))
			_, err = c.Stop(context.Background(), testID)
			require.Error(t, err)
			_, err = c.Create(context.Background(), labSpec())
			require.Error(t, err)
			assert.False(t, f.called("delete"))
			assert.False(t, f.called("stop"))
			assert.False(t, f.called("init"))
		})
	}
}

func TestDelete_ConfirmsAbsenceAndRepeats(t *testing.T) {
	f := newFakeDaemon()
	c := newTestClient(t, f)
	_, err := c.Create(context.Background(), labSpec())
	require.NoError(t, err)

	obs, err := c.Stop(context.Background(), testID)
	require.NoError(t, err)
	assert.Equal(t, "Stopped", obs.Status)

	require.NoError(t, c.Delete(context.Background(), testID))
	require.NoError(t, c.Delete(context.Background(), testID), "a second cleanup finds it absent")
	obs, err = c.Stop(context.Background(), testID)
	require.NoError(t, err)
	assert.Equal(t, Absent, obs.Presence)
	assert.Equal(t, 1, strings.Count(strings.Join(f.subcommands(), " "), "delete"))
}

func TestDelete_NotConfirmedIsAnError(t *testing.T) {
	t.Run("still present", func(t *testing.T) {
		f := newFakeDaemon()
		f.put(testName, "Stopped", testID)
		c := newTestClient(t, f)
		c.run = runnerFunc(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			if args[2] == "delete" {
				return nil, nil, nil
			}
			return f.Run(ctx, args...)
		})
		err := c.Delete(context.Background(), testID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "still owned")
	})
	t.Run("delete times out", func(t *testing.T) {
		f := newFakeDaemon()
		f.put(testName, "Stopped", testID)
		f.hang["delete"] = true
		c := newTestClient(t, f)
		err := c.Delete(context.Background(), testID)
		require.Error(t, err)
		assert.True(t, IsUncertain(err))
	})
}

func TestInvalidInstanceIDNeverReachesIncus(t *testing.T) {
	f := newFakeDaemon()
	c := newTestClient(t, f)
	for _, id := range []string{"", "i-XYZ", "i-0123;rm", "../i-0123456789abcdef0"} {
		_, err := c.Inspect(context.Background(), id)
		assert.Error(t, err, id)
		assert.Error(t, c.Delete(context.Background(), id), id)
	}
	assert.Empty(t, f.calls)
}

type runnerFunc func(ctx context.Context, args ...string) ([]byte, []byte, error)

func (r runnerFunc) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	return r(ctx, args...)
}

func TestReady_ChecksProjectPoolAndImage(t *testing.T) {
	d := newFakeDaemon()
	c := newTestClient(t, d)
	require.NoError(t, c.Ready(context.Background()))
	assert.Equal(t, []string{"project", "storage", "image"}, d.subcommands())

	for _, sub := range []string{"project show", "storage show", "image list"} {
		d := newFakeDaemon()
		d.fail[sub] = true
		require.Error(t, newTestClient(t, d).Ready(context.Background()), sub)

		d = newFakeDaemon()
		d.hang[sub] = true
		err := newTestClient(t, d).Ready(context.Background())
		require.Error(t, err, sub)
		assert.True(t, IsUncertain(err), sub)
	}
}

func TestReady_RequiresOneLocalContainerImageOfTheConfiguredArch(t *testing.T) {
	arm := listedImage{Fingerprint: testFP + "00", Architecture: "aarch64", Type: "container"}
	cfg := testConfig()
	cfg.ImageArch = "aarch64"

	d := newFakeDaemon()
	c, err := New(cfg, d)
	require.NoError(t, err)
	require.NoError(t, c.Ready(context.Background()))
	assert.Contains(t, d.calls, []string{"--project", testProject, "image", "list", "local:" + testFP, "--format", "json"})

	vm := arm
	vm.Type = "virtual-machine"
	x86 := arm
	x86.Architecture = "x86_64"
	other := arm
	other.Fingerprint = "ffff" + testFP
	for name, images := range map[string][]listedImage{
		"no image":          {},
		"two images":        {arm, arm},
		"virtual-machine":   {vm},
		"x86_64 image":      {x86},
		"other fingerprint": {other},
	} {
		d := newFakeDaemon()
		d.images = images
		c, err := New(cfg, d)
		require.NoError(t, err)
		assert.Error(t, c.Ready(context.Background()), name)
	}

	d = newFakeDaemon()
	d.garbled["image list"] = true
	c, err = New(cfg, d)
	require.NoError(t, err)
	assert.Error(t, c.Ready(context.Background()), "an unreadable list is not a ready image")

	// Without a configured architecture only the type is checked.
	d = newFakeDaemon()
	d.images = []listedImage{x86}
	require.NoError(t, newTestClient(t, d).Ready(context.Background()))
}
