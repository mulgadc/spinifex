package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLineage = "3f1c2a4e-0000-4000-8000-000000000001"

// tofuRes is one resource of the fake destination and of its state.
type tofuRes struct {
	kind, name string
	attrs      map[string]any
}

func (r tofuRes) addr() string { return r.kind + "." + r.name }

var (
	resVPC  = tofuRes{kind: "aws_vpc", name: "a"}
	resWeb  = tofuRes{kind: "aws_instance", name: "web", attrs: map[string]any{"data_digest": hexOf('d')}}
	resData = tofuRes{kind: "aws_ebs_volume", name: "data", attrs: map[string]any{"data_digest": hexOf('e')}}
	resRole = tofuRes{kind: "aws_iam_role", name: "r", attrs: map[string]any{"id": "migrated-role", "unique_id": "AROAORIGINAL"}}
)

// tofuState is an OpenTofu state of format version 4 that holds res.
func tofuState(serial int, res ...tofuRes) []byte {
	type instance struct {
		SchemaVersion int            `json:"schema_version"`
		Attributes    map[string]any `json:"attributes"`
	}
	type resource struct {
		Mode      string     `json:"mode"`
		Type      string     `json:"type"`
		Name      string     `json:"name"`
		Provider  string     `json:"provider"`
		Instances []instance `json:"instances"`
	}
	out := []resource{}
	for _, r := range res {
		out = append(out, resource{Mode: "managed", Type: r.kind, Name: r.name,
			Provider: `provider["registry.opentofu.org/hashicorp/aws"]`, Instances: []instance{{Attributes: r.attrs}}})
	}
	raw, err := json.Marshal(map[string]any{"version": 4, "terraform_version": "1.9.0", "serial": serial,
		"lineage": testLineage, "outputs": map[string]any{}, "resources": out})
	if err != nil {
		panic(err)
	}
	return raw
}

// fakeDest is the destination cloud that the fake OpenTofu runs change.
type fakeDest struct {
	mu      sync.Mutex
	objs    map[string]map[string]any
	creates map[string]int
	// deletes counts each delete that an apply sent, also of a replace.
	deletes int
	n       int
}

func newFakeDest() *fakeDest {
	return &fakeDest{objs: map[string]map[string]any{}, creates: map[string]int{}}
}

var idPrefix = map[string]string{"aws_vpc": "vpc-", "aws_instance": "i-", "aws_ebs_volume": "vol-"}

func (d *fakeDest) create(r tofuRes) map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	attrs := maps.Clone(r.attrs)
	if attrs == nil {
		attrs = map[string]any{}
	}
	if _, ok := attrs["id"]; !ok {
		attrs["id"] = fmt.Sprintf("%s%d", idPrefix[r.kind], d.n)
	}
	d.objs[r.addr()] = attrs
	d.creates[r.addr()]++
	return maps.Clone(attrs)
}

// destroy deletes the object at addr, as an apply of a planned delete does.
func (d *fakeDest) destroy(addr string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deletes++
	delete(d.objs, addr)
}

func (d *fakeDest) deleteCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deletes
}

func (d *fakeDest) createCount(addr string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.creates[addr]
}

func (d *fakeDest) set(addr, attr string, v any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.objs[addr][attr] = v
}

func (d *fakeDest) remove(addr string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.objs, addr)
}

func (d *fakeDest) snapshot() map[string]map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]map[string]any{}
	for k, v := range d.objs {
		out[k] = maps.Clone(v)
	}
	return out
}

// fakeIdentities reads the identities of the fake destination. fail can
// make one call give no answer.
type fakeIdentities struct {
	d    *fakeDest
	mu   sync.Mutex
	n    int
	keys []string
	fail func(call int) error
}

var _ IdentityProbe = (*fakeIdentities)(nil)

func (f *fakeIdentities) Identity(_ context.Context, creds aws.Credentials, kind, providerID string) (string, error) {
	f.mu.Lock()
	f.n++
	call, fail := f.n, f.fail
	f.keys = append(f.keys, creds.AccessKeyID)
	f.mu.Unlock()
	if fail != nil {
		if err := fail(call); err != nil {
			return "", err
		}
	}
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	for _, o := range f.d.objs {
		if o["id"] == providerID {
			id, _ := o[identityAttrs[kind]].(string)
			return id, nil
		}
	}
	return "", nil
}

func (f *fakeIdentities) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// tofuModel is a fake OpenTofu: init installs the state that the job sends,
// plan creates each wanted resource that the state lacks and deletes each
// state resource that is not wanted, and apply makes those changes and the
// deletes and replaces of planLines in the destination and in the state.
type tofuModel struct {
	dest *fakeDest
	want []tofuRes

	mu        sync.Mutex
	cur       []tofuRes
	raw       []byte
	serial    int
	installed [][]byte
	got       []map[string][]byte
	planned   []string
	// destroys are the addresses that the last plan deletes or replaces.
	destroys map[string]string
	// planLines are more plan events; onPlan runs in each plan.
	planLines []string
	onPlan    func()
	// failApply ends the apply with an error after its creates.
	failApply bool
	// initResult and applyResult change the result of init and of apply.
	initResult, applyResult func(res *WorkerResult)
}

func newTofuModel(dest *fakeDest, w *fakeWorkers, want ...tofuRes) *tofuModel {
	m := &tofuModel{dest: dest, want: want}
	w.mu.Lock()
	w.step, w.result = m.step, m.result
	w.mu.Unlock()
	return m
}

func (m *tofuModel) missing() []tofuRes {
	var out []tofuRes
	for _, r := range m.want {
		if !slices.ContainsFunc(m.cur, func(c tofuRes) bool { return c.addr() == r.addr() }) {
			out = append(out, r)
		}
	}
	return out
}

// unwanted returns the state resources that are not wanted.
func (m *tofuModel) unwanted() []tofuRes {
	var out []tofuRes
	for _, c := range m.cur {
		if !slices.ContainsFunc(m.want, func(r tofuRes) bool { return r.addr() == c.addr() }) {
			out = append(out, c)
		}
	}
	return out
}

// destructive returns the addresses that a plan line deletes or replaces.
func destructive(lines []string) map[string]string {
	out := map[string]string{}
	for _, l := range lines {
		var ev struct {
			Change struct {
				Resource struct {
					Addr string `json:"addr"`
				} `json:"resource"`
				Action string `json:"action"`
			} `json:"change"`
		}
		if json.Unmarshal([]byte(l), &ev) == nil && (ev.Change.Action == "delete" || ev.Change.Action == "replace") {
			out[ev.Change.Resource.Addr] = ev.Change.Action
		}
	}
	return out
}

func planLine(r tofuRes, action string) string {
	return fmt.Sprintf(`{"type":"planned_change","change":{"resource":{"addr":%q,"resource_type":%q,"resource_name":%q},"action":%q}}`,
		r.addr(), r.kind, r.name, action)
}

func hookLine(typ string, r tofuRes, id string) string {
	return fmt.Sprintf(`{"type":%q,"hook":{"resource":{"addr":%q,"resource_type":%q,"resource_name":%q},"action":"create","id_value":%q}}`,
		typ, r.addr(), r.kind, r.name, id)
}

func (m *tofuModel) step(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
	if err := fw.live(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.got = append(m.got, job.Files)
	m.mu.Unlock()
	switch job.Args[0] {
	case "init":
		return m.init(job)
	case "plan":
		m.plan(job)
	case "apply":
		return m.apply(job)
	}
	return nil
}

func (m *tofuModel) init(job WorkerJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.installed = append(m.installed, job.State)
	m.cur, m.raw, m.serial = nil, nil, 0
	if job.State == nil {
		return nil
	}
	insts, err := stateInstances(job.State)
	if err != nil {
		return err
	}
	hdr, err := readStateHeader(job.State)
	if err != nil {
		return err
	}
	for _, in := range insts {
		m.cur = append(m.cur, tofuRes{kind: in.kind, name: strings.TrimPrefix(in.addr, in.kind+"."), attrs: in.attrs})
	}
	m.raw, m.serial = job.State, int(hdr.Serial)
	return nil
}

func (m *tofuModel) plan(job WorkerJob) {
	m.mu.Lock()
	on := m.onPlan
	m.mu.Unlock()
	if on != nil {
		on()
	}
	m.mu.Lock()
	miss, gone, extra := m.missing(), m.unwanted(), slices.Clone(m.planLines)
	for _, r := range miss {
		m.planned = append(m.planned, r.addr())
	}
	m.destroys = destructive(extra)
	for _, r := range gone {
		m.destroys[r.addr()] = "delete"
	}
	removes := len(m.destroys)
	m.mu.Unlock()
	for _, r := range miss {
		job.Line(planLine(r, "create"))
	}
	for _, r := range gone {
		job.Line(planLine(r, "delete"))
	}
	for _, l := range extra {
		job.Line(l)
	}
	job.Line(fmt.Sprintf(`{"type":"change_summary","changes":{"add":%d,"remove":%d,"operation":"plan"}}`, len(miss), removes))
}

func (m *tofuModel) apply(job WorkerJob) error {
	m.mu.Lock()
	for i := len(m.cur) - 1; i >= 0; i-- {
		r := m.cur[i]
		action, ok := m.destroys[r.addr()]
		if !ok {
			continue
		}
		m.dest.destroy(r.addr())
		if action == "replace" {
			m.cur[i].attrs = m.dest.create(r)
			continue
		}
		m.cur = slices.Delete(m.cur, i, i+1)
	}
	miss, fail := m.missing(), m.failApply
	m.mu.Unlock()
	for _, r := range miss {
		job.Line(hookLine("apply_start", r, ""))
		attrs := m.dest.create(r)
		m.mu.Lock()
		m.cur = append(m.cur, tofuRes{kind: r.kind, name: r.name, attrs: attrs})
		m.mu.Unlock()
		job.Line(hookLine("apply_complete", r, attrs["id"].(string)))
	}
	m.mu.Lock()
	if len(miss) > 0 || m.raw == nil {
		m.serial++
	}
	m.raw = tofuState(m.serial, m.cur...)
	m.mu.Unlock()
	if fail {
		return errors.New("the apply failed after its creates")
	}
	return nil
}

func (m *tofuModel) result(job WorkerJob, res *WorkerResult) {
	m.mu.Lock()
	res.State = slices.Clone(m.raw)
	hooks := map[string]func(*WorkerResult){"init": m.initResult, "apply": m.applyResult}
	m.mu.Unlock()
	if hook := hooks[job.Args[0]]; hook != nil {
		hook(res)
	}
}

func (m *tofuModel) plans() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.planned)
}

func (m *tofuModel) states() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.installed)
}

func (m *tofuModel) projects() []map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.got)
}

// update changes the record of the test job outside any claim.
func (h *harness) update(fn func(m *Migration)) {
	h.t.Helper()
	_, err := h.store.UpdateMigration(h.t.Context(), testAccount, testMigID, func(m *Migration) error {
		fn(m)
		return nil
	})
	require.NoError(h.t, err)
}

// firstGen runs generation 1 of a copied job on e to a committed checkpoint
// of every wanted resource; the apply then fails, so the job is failed.
func firstGen(t *testing.T, h *harness, e *Executor, w *fakeWorkers, dest *fakeDest, want ...tofuRes) *CheckpointPointer {
	t.Helper()
	copiedRoleJob(h)
	m := newTofuModel(dest, w, want...)
	m.failApply = true
	scanAndJoin(t.Context(), e)
	rec := h.record()
	require.Equal(t, ApplyFailed, rec.ApplyState)
	require.NotNil(t, rec.Checkpoint)
	require.Equal(t, IntentSettled, rec.Intent.State)
	return rec.Checkpoint
}

// queueNext queues the next generation of a failed job, as a consumed retry does.
func queueNext(h *harness) {
	h.update(func(m *Migration) {
		m.ApplyState, m.ApplyGen = ApplyQueued, m.ApplyGen+1
		m.Status, m.StatusMessage, m.FinishedAt = StatusRunning, "Waiting for a node to apply", 0
	})
}

// Each checkpoint that does not match the record, the project or the
// installed state holds the next generation before any intent.
func TestRestoreRefusesAMismatchedCheckpoint(t *testing.T) {
	type setup struct {
		h     *harness
		e     *Executor
		cp    *CheckpointPointer
		model *tofuModel
	}
	pointer := func(fn func(cp *CheckpointPointer)) func(s setup) {
		return func(s setup) { s.h.update(func(m *Migration) { fn(m.Checkpoint) }) }
	}
	cases := map[string]struct {
		mutate   func(s setup)
		want     string
		commands []string
	}{
		"tampered bytes": {mutate: func(s setup) {
			require.NoError(t, s.h.store.putPrivate(t.Context(), s.e.Seal, s.cp.Key, tofuState(9)))
		}, want: "does not open"},
		"wrong key": {mutate: func(s setup) {
			state, err := s.h.store.getPrivate(t.Context(), s.e.Seal, s.cp.Key, s.cp.Digest, MaxStateBytes)
			require.NoError(t, err)
			other, err := sealObject(s.e.Seal, checkpointKey(testAccount, testMigID, 1, 1, hexOf('c')), state)
			require.NoError(t, err)
			require.NoError(t, s.h.store.putObject(t.Context(), s.cp.Key, other))
		}, want: "does not open"},
		"size":    {mutate: pointer(func(cp *CheckpointPointer) { cp.Size++ }), want: "size"},
		"lineage": {mutate: pointer(func(cp *CheckpointPointer) { cp.Lineage = "other" }), want: "lineage"},
		"serial":  {mutate: pointer(func(cp *CheckpointPointer) { cp.Serial++ }), want: "serial"},
		"ledger": {mutate: pointer(func(cp *CheckpointPointer) { cp.LedgerDigest = hexOf('f') }),
			want: "changed after the checkpoint"},
		"project digest": {mutate: func(s setup) { s.h.plan.Files = map[string][]byte{"main.tf": []byte("y")} },
			want: "project of this run"},
		"applied address not in the state": {mutate: func(s setup) {
			s.h.update(func(m *Migration) {
				m.Applied = append(m.Applied, AppliedResource{Address: "aws_subnet.b", Kind: "aws_subnet", Name: "b", Action: "create", ID: "subnet-1"})
				ledger, err := ledgerDigest(m)
				require.NoError(t, err)
				m.Checkpoint.LedgerDigest = ledger
			})
		}, want: "aws_subnet.b is recorded as applied"},
		"state digest after init": {mutate: func(s setup) {
			s.model.initResult = func(res *WorkerResult) { res.State = tofuState(1) }
		}, want: "did not install the checkpoint state", commands: []string{"init"}},
		"lock digest after init": {mutate: func(s setup) {
			s.model.initResult = func(res *WorkerResult) { res.Lock = []byte("other") }
		}, want: "lock file", commands: []string{"init"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dest := newFakeDest()
			eA, wA := applyExecutor(t, h, "node-a")
			cp := firstGen(t, h, eA, wA, dest, resVPC)
			queueNext(h)
			eB, wB := applyExecutor(t, h, "node-b")
			model := newTofuModel(dest, wB, resVPC)
			c.mutate(setup{h: h, e: eB, cp: cp, model: model})

			scanAndJoin(t.Context(), eB)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Equal(t, StatusRunning, m.Status)
			assert.Contains(t, m.StatusMessage, c.want)
			assert.Equal(t, c.commands, wB.commands())
			require.NotNil(t, m.Intent)
			assert.Equal(t, int64(1), m.Intent.Gen, "no intent of the held generation")
			assert.Equal(t, IntentSettled, m.Intent.State)
			assert.Equal(t, 1, dest.createCount(resVPC.addr()))
		})
	}
}

// A restored apply that returns a state of another lineage, or an older
// serial, commits no checkpoint and is held.
func TestARestoredApplyMustReturnASuccessorState(t *testing.T) {
	cases := map[string][]byte{
		"another lineage": []byte(strings.Replace(string(tofuState(5)), testLineage, "other-lineage", 1)),
		"an older serial": tofuState(0),
	}
	for name, state := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dest := newFakeDest()
			eA, wA := applyExecutor(t, h, "node-a")
			cp := firstGen(t, h, eA, wA, dest, resVPC)
			queueNext(h)
			eB, wB := applyExecutor(t, h, "node-b")
			model := newTofuModel(dest, wB, resVPC)
			model.applyResult = func(res *WorkerResult) { res.State = state }

			scanAndJoin(t.Context(), eB)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Contains(t, m.StatusMessage, "not a successor of the restored checkpoint")
			assert.Equal(t, cp.Digest, m.Checkpoint.Digest, "no checkpoint commits")
			assert.Equal(t, IntentOpen, m.Intent.State)
		})
	}
}

// Restore checks the ledger itself, not only through the claim.
func TestRestoreRechecksTheLedger(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	firstGen(t, h, e, w, newFakeDest(), resVPC)
	m := h.record()
	m.Checkpoint.LedgerDigest = hexOf('f')
	_, err := e.restore(t.Context(), m, nil)
	var he *holdError
	require.ErrorAs(t, err, &he)
	assert.Contains(t, he.reason, "the recorded resources changed after it")
}

// The daemon restores the state and writes no import block from the
// resources that the record lists as applied.
func TestTheDaemonPathNeverImportsFromTheRecord(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	eA, wA := applyExecutor(t, h, "node-a")
	firstGen(t, h, eA, wA, dest, resVPC, resWeb)
	require.True(t, slices.ContainsFunc(h.record().Applied, func(a AppliedResource) bool { return a.ID != "" }))
	queueNext(h)
	eB, wB := applyExecutor(t, h, "node-b")
	model := newTofuModel(dest, wB, resVPC, resWeb)

	scanAndJoin(t.Context(), eB)

	assert.Equal(t, ApplyDone, h.record().ApplyState)
	assert.Equal(t, []string{"init", "plan", "apply"}, wB.commands())
	for _, files := range model.projects() {
		assert.NotContains(t, files, "recovered-imports.tf")
	}
}

// identityJob runs generation 1 with a migrated role and queues generation 2
// on node B, which reads identities from the destination.
func identityJob(t *testing.T) (*harness, *fakeDest, *Executor, *fakeWorkers, *tofuModel, *fakeIdentities) {
	h := newHarness(t)
	dest := newFakeDest()
	eA, wA := applyExecutor(t, h, "node-a")
	firstGen(t, h, eA, wA, dest, resVPC, resRole)
	queueNext(h)
	eB, wB := applyExecutor(t, h, "node-b")
	ids := &fakeIdentities{d: dest}
	eB.Identities = ids
	return h, dest, eB, wB, newTofuModel(dest, wB, resVPC, resRole), ids
}

// A role that a same-name role replaced after the checkpoint holds the job
// before the plan, or before the intent when it changes during the plan.
func TestASameNameRoleReplacementMakesNoImportOrMutation(t *testing.T) {
	cases := map[string]struct {
		during bool
		change func(dest *fakeDest)
	}{
		"replaced":             {change: func(dest *fakeDest) { dest.set(resRole.addr(), "unique_id", "AROAREPLACEMENT") }},
		"replaced during plan": {during: true, change: func(dest *fakeDest) { dest.set(resRole.addr(), "unique_id", "AROAREPLACEMENT") }},
		"deleted":              {change: func(dest *fakeDest) { dest.remove(resRole.addr()) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, dest, e, w, model, ids := identityJob(t)
			want := []string{"init"}
			if c.during {
				model.onPlan, want = func() { c.change(dest) }, []string{"init", "plan"}
			} else {
				c.change(dest)
			}

			scanAndJoin(t.Context(), e)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Contains(t, m.StatusMessage, "aws_iam_role.r is not the object that the migration made")
			assert.Equal(t, want, w.commands())
			assert.Equal(t, int64(1), m.Intent.Gen, "no intent opens")
			assert.Equal(t, IntentSettled, m.Intent.State)
			assert.Equal(t, 1, dest.createCount(resRole.addr()))
			for _, files := range model.projects() {
				assert.NotContains(t, files, "recovered-imports.tf")
			}
			require.NotEmpty(t, ids.keys)
			for _, k := range ids.keys {
				require.Error(t, h.roles.authorize(k, "iam:GetRole"), "the read session is revoked")
			}
		})
	}
}

// A role whose original ID the checkpoint does not prove, or a node that
// cannot read identities, holds the job with no command.
func TestAnUnprovenOriginalRoleIDMakesNoImportOrMutation(t *testing.T) {
	cases := map[string]struct {
		want  []tofuRes
		setup func(h *harness, e *Executor)
		msg   string
	}{
		"no unique ID": {want: []tofuRes{resVPC, {kind: "aws_iam_role", name: "r", attrs: map[string]any{"id": "migrated-role", "unique_id": ""}}},
			msg: "no original unique_id of aws_iam_role.r"},
		"applied but not in the state": {want: []tofuRes{resVPC}, setup: func(h *harness, _ *Executor) {
			h.update(func(m *Migration) {
				m.Applied = append(m.Applied, AppliedResource{Address: resRole.addr(), Kind: resRole.kind, Name: "r", Action: "create", ID: "migrated-role"})
				ledger, err := ledgerDigest(m)
				require.NoError(h.t, err)
				m.Checkpoint.LedgerDigest = ledger
			})
		}, msg: "aws_iam_role.r is recorded as applied but is not in its state"},
		"no identity reader": {want: []tofuRes{resVPC, resRole}, setup: func(_ *harness, e *Executor) { e.Identities = nil },
			msg: "cannot check the identity"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dest := newFakeDest()
			eA, wA := applyExecutor(t, h, "node-a")
			firstGen(t, h, eA, wA, dest, c.want...)
			queueNext(h)
			eB, wB := applyExecutor(t, h, "node-b")
			eB.Identities = &fakeIdentities{d: dest}
			newTofuModel(dest, wB, c.want...)
			if c.setup != nil {
				c.setup(h, eB)
			}

			scanAndJoin(t.Context(), eB)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Contains(t, m.StatusMessage, c.msg)
			assert.Zero(t, wB.opened(), "no command")
			assert.Equal(t, IntentSettled, m.Intent.State)
		})
	}
}

// An identity read that gives no answer after the plan opens no intent: the
// job fails, its permit is ready and a retry completes it.
func TestAnIdentityReadTimeoutAfterPlanFailsWithNoOpenIntent(t *testing.T) {
	h, dest, e, w, _, ids := identityJob(t)
	ids.fail = func(call int) error {
		if call == 2 {
			return context.DeadlineExceeded
		}
		return nil
	}
	h.putPermit(RetryPermit{Gen: 2, State: PermitIdle})

	scanAndJoin(t.Context(), e)

	m := h.record()
	require.Equal(t, ApplyFailed, m.ApplyState)
	assert.Equal(t, []string{"init", "plan"}, w.commands())
	assert.Equal(t, int64(1), m.Intent.Gen, "no intent opens")
	assert.Equal(t, IntentSettled, m.Intent.State)
	assert.Equal(t, PermitReady, h.permit().State)

	svc := newService(t, h, "gw-1")
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
	scanAndJoin(t.Context(), e)
	scanAndJoin(t.Context(), e)
	m = h.record()
	assert.Equal(t, ApplyDone, m.ApplyState, m.StatusMessage)
	assert.Equal(t, int64(3), m.ApplyGen)
	assert.Equal(t, 1, dest.createCount(resRole.addr()))
	assert.Equal(t, 4, ids.calls(), "two reads in each generation")
}
