package process

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GuestDirName is the directory under RuntimeDir that holds one runtime
// directory per guest.
const GuestDirName = "vm"

// GuestDir returns the runtime directory of a guest: the pidfile and the QMP,
// telemetry QMP and serial sockets that QEMU creates.
func GuestDir(id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", fmt.Errorf("instance ID %q cannot name a runtime directory", id)
	}
	return filepath.Join(RuntimeDir(), GuestDirName, id), nil
}

// GuestPidFile returns the path of a guest's pidfile in its runtime directory.
func GuestPidFile(id string) (string, error) {
	dir, err := GuestDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id+".pid"), nil
}

// GuestSocket returns the path of a socket named <prefix><id>.sock in the
// guest's runtime directory.
func GuestSocket(id, prefix string) (string, error) {
	dir, err := GuestDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, prefix+id+".sock"), nil
}

// ReadGuestPid reads a guest's pidfile from its runtime directory, then from
// the flat RuntimeDir path, where a daemon before the per-guest layout put it.
// Every lookup of a guest's QEMU PID goes through here.
func ReadGuestPid(id string) (int, error) {
	dir, err := GuestDir(id)
	if err != nil {
		return 0, err
	}
	pid, err := ReadPidFileFrom(dir, id)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return pid, err
	}
	return ReadPidFile(id)
}

// RemoveGuestPid removes a guest's pidfile at both paths. A missing file is
// not an error.
func RemoveGuestPid(id string) error {
	dir, err := GuestDir(id)
	if err != nil {
		return err
	}
	errNew := RemovePidFileAt(dir, id)
	errOld := RemovePidFile(id)
	var errs []error
	for _, e := range []error{errNew, errOld} {
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}

// WaitForGuestPid polls until QEMU writes the guest's pidfile or the timeout
// expires.
func WaitForGuestPid(id string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		pid, err := ReadGuestPid(id)
		if err == nil {
			return pid, nil
		}
		if time.Now().After(deadline) {
			return 0, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// WaitForGuestPidRemoval polls until the guest's pidfile is gone at both
// paths, erroring after timeout.
func WaitForGuestPidRemoval(id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := ReadGuestPid(id); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for PID file to be removed for instance %s", id)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
