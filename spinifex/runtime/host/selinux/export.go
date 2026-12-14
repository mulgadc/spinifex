package selinux

import (
	"errors"
	"fmt"
	"os"
)

// LabelExport gives an EBS export the label of the guest that opens it. The
// export owner calls it, because a relabel needs the file's owner. An empty
// label does nothing.
func LabelExport(l Labeler, path, label string) error {
	if label == "" {
		return nil
	}
	if path == "" {
		return errors.New("an export with no socket or device cannot carry an SELinux label")
	}
	if typ, _, ok := ParseLabel(label); !ok || typ != ImageType {
		return fmt.Errorf("export label %q is not %s with a category pair", label, ImageType)
	}
	if err := l.SetFileLabel(path, label); err != nil {
		return fmt.Errorf("label export %s: %w", path, err)
	}
	return nil
}

// CloseExport sets an export that carries a guest pair to the closed level, so
// no later guest with the pair can open it. A missing export, or one with no
// pair, is left alone.
func CloseExport(l Labeler, path string) error {
	label, err := l.FileLabel(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read label of export %s: %w", path, err)
	}
	if _, _, ok := ParseLabel(label); !ok {
		return nil
	}
	closed, err := Closed(label)
	if err != nil {
		return err
	}
	if err := l.SetFileLabel(path, closed); err != nil {
		return fmt.Errorf("close export %s: %w", path, err)
	}
	return nil
}

// CheckExport confirms an export carries the image label of pair p before a
// guest at p opens it, so a provider that did not label it fails the launch.
func CheckExport(l Labeler, path string, p Pair) error {
	label, err := l.FileLabel(path)
	if err != nil {
		return fmt.Errorf("read label of export %s: %w", path, err)
	}
	if typ, got, ok := ParseLabel(label); !ok || typ != ImageType || got != p {
		return fmt.Errorf("export %s is labelled %q, want %q; the EBS provider did not label it for this guest", path, label, ImageLabel(p))
	}
	return nil
}
