package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const recoveredImportsFile = "recovered-imports.tf"

// stateAddresses lists the resources in the state of dir. A directory with no state file has none.
func stateAddresses(ctx context.Context, tofu Runner, dir string, env []string) (map[string]struct{}, error) {
	have := map[string]struct{}{}
	if _, err := os.Stat(filepath.Join(dir, "terraform.tfstate")); errors.Is(err, os.ErrNotExist) {
		return have, nil
	}
	var lines []string
	collect := func(l string) { lines = append(lines, l) }
	if err := tofu.Run(ctx, dir, env, collect, "state", "list", "-no-color"); err != nil {
		return nil, fmt.Errorf("read the OpenTofu state: %w", err)
	}
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			have[l] = struct{}{}
		}
	}
	return have, nil
}

// recoverState makes an import block for each resource that the record lists as applied and the
// state lacks, so a retry adopts it and does not create it again. The file is made again on each run.
func recoverState(ctx context.Context, tofu Runner, dir string, env []string, applied []AppliedResource, started []string) error {
	file := filepath.Join(dir, recoveredImportsFile)
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear %s: %w", recoveredImportsFile, err)
	}
	ids := map[string]string{}
	var order []string
	for _, a := range applied {
		if a.Action == "import" {
			// The project holds the import block of this resource.
			continue
		}
		if _, seen := ids[a.Address]; !seen {
			order = append(order, a.Address)
		}
		if a.ID != "" || ids[a.Address] == "" {
			ids[a.Address] = a.ID
		}
	}
	if len(order) == 0 && len(started) == 0 {
		return nil
	}
	have, err := stateAddresses(ctx, tofu, dir, env)
	if err != nil {
		return err
	}
	var unknown []string
	for _, addr := range started {
		if _, ok := have[addr]; !ok && ids[addr] == "" {
			unknown = append(unknown, addr)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("OpenTofu began to make %v, and neither the state nor the record shows the result, so a retry could make them again; clean up the resources of this migration by hand; no resource is changed", unknown)
	}
	var b strings.Builder
	imported := 0
	for _, addr := range order {
		if _, ok := have[addr]; ok {
			continue
		}
		id := ids[addr]
		if id == "" || strings.ContainsAny(id, "\"\\\n\r") || strings.Contains(id, "${") || strings.Contains(id, "%{") {
			return fmt.Errorf("the state lacks %s, and the record has no usable ID for it, so a retry could make it again; clean up the resources of this migration by hand; no resource is changed", addr)
		}
		fmt.Fprintf(&b, "import {\n  to = %s\n  id = %q\n}\n\n", addr, id)
		imported++
	}
	if imported == 0 {
		return nil
	}
	if err := os.WriteFile(file, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", recoveredImportsFile, err)
	}
	return nil
}

// duplicateCreates lists the addresses that the plan creates and the record already lists as applied.
func duplicateCreates(actions map[string]string, applied []AppliedResource) []string {
	var out []string
	for _, a := range applied {
		if actions[a.Address] == "create" && !slices.Contains(out, a.Address) {
			out = append(out, a.Address)
		}
	}
	slices.Sort(out)
	return out
}
