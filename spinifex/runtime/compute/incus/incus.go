// Package incus runs a native-GPU lab instance as an unprivileged Incus
// container on the local daemon, through the incus CLI.
package incus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// remote is the client's built-in remote for the local unix socket. Every
	// resource names it, so the client's default remote is never used.
	remote = "local"
	// ownerKey holds the EC2 instance ID of the instance that owns a container.
	ownerKey   = "user.spinifex.instance"
	namePrefix = "spx-"
	gpuDevice  = "gpu0"
	statusUp   = "Running"
)

var (
	// ErrForeign means the container name is held by an object whose owner key
	// does not name this instance. It is never stopped or deleted.
	ErrForeign = errors.New("incus: container is not owned by this instance")
	// ErrExists means an owned container is already present.
	ErrExists = errors.New("incus: owned container already exists")
	// ErrNotRunning means the daemon does not report a started container running.
	ErrNotRunning = errors.New("incus: container is not running")

	instanceIDPattern  = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	objectNamePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	gpuMatchPattern    = regexp.MustCompile(`^(id|pci|vendorid|productid)=[0-9A-Za-z.:]+$`)
)

// UncertainError means an operation ended before the daemon answered. The
// daemon can still complete it, so the caller must not treat the container as
// absent until Settle reports the operation settled.
type UncertainError struct {
	Op  string
	Err error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("incus %s: outcome unknown: %v", e.Op, e.Err)
}

func (e *UncertainError) Unwrap() error { return e.Err }

// IsUncertain reports whether err leaves the daemon-side outcome unknown.
func IsUncertain(err error) bool {
	var u *UncertainError
	return errors.As(err, &u)
}

// Config is the operator's fixed choice of daemon objects for the lab.
type Config struct {
	Binary           string // incus CLI; "incus" when empty
	Socket           string // optional INCUS_SOCKET for the local remote
	Project          string
	Pool             string
	ImageFingerprint string // local image, pinned by fingerprint
	ImageArch        string // required Incus image architecture, e.g. aarch64; empty skips the check
	GPU              string // physical GPU match, e.g. pci=0000:5e:00.0
	NvidiaRuntime    bool
	OpTimeout        time.Duration
}

// Spec is one container to create.
type Spec struct {
	InstanceID string
	VCPUs      int
	MemoryMiB  int
}

// Presence is what an inspection found at a container name. The zero value
// is Unknown, so an observation returned with an error never reads as Absent.
type Presence int

const (
	Unknown Presence = iota
	Absent
	Owned
	Foreign
)

func (p Presence) String() string {
	switch p {
	case Absent:
		return "absent"
	case Owned:
		return "owned"
	case Foreign:
		return "foreign"
	default:
		return "unknown"
	}
}

// Observation is the daemon's answer for one container name. Status is the
// daemon's own status string and is empty when the name is absent.
type Observation struct {
	Presence Presence
	Status   string
}

// Running reports whether the daemon reports an owned container running.
func (o Observation) Running() bool {
	return o.Presence == Owned && o.Status == statusUp
}

// Client drives the containers of native-GPU lab instances.
type Client struct {
	cfg     Config
	gpuArgs []string
	run     Runner
}

// New validates cfg. A nil run uses the incus binary.
func New(cfg Config, run Runner) (*Client, error) {
	if cfg.Binary == "" {
		cfg.Binary = "incus"
	}
	if !objectNamePattern.MatchString(cfg.Project) {
		return nil, fmt.Errorf("incus: invalid project %q", cfg.Project)
	}
	if !objectNamePattern.MatchString(cfg.Pool) {
		return nil, fmt.Errorf("incus: invalid storage pool %q", cfg.Pool)
	}
	if !fingerprintPattern.MatchString(cfg.ImageFingerprint) {
		return nil, fmt.Errorf("incus: image must be a local fingerprint, not %q", cfg.ImageFingerprint)
	}
	if cfg.OpTimeout <= 0 {
		return nil, errors.New("incus: operation timeout must be positive")
	}
	// Only physical match keys, so the selector cannot set uid, gid or mode.
	var gpuArgs []string
	for kv := range strings.SplitSeq(cfg.GPU, ",") {
		if !gpuMatchPattern.MatchString(kv) {
			return nil, fmt.Errorf("incus: GPU selector entry %q is not allowed", kv)
		}
		gpuArgs = append(gpuArgs, kv)
	}
	if run == nil {
		run = execRunner{binary: cfg.Binary, socket: cfg.Socket}
	}
	return &Client{cfg: cfg, gpuArgs: gpuArgs, run: run}, nil
}

// Ready confirms that the daemon has the configured project, storage pool
// and image. Any failure, including a timeout, is an error.
func (c *Client) Ready(ctx context.Context) error {
	checks := []struct{ op, kind, name string }{
		{"project show", "project", c.cfg.Project},
		{"storage show", "storage", c.cfg.Pool},
	}
	for _, chk := range checks {
		if _, err := c.call(ctx, chk.op, chk.kind, "show", ref(chk.name)); err != nil {
			return fmt.Errorf("incus: %s %q not ready: %w", chk.kind, chk.name, err)
		}
	}
	return c.imageReady(ctx)
}

// listedImage is the part of an incus image list JSON entry the client reads.
type listedImage struct {
	Fingerprint  string `json:"fingerprint"`
	Architecture string `json:"architecture"`
	Type         string `json:"type"`
}

// imageReady checks the pinned image is one local system-container image of
// the configured architecture.
func (c *Client) imageReady(ctx context.Context) error {
	fp := c.cfg.ImageFingerprint
	out, err := c.call(ctx, "image list", "image", "list", ref(fp), "--format", "json")
	if err != nil {
		return fmt.Errorf("incus: image %q not ready: %w", fp, err)
	}
	var images []listedImage
	if err := json.Unmarshal(out, &images); err != nil {
		return fmt.Errorf("incus: image %q: unreadable image list: %w", fp, err)
	}
	if len(images) != 1 || !strings.HasPrefix(images[0].Fingerprint, fp) {
		return fmt.Errorf("incus: image %q not ready: %d local images match", fp, len(images))
	}
	img := images[0]
	if img.Type != "container" {
		return fmt.Errorf("incus: image %q is a %q image, not a container image", fp, img.Type)
	}
	if c.cfg.ImageArch != "" && img.Architecture != c.cfg.ImageArch {
		return fmt.Errorf("incus: image %q is %q, not %q", fp, img.Architecture, c.cfg.ImageArch)
	}
	return nil
}

// Name is the container name of an EC2 instance.
func Name(instanceID string) string {
	return namePrefix + instanceID
}

func ref(name string) string { return remote + ":" + name }

// call runs one bounded incus command in the configured project. A call cut
// off by its deadline returns an UncertainError.
func (c *Client) call(ctx context.Context, op string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.OpTimeout)
	defer cancel()
	full := append([]string{"--project", c.cfg.Project}, args...)
	stdout, stderr, err := c.run.Run(ctx, full...)
	if err == nil {
		return stdout, nil
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, &UncertainError{Op: op, Err: err}
	}
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		return nil, fmt.Errorf("incus %s: %w: %s", op, err, msg)
	}
	return nil, fmt.Errorf("incus %s: %w", op, err)
}

type listedInstance struct {
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Config map[string]string `json:"config"`
}

// Inspect asks the daemon what holds the instance's container name. Absent is
// returned only from a successful listing that has no such name; any failure
// is an error, never absence.
func (c *Client) Inspect(ctx context.Context, instanceID string) (Observation, error) {
	if !instanceIDPattern.MatchString(instanceID) {
		return Observation{}, fmt.Errorf("incus: invalid instance ID %q", instanceID)
	}
	name := Name(instanceID)
	out, err := c.call(ctx, "list", "list", remote+":", "^"+regexp.QuoteMeta(name)+"$", "--format", "json")
	if err != nil {
		return Observation{}, err
	}
	var listed []listedInstance
	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return Observation{}, fmt.Errorf("incus list: unreadable reply for %s", name)
	}
	for _, inst := range listed {
		if inst.Name != name {
			continue
		}
		if inst.Config[ownerKey] != instanceID {
			return Observation{Presence: Foreign, Status: inst.Status}, nil
		}
		return Observation{Presence: Owned, Status: inst.Status}, nil
	}
	return Observation{Presence: Absent}, nil
}

// Create makes, configures and starts the container. On error the returned
// observation says what is known to exist: Owned after a partial create, so
// the caller must Delete it. An UncertainError needs Settle first.
func (c *Client) Create(ctx context.Context, spec Spec) (Observation, error) {
	if spec.VCPUs <= 0 || spec.MemoryMiB <= 0 {
		return Observation{}, errors.New("incus: CPU and memory limits must be positive")
	}
	obs, err := c.Inspect(ctx, spec.InstanceID)
	if err != nil {
		return Observation{}, err
	}
	switch obs.Presence {
	case Absent:
	case Foreign:
		return obs, ErrForeign
	case Owned:
		return obs, ErrExists
	default:
		return obs, fmt.Errorf("incus: container %s is %s, not created", Name(spec.InstanceID), obs.Presence)
	}

	name := ref(Name(spec.InstanceID))
	if _, err := c.call(ctx, "init", "init", ref(c.cfg.ImageFingerprint), name,
		"--no-profiles", "--storage", c.cfg.Pool,
		"-c", "security.privileged=false",
		"-c", "nvidia.runtime="+strconv.FormatBool(c.cfg.NvidiaRuntime),
		"-c", "limits.cpu="+strconv.Itoa(spec.VCPUs),
		"-c", "limits.memory="+strconv.Itoa(spec.MemoryMiB)+"MiB",
		"-c", ownerKey+"="+spec.InstanceID,
	); err != nil {
		return Observation{}, err
	}
	created := Observation{Presence: Owned}

	deviceArgs := append([]string{"config", "device", "add", name, gpuDevice, "gpu", "gputype=physical"}, c.gpuArgs...)
	if _, err := c.call(ctx, "attach GPU", deviceArgs...); err != nil {
		return created, err
	}
	if _, err := c.call(ctx, "start", "start", name); err != nil {
		return created, err
	}

	obs, err = c.Inspect(ctx, spec.InstanceID)
	if err != nil {
		return created, err
	}
	if obs.Presence != Owned {
		return obs, fmt.Errorf("incus: container %s is %s after start", Name(spec.InstanceID), obs.Presence)
	}
	if !obs.Running() {
		return obs, fmt.Errorf("%w: status %q", ErrNotRunning, obs.Status)
	}
	return obs, nil
}

// Stop force-stops an owned container. An absent name is already stopped.
func (c *Client) Stop(ctx context.Context, instanceID string) (Observation, error) {
	obs, err := c.Inspect(ctx, instanceID)
	if err != nil {
		return Observation{}, err
	}
	switch obs.Presence {
	case Owned:
	case Absent:
		return obs, nil
	case Foreign:
		return obs, ErrForeign
	default:
		return obs, fmt.Errorf("incus: container %s is %s, not stopped", Name(instanceID), obs.Presence)
	}
	if _, err := c.call(ctx, "stop", "stop", "--force", ref(Name(instanceID))); err != nil {
		return obs, err
	}
	return c.Inspect(ctx, instanceID)
}

// Delete removes an owned container and returns nil only after a fresh
// inspection finds the name absent. Repeating it after success is a no-op.
func (c *Client) Delete(ctx context.Context, instanceID string) error {
	obs, err := c.Inspect(ctx, instanceID)
	if err != nil {
		return err
	}
	switch obs.Presence {
	case Owned:
	case Absent:
		return nil
	case Foreign:
		return ErrForeign
	default:
		return fmt.Errorf("incus: container %s is %s, not deleted", Name(instanceID), obs.Presence)
	}
	if _, err := c.call(ctx, "delete", "delete", "--force", ref(Name(instanceID))); err != nil {
		return err
	}
	obs, err = c.Inspect(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("incus delete: absence not confirmed: %w", err)
	}
	if obs.Presence != Absent {
		return fmt.Errorf("incus delete: %s is still %s", Name(instanceID), obs.Presence)
	}
	return nil
}

type listedOperation struct {
	Status    string              `json:"status"`
	Resources map[string][]string `json:"resources"`
}

// Settle reports whether no daemon operation on the instance's container is
// still in flight and, if so, what holds the name. settled is false while an
// operation runs; the caller keeps the instance's resources until it is true.
func (c *Client) Settle(ctx context.Context, instanceID string) (obs Observation, settled bool, err error) {
	if !instanceIDPattern.MatchString(instanceID) {
		return Observation{}, false, fmt.Errorf("incus: invalid instance ID %q", instanceID)
	}
	out, err := c.call(ctx, "operation list", "operation", "list", remote+":", "--format", "json")
	if err != nil {
		return Observation{}, false, err
	}
	var ops []listedOperation
	if err := json.Unmarshal(out, &ops); err != nil || ops == nil {
		return Observation{}, false, errors.New("incus operation list: unreadable reply")
	}
	name := Name(instanceID)
	for _, op := range ops {
		if operationFinished(op.Status) {
			continue
		}
		for _, url := range op.Resources["instances"] {
			if namesInstance(url, name) {
				return Observation{}, false, nil
			}
		}
	}
	obs, err = c.Inspect(ctx, instanceID)
	if err != nil {
		return Observation{}, false, err
	}
	return obs, true, nil
}

func operationFinished(status string) bool {
	switch status {
	case "Success", "Failure", "Cancelled":
		return true
	}
	return false
}

// namesInstance reports whether an operation resource URL is the instance
// name itself, not a longer name that starts with it.
func namesInstance(url, name string) bool {
	_, rest, ok := strings.Cut(url, "/1.0/instances/"+name)
	return ok && (rest == "" || rest[0] == '?' || rest[0] == '/')
}
