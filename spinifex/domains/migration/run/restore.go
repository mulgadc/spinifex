package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// holdError ends an apply held with its reason. No intent is open, so no
// resource changed.
type holdError struct{ reason string }

func (h *holdError) Error() string { return h.reason }

func holdf(format string, a ...any) error { return &holdError{reason: fmt.Sprintf(format, a...)} }

// restoredState is a checkpoint that a new run of the job starts from.
type restoredState struct {
	cp    CheckpointPointer
	state []byte
	// addrs are the resource addresses in the state.
	addrs []string
	// idents are the migrated objects whose provider ID is a reusable name.
	idents []trustedIdentity
}

// stateInstance is one resource instance of an OpenTofu state.
type stateInstance struct {
	addr  string
	kind  string
	attrs map[string]any
}

// stateInstances lists the resource instances of an OpenTofu state.
func stateInstances(raw []byte) ([]stateInstance, error) {
	var st struct {
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   any            `json:"index_key"`
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, errors.New("the state is not JSON")
	}
	var out []stateInstance
	for _, r := range st.Resources {
		if r.Type == "" || r.Name == "" {
			return nil, errors.New("the state has a resource with no type or name")
		}
		base := r.Type + "." + r.Name
		if r.Mode == "data" {
			base = "data." + base
		}
		if r.Module != "" {
			base = r.Module + "." + base
		}
		for _, in := range r.Instances {
			addr := base
			switch k := in.IndexKey.(type) {
			case nil:
			case float64:
				addr += "[" + strconv.FormatInt(int64(k), 10) + "]"
			case string:
				addr += "[" + strconv.Quote(k) + "]"
			default:
				return nil, fmt.Errorf("the state has an index of %s that is not a number or a string", base)
			}
			out = append(out, stateInstance{addr: addr, kind: r.Type, attrs: in.Attributes})
		}
	}
	return out, nil
}

// restore opens the checkpoint of m and checks it against the record and
// the project of this run. It never imports a resource. A checkpoint that
// does not match holds the apply; a store error fails it.
func (e *Executor) restore(ctx context.Context, m *Migration, files map[string][]byte) (*restoredState, error) {
	cp := *m.Checkpoint
	refuse := func(why string) error { return holdf("the checkpoint cannot be restored: %s", why) }
	if !cp.check(m.AccountID, m.MigrationID, m.ClaimEpoch) {
		return nil, refuse("its pointer is not valid")
	}
	raw, err := e.Store.getObject(ctx, cp.Key)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, refuse("its object is missing")
	case err != nil:
		return nil, fmt.Errorf("read the checkpoint: %w", err)
	}
	state, err := openObject(e.Seal, cp.Key, cp.Digest, MaxStateBytes, raw)
	if err != nil {
		return nil, refuse("its object does not open with its digest")
	}
	hdr, err := readStateHeader(state)
	switch {
	case int64(len(state)) != cp.Size:
		return nil, refuse("its size is not the recorded size")
	case err != nil:
		return nil, refuse(err.Error())
	case hdr.Lineage != cp.Lineage || hdr.Serial != cp.Serial || hdr.TofuVersion != cp.TofuVersion:
		return nil, refuse("its lineage, serial or OpenTofu version is not the recorded one")
	}
	if ledger, err := ledgerDigest(m); err != nil || ledger != cp.LedgerDigest {
		return nil, refuse("the recorded resources changed after it")
	}
	insts, err := stateInstances(state)
	if err != nil {
		return nil, refuse(err.Error())
	}
	rs := &restoredState{cp: cp, state: state}
	for _, in := range insts {
		rs.addrs = append(rs.addrs, in.addr)
	}
	for _, a := range m.Applied {
		if !slices.Contains(rs.addrs, a.Address) {
			return nil, refuse(a.Address + " is recorded as applied but is not in its state")
		}
	}
	if projectDigest(files) != cp.ProjectDigest {
		return nil, refuse("the project of this run is not the project of the checkpoint")
	}
	if rs.idents, err = trustedIdentities(insts); err != nil {
		return nil, refuse(err.Error())
	}
	if len(rs.idents) > 0 && e.Identities == nil {
		return nil, refuse("this node cannot check the identity of the migrated IAM objects and key pairs")
	}
	return rs, nil
}

// checkInit proves that the worker installed the checkpoint state and the
// same provider, then checks the migrated identities.
func (t *applyTask) checkInit(ctx context.Context, rs *restoredState) error {
	last, _ := t.runner.Last()
	switch {
	case last == nil || digestOf(last.State) != rs.cp.Digest:
		return holdf("the worker did not install the checkpoint state")
	case digestOf(last.Lock) != rs.cp.LockDigest:
		return holdf("the provider lock file is not the lock file of the checkpoint")
	}
	return t.checkIdentities(ctx, rs)
}

// beforeRestoredApply checks the migrated identities again, then opens the
// intent. Only the intent write is between the check and the apply.
func (t *applyTask) beforeRestoredApply(rs *restoredState) func(ctx context.Context, actions map[string]string) error {
	return func(ctx context.Context, actions map[string]string) error {
		if err := t.checkIdentities(ctx, rs); err != nil {
			return err
		}
		return t.openIntent(ctx, actions)
	}
}

// keptCreates lists the addresses that the plan creates and the restored
// state already holds.
func keptCreates(actions map[string]string, kept []string) []string {
	var out []string
	for _, addr := range kept {
		if actions[addr] == "create" && !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}
