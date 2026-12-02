package selinux

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// fakeLabeler keeps labels in memory and records every relabel in order.
type fakeLabeler struct {
	active bool
	mu     sync.Mutex
	labels map[string]string
	sets   []string
	failOn map[string]bool
	// readErr is the error FileLabel returns for a path.
	readErr map[string]error
}

var _ Labeler = (*fakeLabeler)(nil)

func newFakeLabeler(active bool) *fakeLabeler {
	return &fakeLabeler{active: active, labels: map[string]string{}, failOn: map[string]bool{}}
}

func (f *fakeLabeler) Active() bool { return f.active }

func (f *fakeLabeler) FileLabel(path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.readErr[path]; err != nil {
		return "", err
	}
	l, ok := f.labels[path]
	if !ok {
		return "", os.ErrNotExist
	}
	return l, nil
}

func (f *fakeLabeler) SetFileLabel(path, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOn[path] {
		return errors.New("relabel refused")
	}
	f.labels[path] = label
	f.sets = append(f.sets, path+"="+label)
	return nil
}

func (f *fakeLabeler) StartLabelled(*exec.Cmd, string) error { return errors.New("not used") }

// procWith writes a fake /proc with one process per label.
func procWith(t *testing.T, labels ...string) string {
	t.Helper()
	root := t.TempDir()
	for i, l := range labels {
		dir := filepath.Join(root, strconv.Itoa(100+i), "attr")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "current"), []byte(l+"\x00"), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "self"), 0o755))
	return root
}

// sequence returns an intn that yields vals in order, then repeats the last.
func sequence(vals ...int) func(int) int {
	var mu sync.Mutex
	i := 0
	return func(int) int {
		mu.Lock()
		defer mu.Unlock()
		v := vals[min(i, len(vals)-1)]
		i++
		return v
	}
}

func newTestAllocator(t *testing.T, l *fakeLabeler, proc string, objects ...Object) *Allocator {
	t.Helper()
	return NewAllocator(l, filepath.Join(t.TempDir(), "pairs.lock"), proc, func() ([]Object, error) { return objects, nil })
}

func TestParseLabel_ReadsBackTheLabelsItBuilds(t *testing.T) {
	p := Pair{Lo: 7, Hi: 1023}
	for label, wantType := range map[string]string{
		ProcessLabel(p): ProcessType,
		ImageLabel(p):   ImageType,
		RunDirLabel(p):  RunDirType,
	} {
		typ, got, ok := ParseLabel(label + "\x00\n")
		require.True(t, ok, label)
		assert.Equal(t, wantType, typ)
		assert.Equal(t, p, got)
	}
}

func TestParseLabel_RefusesLevelsThatAreNotAPair(t *testing.T) {
	for _, label := range []string{
		"system_u:system_r:unconfined_service_t:s0",
		"system_u:object_r:svirt_image_t:" + ClosedLevel,
		"system_u:object_r:svirt_image_t:s0:c2,c1",
		"system_u:object_r:svirt_image_t:s0:c3,c3",
		"system_u:object_r:svirt_image_t:s0:c1,c1024",
		"system_u:object_r:svirt_image_t:s0:c1,c2,c3",
		"system_u:object_r:svirt_image_t:s1:c1,c2",
		"system_u:object_r:svirt_image_t",
		"",
	} {
		_, _, ok := ParseLabel(label)
		assert.False(t, ok, label)
	}
}

func TestClosed_KeepsTheTypeAndTakesTheFullRange(t *testing.T) {
	got, err := Closed(ImageLabel(Pair{Lo: 1, Hi: 2}))
	require.NoError(t, err)
	assert.Equal(t, "system_u:object_r:svirt_image_t:s0:c0.c1023", got)
	_, _, ok := ParseLabel(got)
	assert.False(t, ok, "no guest pair may read as the closed level")

	_, err = Closed("bad")
	assert.Error(t, err)
}

func TestAllocator_InactiveDoesNothing(t *testing.T) {
	l := newFakeLabeler(false)
	obj := filepath.Join(t.TempDir(), "vars.fd")
	l.labels[obj] = ImageLabel(Pair{Lo: 1, Hi: 2})
	a := NewAllocator(l, "/nonexistent/dir/pairs.lock", "/nonexistent/proc",
		func() ([]Object, error) { return []Object{{Path: obj, Owned: true}}, nil })

	p, err := a.Allocate("i-a")
	require.NoError(t, err)
	assert.Equal(t, Pair{}, p)
	require.NoError(t, a.Adopt("i-a", Pair{Lo: 1, Hi: 2}))
	require.NoError(t, a.Release("i-a"))
	require.NoError(t, a.Sweep())
	_, held := a.Held("i-a")
	assert.False(t, held)
	assert.Empty(t, l.sets)

	var nilAlloc *Allocator
	assert.False(t, nilAlloc.Active())
}

func TestAllocator_NeverGivesAPairALiveProcessHolds(t *testing.T) {
	live := Pair{Lo: 3, Hi: 9}
	l := newFakeLabeler(true)
	a := newTestAllocator(t, l, procWith(t, ProcessLabel(live), "system_u:system_r:sshd_t:s0-s0:c0.c1023"))
	a.intn = sequence(3, 9, 9, 3, 4, 5)

	p, err := a.Allocate("i-b")
	require.NoError(t, err)
	assert.Equal(t, Pair{Lo: 4, Hi: 5}, p)
}

func TestAllocator_NeverGivesAPairAnotherOwnerHolds(t *testing.T) {
	l := newFakeLabeler(true)
	a := newTestAllocator(t, l, procWith(t))
	a.intn = sequence(1, 2, 1, 2, 2, 6)

	first, err := a.Allocate("i-a")
	require.NoError(t, err)
	second, err := a.Allocate("i-b")
	require.NoError(t, err)
	assert.Equal(t, Pair{Lo: 1, Hi: 2}, first)
	assert.Equal(t, Pair{Lo: 2, Hi: 6}, second)

	assert.Error(t, a.Adopt("i-c", first), "a pair another guest holds is never adopted")
}

func TestAllocator_ConcurrentAllocationsNeverShareAPair(t *testing.T) {
	l := newFakeLabeler(true)
	a := newTestAllocator(t, l, procWith(t))
	// Every random draw collides, so each allocation falls back to the scan.
	a.intn = func(int) int { return 0 }

	const n = 32
	pairs := make([]Pair, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			p, err := a.Allocate("i-" + strconv.Itoa(i))
			assert.NoError(t, err)
			pairs[i] = p
		})
	}
	wg.Wait()
	seen := map[Pair]bool{}
	for _, p := range pairs {
		assert.False(t, seen[p], "pair %s given twice", p.Level())
		seen[p] = true
	}
}

func TestAllocator_ClosesRetainedFilesBeforeItGivesTheirPairAgain(t *testing.T) {
	old := Pair{Lo: 10, Hi: 20}
	dir := t.TempDir()
	vars, console := filepath.Join(dir, "vars.fd"), filepath.Join(dir, "console.log")
	l := newFakeLabeler(true)
	l.labels[vars] = ImageLabel(old)
	l.labels[console] = ImageLabel(old)
	a := newTestAllocator(t, l, procWith(t), Object{Path: vars, Owned: true}, Object{Path: console, Owned: true})
	// The allocator is forced to draw the old pair first.
	a.intn = sequence(10, 20)

	p, err := a.Allocate("i-b")
	require.NoError(t, err)
	assert.Equal(t, old, p, "the pair is free once its files are closed")
	closed := "system_u:object_r:svirt_image_t:" + ClosedLevel
	assert.Equal(t, closed, l.labels[vars])
	assert.Equal(t, closed, l.labels[console])
	assert.Len(t, l.sets, 2, "both files are closed before the allocation returns")
}

func TestAllocator_KeepsAPairWhoseFileCannotBeClosed(t *testing.T) {
	old := Pair{Lo: 10, Hi: 20}
	vars := filepath.Join(t.TempDir(), "vars.fd")
	l := newFakeLabeler(true)
	l.labels[vars] = ImageLabel(old)
	l.failOn[vars] = true
	a := newTestAllocator(t, l, procWith(t), Object{Path: vars, Owned: true})
	a.intn = sequence(10, 20, 11, 12)

	p, err := a.Allocate("i-b")
	require.NoError(t, err)
	assert.Equal(t, Pair{Lo: 11, Hi: 12}, p)
}

func TestAllocator_NeverGivesAPairAnExportCarries(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "nbd-vol-1.sock")
	l := newFakeLabeler(true)
	l.labels[sock] = ImageLabel(Pair{Lo: 10, Hi: 20})
	a := newTestAllocator(t, l, procWith(t), Object{Path: sock})
	a.intn = sequence(10, 20, 11, 12)

	p, err := a.Allocate("i-b")
	require.NoError(t, err)
	assert.Equal(t, Pair{Lo: 11, Hi: 12}, p)
	assert.Empty(t, l.sets, "the daemon never relabels a file another service owns")
}

func TestAllocator_LeavesFilesOfALiveOrHeldPair(t *testing.T) {
	live, held := Pair{Lo: 1, Hi: 2}, Pair{Lo: 3, Hi: 4}
	dir := t.TempDir()
	a1, a2 := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	l := newFakeLabeler(true)
	l.labels[a1] = ImageLabel(live)
	l.labels[a2] = ImageLabel(held)
	a := newTestAllocator(t, l, procWith(t, ProcessLabel(live)), Object{Path: a1, Owned: true}, Object{Path: a2, Owned: true})
	require.NoError(t, a.Adopt("i-held", held))

	require.NoError(t, a.Sweep())
	assert.Empty(t, l.sets)

	require.NoError(t, a.Release("i-held"))
	assert.Equal(t, []string{a2 + "=system_u:object_r:svirt_image_t:" + ClosedLevel}, l.sets,
		"release closes the released pair's files and nothing else")
}

func TestAllocator_ReallocationReplacesTheOwnersPair(t *testing.T) {
	l := newFakeLabeler(true)
	a := newTestAllocator(t, l, procWith(t))
	a.intn = sequence(1, 2, 5, 6)

	_, err := a.Allocate("i-a")
	require.NoError(t, err)
	p, err := a.Allocate("i-a")
	require.NoError(t, err)
	got, ok := a.Held("i-a")
	assert.True(t, ok)
	assert.Equal(t, p, got)
	assert.Equal(t, Pair{Lo: 5, Hi: 6}, got)
}

func TestAllocator_FullNodeHasNoPair(t *testing.T) {
	a := newTestAllocator(t, newFakeLabeler(true), procWith(t))
	used := map[Pair]bool{}
	for lo := range uint16(maxCategory) {
		for hi := lo + 1; hi <= maxCategory; hi++ {
			used[Pair{Lo: lo, Hi: hi}] = true
		}
	}
	_, err := a.pick(used)
	assert.ErrorIs(t, err, ErrNoFreePair)
}

func TestReadOSReleaseID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "os-release")
	require.NoError(t, os.WriteFile(path, []byte("NAME=\"Oracle Linux Server\"\nID=\"ol\"\nID_LIKE=\"fedora\"\n"), 0o644))
	assert.Equal(t, "ol", readOSReleaseID(path))
	assert.Empty(t, readOSReleaseID(filepath.Join(t.TempDir(), "missing")))
}

func TestHostStartLabelled_EmptyLabelStartsUnchanged(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, Host{}.StartLabelled(cmd, ""))
	require.NoError(t, cmd.Wait())
}

func TestLabelExport(t *testing.T) {
	l := newFakeLabeler(true)
	sock := "/run/spinifex/nbd/nbd-vol-1.sock"
	p := Pair{Lo: 4, Hi: 8}

	require.NoError(t, LabelExport(l, sock, ""))
	assert.Empty(t, l.sets, "no label asked for, nothing relabelled")

	require.NoError(t, LabelExport(l, sock, ImageLabel(p)))
	assert.Equal(t, ImageLabel(p), l.labels[sock])
	require.NoError(t, CheckExport(l, sock, p))
	assert.Error(t, CheckExport(l, sock, Pair{Lo: 4, Hi: 9}), "another guest's pair fails the check")

	assert.Error(t, LabelExport(l, "", ImageLabel(p)), "a TCP export cannot carry a label")
	assert.Error(t, LabelExport(l, sock, ProcessLabel(p)), "only the image type is given to an export")
	l.failOn[sock] = true
	assert.Error(t, LabelExport(l, sock, ImageLabel(p)))
}

func TestCloseExport(t *testing.T) {
	l := newFakeLabeler(true)
	dev := "/dev/sdb"
	require.NoError(t, CloseExport(l, dev), "a missing device is left alone")

	l.labels[dev] = "system_u:object_r:fixed_disk_device_t:s0"
	require.NoError(t, CloseExport(l, dev))
	assert.Empty(t, l.sets, "a device with no pair is left alone")

	l.labels[dev] = ImageLabel(Pair{Lo: 1, Hi: 2})
	require.NoError(t, CloseExport(l, dev))
	assert.Equal(t, "system_u:object_r:svirt_image_t:"+ClosedLevel, l.labels[dev])
	assert.Error(t, CheckExport(l, dev, Pair{Lo: 1, Hi: 2}))
}

func TestPidPair(t *testing.T) {
	p := Pair{Lo: 8, Hi: 9}
	proc := procWith(t, ProcessLabel(p), "system_u:system_r:unconfined_service_t:s0")
	got, ok := PidPair(proc, 100)
	assert.True(t, ok)
	assert.Equal(t, p, got)
	_, ok = PidPair(proc, 101)
	assert.False(t, ok, "an unconfined process has no pair")
	_, ok = PidPair(proc, 999)
	assert.False(t, ok, "a gone process has no pair")
}

// A pair is free only when nothing carries it, so a label that cannot be read
// fails the allocation; a file that is gone or has no label carries no pair.
func TestAllocator_UnreadableInventoryFailsAllocation(t *testing.T) {
	kept := Pair{Lo: 3, Hi: 4}
	t.Run("retained file", func(t *testing.T) {
		l := newFakeLabeler(true)
		l.labels["/run/vm/i-old/vars.fd"] = ImageLabel(kept)
		l.readErr = map[string]error{"/run/vm/i-old/vars.fd": &os.PathError{Op: "getxattr", Path: "vars.fd", Err: unix.EIO}}
		a := newTestAllocator(t, l, procWith(t), Object{Path: "/run/vm/i-old/vars.fd", Owned: true})
		_, err := a.Allocate("i-new")
		require.ErrorIs(t, err, unix.EIO)
		_, held := a.Held("i-new")
		assert.False(t, held)
	})
	t.Run("live process", func(t *testing.T) {
		proc := procWith(t)
		require.NoError(t, os.MkdirAll(filepath.Join(proc, "200", "attr", "current"), 0o755))
		a := newTestAllocator(t, newFakeLabeler(true), proc)
		_, err := a.Allocate("i-new")
		require.ErrorContains(t, err, "process 200")
	})
	t.Run("gone or unlabelled files carry no pair", func(t *testing.T) {
		l := newFakeLabeler(true)
		l.readErr = map[string]error{"/run/vm/i-x/a": &os.PathError{Op: "getxattr", Path: "a", Err: unix.ENODATA}}
		a := newTestAllocator(t, l, procWith(t),
			Object{Path: "/run/vm/i-x/a", Owned: true}, Object{Path: "/run/vm/i-x/gone", Owned: true})
		_, err := a.Allocate("i-new")
		require.NoError(t, err)
	})
}

// A lookup of a held pair answers while an allocation scans the node.
func TestAllocator_HeldDoesNotWaitForAScan(t *testing.T) {
	l := newFakeLabeler(true)
	scanning, release := make(chan struct{}), make(chan struct{})
	a := NewAllocator(l, filepath.Join(t.TempDir(), "pairs.lock"), procWith(t), func() ([]Object, error) {
		close(scanning)
		<-release
		return nil, nil
	})
	a.held["i-running"] = Pair{Lo: 1, Hi: 2}
	done := make(chan error, 1)
	go func() { _, err := a.Allocate("i-new"); done <- err }()
	<-scanning

	p, ok := a.Held("i-running")
	assert.True(t, ok)
	assert.Equal(t, Pair{Lo: 1, Hi: 2}, p)

	close(release)
	require.NoError(t, <-done)
}
