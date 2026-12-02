package gpu

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// BindVFIO unbinds addr from its current driver and binds it to vfio-pci
// using driver_override. Returns the original driver name (empty if unbound).
// Idempotent: returns ("vfio-pci", nil) if already bound to vfio-pci.
func BindVFIO(addr string) (string, error) {
	return bindVFIO("/sys", addr)
}

// CurrentDriver returns the name of the driver currently bound to addr,
// or "" if the device is unbound.
func CurrentDriver(addr string) (string, error) {
	return readDriver(filepath.Join("/sys/bus/pci/devices", addr))
}

func bindVFIO(sysfsRoot, addr string) (string, error) {
	devPath := filepath.Join(sysfsRoot, "bus/pci/devices", addr)

	current, err := readDriver(devPath)
	if err != nil {
		return "", fmt.Errorf("read driver for %s: %w", addr, err)
	}
	if current == "vfio-pci" {
		return "vfio-pci", nil
	}

	if current != "" {
		unbindPath := filepath.Join(sysfsRoot, "bus/pci/drivers", current, "unbind")
		if err := sysfsWrite(unbindPath, addr); err != nil {
			return "", fmt.Errorf("unbind %s from %s: %w", addr, current, err)
		}
	}

	if err := sysfsWrite(filepath.Join(devPath, "driver_override"), "vfio-pci"); err != nil {
		return "", undoBind(sysfsRoot, addr, current, fmt.Errorf("set driver_override for %s: %w", addr, err))
	}

	if err := sysfsWrite(filepath.Join(sysfsRoot, "bus/pci/drivers/vfio-pci/bind"), addr); err != nil {
		return "", undoBind(sysfsRoot, addr, current, fmt.Errorf("bind %s to vfio-pci: %w", addr, err))
	}

	return current, nil
}

// errBindUnrestored marks a failed bind that could not return the function to
// the driver it had before the bind started.
var errBindUnrestored = errors.New("function not restored to its original driver")

// undoBind returns addr to original after bindErr, which came after the unbind,
// and reports in the returned error whether that restore succeeded.
func undoBind(sysfsRoot, addr, original string, bindErr error) error {
	devPath := filepath.Join(sysfsRoot, "bus/pci/devices", addr)
	err := sysfsWrite(filepath.Join(devPath, "driver_override"), "\n")
	if err == nil && original != "" {
		err = sysfsWrite(filepath.Join(sysfsRoot, "bus/pci/drivers", original, "bind"), addr)
	}
	if err == nil {
		var current string
		if current, err = readDriver(devPath); err == nil && current != original {
			err = fmt.Errorf("bound to %q", current)
		}
	}
	if err != nil {
		return fmt.Errorf("%w; restore %s to %q: %w: %w", bindErr, addr, original, errBindUnrestored, err)
	}
	return fmt.Errorf("%w; restored %s to %q", bindErr, addr, original)
}

func unbindVFIO(sysfsRoot, addr, originalDriver string) error {
	return restoreVFIO(sysfsRoot, addr, originalDriver, true)
}

// restoreVFIO returns addr to originalDriver. A member re-claimed after a restart
// has no known original, so finding it off vfio-pci is an error, decided on the
// same driver read that would otherwise unbind it.
func restoreVFIO(sysfsRoot, addr, originalDriver string, originalKnown bool) error {
	devPath := filepath.Join(sysfsRoot, "bus/pci/devices", addr)

	if _, err := os.Stat(devPath); err != nil {
		return fmt.Errorf("stat device %s: %w", addr, err)
	}
	current, err := readDriver(devPath)
	if err != nil {
		return fmt.Errorf("read driver for %s: %w", addr, err)
	}
	if current != "vfio-pci" {
		if !originalKnown {
			return fmt.Errorf("%s is bound to %q with its original driver unknown", addr, current)
		}
		if err := checkRestored(devPath, addr, current, originalDriver); err != nil {
			return err
		}
		// A literal "(null)" override reads like an unset one, so clear it anyway.
		if err := sysfsWrite(filepath.Join(devPath, "driver_override"), "\n"); err != nil {
			return fmt.Errorf("clear driver_override for %s: %w", addr, err)
		}
		return nil
	}

	if err := sysfsWrite(filepath.Join(sysfsRoot, "bus/pci/drivers/vfio-pci/unbind"), addr); err != nil {
		return fmt.Errorf("unbind %s from vfio-pci: %w", addr, err)
	}

	// AMD CDNA/RDNA GPUs are left in a corrupted hardware state after QEMU exits
	// without a proper reset. Issue a PCI reset now so the original driver sees
	// a clean device. The linux-vendor-reset module (gnif/vendor-reset), if
	// loaded, intercepts this write and applies the AMD-specific reset sequence.
	if err := resetPCI(sysfsRoot, addr); err != nil {
		slog.Warn("PCI reset failed — GPU may require manual recovery",
			"pci", addr, "err", err)
	}

	// A zero-length write never reaches the kernel's store; a newline clears it.
	if err := sysfsWrite(filepath.Join(devPath, "driver_override"), "\n"); err != nil {
		return fmt.Errorf("clear driver_override for %s: %w", addr, err)
	}

	if originalDriver != "" {
		rebindPath := filepath.Join(sysfsRoot, "bus/pci/drivers", originalDriver, "bind")
		if err := sysfsWrite(rebindPath, addr); err != nil {
			return fmt.Errorf("rebind %s to %s: %w", addr, originalDriver, err)
		}
	}

	return nil
}

// checkRestored accepts a function something else already moved off vfio-pci
// only if it is back on its original driver with no override left behind.
func checkRestored(devPath, addr, current, originalDriver string) error {
	if current != originalDriver {
		return fmt.Errorf("%s is bound to %q, want original driver %q", addr, current, originalDriver)
	}
	b, err := os.ReadFile(filepath.Join(devPath, "driver_override"))
	if err != nil {
		return fmt.Errorf("read driver_override for %s: %w", addr, err)
	}
	// The kernel shows an unset override as "(null)" and keeps any other bytes,
	// whitespace included, up to the first newline.
	if v := strings.TrimSuffix(string(b), "\n"); v != "(null)" {
		return fmt.Errorf("%s still has driver_override %q", addr, v)
	}
	return nil
}

// checkStillVFIO confirms a function found on vfio-pci at claim time is still
// present and bound there; release leaves such a function as it found it.
func checkStillVFIO(sysfsRoot, addr string) error {
	devPath := filepath.Join(sysfsRoot, "bus/pci/devices", addr)
	if _, err := os.Stat(devPath); err != nil {
		return fmt.Errorf("stat device %s: %w", addr, err)
	}
	current, err := readDriver(devPath)
	if err != nil {
		return fmt.Errorf("read driver for %s: %w", addr, err)
	}
	if current != "vfio-pci" {
		return fmt.Errorf("%s was pre-bound to vfio-pci but is bound to %q", addr, current)
	}
	return nil
}

// sysfsWrite performs every bind and override write; tests that need driver
// links to move swap in a model of kernfs, which a regular file does not share.
var sysfsWrite = writeSysfs

// writeSysfs writes value to a sysfs attribute path. Works against both real
// sysfs and test temp dirs (file created if absent).
func writeSysfs(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o600)
}
