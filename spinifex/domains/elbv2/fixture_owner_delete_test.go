package elbv2

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// casLog records the expected KV revision of each owner update it passes on.
type casLog struct {
	jetstream.KeyValue

	mu    sync.Mutex
	lasts []uint64
}

func (kv *casLog) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	kv.mu.Lock()
	kv.lasts = append(kv.lasts, last)
	kv.mu.Unlock()
	return kv.KeyValue.Update(ctx, key, value, last)
}

func (kv *casLog) updates() []uint64 {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	return append([]uint64(nil), kv.lasts...)
}

// deleteOwners returns an owner store whose updates are logged and whose
// leader reads are counted.
func (h *fixtureHarness) deleteOwners() (*fixtureOwnerStore, *ownerHookKV, *casLog, *int) {
	owners, kv := h.owners()
	log := &casLog{KeyValue: owners.kv}
	owners.kv = log
	reads := new(int)
	kv.beforeGet = func(string) error {
		*reads++
		return nil
	}
	return owners, kv, log, reads
}

// putOwner writes owner as the raw value of its name key.
func putOwner(t *testing.T, h *fixtureHarness, name string, owner any) (string, uint64, []byte) {
	t.Helper()
	raw, err := json.Marshal(owner)
	require.NoError(t, err)
	key := LBNameKey(name, testAccountID)
	rev, err := h.appliance.kv.Put(t.Context(), key, raw)
	require.NoError(t, err)
	return key, rev, raw
}

// The mark is one CAS at the leader-read KV revision that advances the owner
// revision by one and keeps the name, root, listener and targets. A listenerless
// owner moves from revision 1 to 2; an edited owner moves past its edit.
func TestFixtureOwnerDelete_MarkAdvancesOneRevision(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		listener *fixtureListener
		wantRev  uint64
	}{
		"listenerless": {wantRev: 2},
		"populated": {
			listener: fixtureListenerOf(newFixtureRoot("aaaa000000000001", "ovn-nlb"),
				fixtureTarget{"i-0000000a", 8080}, fixtureTarget{"i-0000000b", 8081}),
			wantRev: 3,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newFixtureHarness(t)
			owners, _, log, reads := h.deleteOwners()
			ctx := t.Context()
			root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
			key := sealedFixture(t, owners, root)
			if c.listener != nil {
				var calls int
				_, err := owners.Edit(ctx, key, root.LoadBalancerID, setListener(c.listener, &calls))
				require.NoError(t, err)
			}
			before := rawOwner(t, h.appliance, root.Name)
			readRev := kvEntry(t, h, key).Revision()
			priorUpdates := len(log.updates())
			*reads = 0

			got, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, 1, *reads, "one leader read decides the mark")
			assert.Equal(t, []uint64{readRev}, log.updates()[priorUpdates:], "one CAS at the leader-read revision")

			want := before
			want.Deleting = true
			want.OwnerRevision = c.wantRev
			assert.Equal(t, want, *got)
			stored := rawOwner(t, h.appliance, root.Name)
			assert.Equal(t, want, stored, "only the mark and the owner revision change")
			assert.Equal(t, c.listener, stored.Listener)
			entry := kvEntry(t, h, key)
			assert.Greater(t, entry.Revision(), readRev)
			if c.listener == nil {
				assert.NotContains(t, string(entry.Value()), `"listener"`, "the listenerless mark keeps the revision-1 payload")
			}

			raw, err := owners.GetSealedOwner(ctx, root.Name, testAccountID)
			require.NoError(t, err)
			require.NotNil(t, raw)
			assert.True(t, raw.Deleting, "a raw lifecycle read sees the mark")
		})
	}
}

// A repeated matching delete returns the marked owner and writes nothing.
func TestFixtureOwnerDelete_RepeatIsReadOnly(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _, log, reads := h.deleteOwners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	key := sealedFixture(t, owners, root)
	first, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	entry := kvEntry(t, h, key)
	updates := len(log.updates())
	*reads = 0

	again, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Equal(t, 1, *reads)
	assert.Len(t, log.updates(), updates, "a repeated delete makes no CAS")
	after := kvEntry(t, h, key)
	assert.Equal(t, entry.Revision(), after.Revision())
	assert.Equal(t, entry.Value(), after.Value())
}

// A missing name, a pending claim and an ARN of a replaced owner are absent and
// keep the row. An ARN outside the caller's region is absent with no read.
func TestFixtureOwnerDelete_AbsentOwnerIsNotMutated(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _, log, reads := h.deleteOwners()
	ctx := t.Context()

	got, err := owners.MarkDeleting(ctx, newFixtureRoot("aaaa000000000001", "ovn-missing").LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got, "a missing name is absent")

	pending := newFixtureRoot("aaaa000000000001", "ovn-pending")
	claim, _, err := owners.Begin(ctx, pending)
	require.NoError(t, err)
	got, err = owners.MarkDeleting(ctx, pending.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got, "a pending claim is absent")
	assert.Equal(t, claim.Revision, kvEntry(t, h, claim.Key).Revision())

	stale := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	replacement := newFixtureRoot("bbbb000000000002", "ovn-nlb")
	key := sealedFixture(t, owners, replacement)
	entry := kvEntry(t, h, key)
	updates := len(log.updates())
	got, err = owners.MarkDeleting(ctx, stale.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got, "a stale ARN does not reach the replacement owner")
	assert.Len(t, log.updates(), updates)
	assert.Equal(t, entry.Revision(), kvEntry(t, h, key).Revision())
	assert.False(t, rawOwner(t, h.appliance, replacement.Name).Deleting)

	*reads = 0
	got, err = owners.MarkDeleting(ctx, replacement.LoadBalancerArn, "us-east-1", testAccountID)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Zero(t, *reads, "an ARN of another region is absent before any read")
}

// A stored root whose identity contradicts its key or itself is an error before
// the requested ARN is compared, and the row stays as it is. A malformed row is
// an error, not an absence.
func TestFixtureOwnerDelete_ContradictoryIdentityIsAnError(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _, log, _ := h.deleteOwners()
	ctx := t.Context()

	cases := map[string]func(root *LoadBalancerRecord){
		"root name":    func(root *LoadBalancerRecord) { root.Name = "ovn-other" },
		"root account": func(root *LoadBalancerRecord) { root.AccountID = "210987654321" },
		"ARN region": func(root *LoadBalancerRecord) {
			root.LoadBalancerArn = resourcearn.FormatELBv2LoadBalancer("us-east-1", testAccountID, root.Name, root.LoadBalancerID, root.Type)
		},
		"ARN ID": func(root *LoadBalancerRecord) {
			root.LoadBalancerArn = resourcearn.FormatELBv2LoadBalancer(fixtureRegion, testAccountID, root.Name, "bbbb000000000002", root.Type)
		},
		"root type": func(root *LoadBalancerRecord) { root.Type = LoadBalancerTypeApplication },
	}
	for name, mutate := range cases {
		root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
		arn := root.LoadBalancerArn
		mutate(root)
		owner := fixtureOwner{OwnerID: root.LoadBalancerID, ClaimedAt: h.clock.now(), OwnerRevision: 1, Sealed: true, Root: root}
		key, rev, raw := putOwner(t, h, "ovn-nlb", owner)
		updates := len(log.updates())

		for _, requested := range []string{arn, newFixtureRoot("cccc000000000003", "ovn-nlb").LoadBalancerArn} {
			got, err := owners.MarkDeleting(ctx, requested, fixtureRegion, testAccountID)
			require.ErrorIs(t, err, errFixtureIdentity, name)
			assert.Nil(t, got, name)
		}
		assert.Len(t, log.updates(), updates, name)
		entry := kvEntry(t, h, key)
		assert.Equal(t, rev, entry.Revision(), name)
		assert.Equal(t, raw, entry.Value(), name)
	}

	key := LBNameKey("ovn-bad", testAccountID)
	_, err := h.appliance.kv.Put(ctx, key, []byte(`{"ownerId":"aaaa000000000001"}`))
	require.NoError(t, err)
	got, err := owners.MarkDeleting(ctx, newFixtureRoot("aaaa000000000001", "ovn-bad").LoadBalancerArn, fixtureRegion, testAccountID)
	require.ErrorIs(t, err, errFixtureClaimMalformed)
	assert.Nil(t, got)
}

// Deletion protection on the row read for the CAS refuses the mark and writes
// nothing.
func TestFixtureOwnerDelete_ProtectedOwnerIsRefused(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _, log, _ := h.deleteOwners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	root.Attributes = map[string]string{AttrDeletionProtection: "true"}
	key := sealedFixture(t, owners, root)
	entry := kvEntry(t, h, key)
	updates := len(log.updates())

	got, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.ErrorIs(t, err, errFixtureProtected)
	assert.Nil(t, got)
	assert.Len(t, log.updates(), updates)
	assert.Equal(t, entry.Revision(), kvEntry(t, h, key).Revision())
}

// Two deletes that read the same revision store one mark. The loser's CAS is a
// definite conflict, and its re-read returns the marked owner with no write.
func TestFixtureOwnerDelete_CompetingDeletesStoreOneMark(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, kv, log, _ := h.deleteOwners()
	other, _, otherLog, _ := h.deleteOwners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	key := sealedFixture(t, owners, root)
	readRev := kvEntry(t, h, key).Revision()
	updates := len(log.updates())

	var winner *fixtureOwner
	kv.beforeUpdate = func(string) {
		kv.beforeUpdate = nil
		var err error
		winner, err = other.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
		require.NoError(t, err)
	}
	conflicts := 0
	kv.afterUpdate = func(_ string, err error) error {
		if definiteKVConflict(err) {
			conflicts++
		}
		return err
	}
	got, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, winner, got)
	assert.Equal(t, 1, conflicts, "the loser's CAS is refused")
	assert.Equal(t, []uint64{readRev}, log.updates()[updates:], "the loser makes one CAS")
	assert.Equal(t, []uint64{readRev}, otherLog.updates(), "the winner makes one CAS")
	stored := rawOwner(t, h.appliance, root.Name)
	assert.True(t, stored.Deleting)
	assert.Equal(t, uint64(2), stored.OwnerRevision)
}

// A mark with an unknown write outcome is success only when the leader re-read
// shows the marked owner. Otherwise it is errFixtureDeleteUncertain.
func TestFixtureOwnerDelete_UncertainResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cases := map[string]struct {
		hook     func(t *testing.T, kv *ownerHookKV, other *fixtureOwnerStore, key, owner string)
		wantErr  bool
		readFail bool
		wantRev  uint64
		wantMark bool
	}{
		"stored, answer lost": {
			hook: func(t *testing.T, kv *ownerHookKV, _ *fixtureOwnerStore, _, _ string) {
				kv.afterUpdate = func(_ string, err error) error {
					require.NoError(t, err)
					return nats.ErrTimeout
				}
			},
			wantRev:  2,
			wantMark: true,
		},
		"not stored, newer edit": {
			hook: func(t *testing.T, kv *ownerHookKV, other *fixtureOwnerStore, key, owner string) {
				kv.beforeUpdate = func(string) {
					kv.beforeUpdate = nil
					var n int
					_, err := other.Edit(ctx, key, owner, setListener(fixtureListenerOf(newFixtureRoot(owner, "ovn-nlb")), &n))
					require.NoError(t, err)
				}
				kv.afterUpdate = func(_ string, err error) error {
					require.True(t, definiteKVConflict(err), "the stale mark must not be stored")
					return nats.ErrTimeout
				}
			},
			wantErr: true,
			wantRev: 2,
		},
		"stored, re-read fails": {
			hook: func(t *testing.T, kv *ownerHookKV, _ *fixtureOwnerStore, _, _ string) {
				kv.afterUpdate = func(_ string, err error) error {
					require.NoError(t, err)
					kv.beforeGet = func(string) error { return errInjectedRead }
					return nats.ErrTimeout
				}
			},
			wantErr:  true,
			readFail: true,
			wantRev:  2,
			wantMark: true,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newFixtureHarness(t)
			owners, kv := h.owners()
			other, _ := h.owners()
			root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
			key := sealedFixture(t, owners, root)
			c.hook(t, kv, other, key, root.LoadBalancerID)

			got, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
			if c.wantErr {
				require.ErrorIs(t, err, errFixtureDeleteUncertain)
				require.ErrorIs(t, err, nats.ErrTimeout)
				assert.Nil(t, got)
				if c.readFail {
					require.ErrorIs(t, err, errInjectedRead)
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.True(t, got.Deleting)
				assert.Equal(t, c.wantRev, got.OwnerRevision)
			}
			stored := rawOwner(t, h.appliance, root.Name)
			assert.Equal(t, c.wantRev, stored.OwnerRevision)
			assert.Equal(t, c.wantMark, stored.Deleting)
		})
	}
}

// A marked owner refuses every edit before the edit runs, also an edit that
// would return the equal listener.
func TestFixtureOwnerDelete_EditRefusesMarkedOwner(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _, log, _ := h.deleteOwners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	key := sealedFixture(t, owners, root)
	listener := fixtureListenerOf(root, fixtureTarget{"i-0000000a", 8080})
	var calls int
	_, err := owners.Edit(ctx, key, root.LoadBalancerID, setListener(listener, &calls))
	require.NoError(t, err)
	_, err = owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	entry := kvEntry(t, h, key)
	updates := len(log.updates())

	for name, edit := range map[string]fixtureEdit{
		"equal listener": setListener(listener, &calls),
		"new target":     addTargets(&calls, nil, fixtureTarget{"i-0000000b", 8080}),
	} {
		calls = 0
		got, err := owners.Edit(ctx, key, root.LoadBalancerID, edit)
		require.ErrorIs(t, err, errFixtureDeleting, name)
		assert.Nil(t, got, name)
		assert.Zero(t, calls, name)
	}
	assert.Len(t, log.updates(), updates)
	assert.Equal(t, entry.Revision(), kvEntry(t, h, key).Revision())
}

// A delete that lands while an edit holds its CAS wins. The edit's CAS is
// refused, its re-read sees the mark, and the marked snapshot stays.
func TestFixtureOwnerDelete_DeleteWinsAgainstHeldEdit(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, kv := h.owners()
	other, _ := h.owners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	key := sealedFixture(t, owners, root)
	listener := fixtureListenerOf(root, fixtureTarget{"i-0000000a", 8080})
	var calls int
	_, err := owners.Edit(ctx, key, root.LoadBalancerID, setListener(listener, &calls))
	require.NoError(t, err)

	kv.beforeUpdate = func(string) {
		kv.beforeUpdate = nil
		_, err := other.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
		require.NoError(t, err)
	}
	var refused bool
	kv.afterUpdate = func(_ string, err error) error {
		refused = definiteKVConflict(err)
		return err
	}
	calls = 0
	got, err := owners.Edit(ctx, key, root.LoadBalancerID, addTargets(&calls, nil, fixtureTarget{"i-0000000b", 8080}))
	require.ErrorIs(t, err, errFixtureDeleting)
	assert.Nil(t, got)
	assert.True(t, refused, "the held edit's CAS is refused")
	assert.Equal(t, 1, calls, "the edit does not run again on the marked owner")
	stored := rawOwner(t, h.appliance, root.Name)
	assert.True(t, stored.Deleting)
	assert.Equal(t, uint64(3), stored.OwnerRevision)
	assert.Equal(t, listener, stored.Listener)
}

// A marked owner keeps its name busy for the same and for another load
// balancer ID, also after the claim TTL.
func TestFixtureOwnerDelete_BeginStaysBusy(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, _ := h.owners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	key := sealedFixture(t, owners, root)
	_, err := owners.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
	require.NoError(t, err)
	h.clock.advance(h.appliance.claimTTL + time.Second)
	entry := kvEntry(t, h, key)

	for _, id := range []string{root.LoadBalancerID, "bbbb000000000002"} {
		claim, sealed, err := owners.Begin(ctx, newFixtureRoot(id, root.Name))
		require.ErrorIs(t, err, errFixtureNameBusy, id)
		assert.Nil(t, claim, id)
		assert.Nil(t, sealed, id, "a marked root is not returned to a create")
	}
	assert.Equal(t, entry.Revision(), kvEntry(t, h, key).Revision())
}

// A seal whose answer is lost after a delete marked the same owner fails
// closed with errFixtureDeleting. It is not a lost owner, so the row stays.
func TestFixtureOwnerDelete_LostSealAnswerAfterMark(t *testing.T) {
	t.Parallel()
	h := newFixtureHarness(t)
	owners, kv := h.owners()
	other, _ := h.owners()
	ctx := t.Context()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	claim, _, err := owners.Begin(ctx, root)
	require.NoError(t, err)

	kv.afterUpdate = func(_ string, err error) error {
		require.NoError(t, err, "the seal must reach the server")
		kv.afterUpdate = nil
		_, err = other.MarkDeleting(ctx, root.LoadBalancerArn, fixtureRegion, testAccountID)
		require.NoError(t, err)
		return nats.ErrTimeout
	}
	out, err := owners.Seal(ctx, claim)
	require.ErrorIs(t, err, errFixtureDeleting)
	require.NotErrorIs(t, err, errFixtureOwnerLost)
	require.NotErrorIs(t, err, errFixtureSealRejected)
	assert.Nil(t, out, "a marked root is not returned as created")
	stored := rawOwner(t, h.appliance, root.Name)
	assert.True(t, stored.Deleting)
	assert.Equal(t, uint64(2), stored.OwnerRevision)
}

// A previous owner shape and the new listenerless terminal shape decode. A
// mark on a pending owner, at revision 1, or with a listener that contradicts
// the revision before the mark is malformed.
func TestFixtureOwnerDelete_DecodeShapes(t *testing.T) {
	t.Parallel()
	root := newFixtureRoot("aaaa000000000001", "ovn-nlb")
	at := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	l := fixtureListenerOf(root, fixtureTarget{"i-0000000a", 8080})
	owner := func(rev uint64, sealed, deleting bool, listener *fixtureListener) []byte {
		raw, err := json.Marshal(fixtureOwner{OwnerID: root.LoadBalancerID, ClaimedAt: at, OwnerRevision: rev,
			Sealed: sealed, Root: root, Listener: listener, Deleting: deleting})
		require.NoError(t, err)
		return raw
	}
	valid := map[string][]byte{
		"pending":              owner(1, false, false, nil),
		"sealed revision 1":    owner(1, true, false, nil),
		"sealed with listener": owner(2, true, false, l),
		"listenerless marked":  owner(2, true, true, nil),
		"populated marked":     owner(3, true, true, l),
	}
	for name, raw := range valid {
		_, err := decodeFixtureOwner(raw)
		require.NoError(t, err, name)
	}
	got, err := decodeFixtureOwner(valid["listenerless marked"])
	require.NoError(t, err)
	assert.True(t, got.Deleting)
	assert.NotContains(t, string(valid["sealed revision 1"]), `"deleting"`, "an unmarked owner keeps its previous shape")

	malformed := map[string][]byte{
		"marked pending":                owner(1, false, true, nil),
		"marked pending at revision 2":  owner(2, false, true, nil),
		"marked at revision 1":          owner(1, true, true, nil),
		"marked listenerless with edit": owner(3, true, true, nil),
		"marked listener at revision 2": owner(2, true, true, l),
		"null mark":                     []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"deleting":null`, 1)),
		"false mark":                    []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"deleting":false`, 1)),
		"string mark":                   []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"deleting":"true"`, 1)),
		"conflicting mark alias":        []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"deleting":true,"Deleting":false`, 1)),
		"null mark alias":               []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"Deleting":null`, 1)),
		"true mark alias":               []byte(strings.Replace(string(owner(3, true, true, l)), `"deleting":true`, `"DELETING":true`, 1)),
		"sealed alias":                  []byte(strings.Replace(string(owner(2, true, false, l)), `"sealed":true`, `"Sealed":true`, 1)),
		"folded sealed alias":           []byte(strings.Replace(string(owner(2, true, false, l)), `"sealed":true`, "\"\u017fealed\":true", 1)),
	}
	for name, raw := range malformed {
		_, err := decodeFixtureOwner(raw)
		assert.ErrorIs(t, err, errFixtureClaimMalformed, name)
	}
}

// A create whose seal result resolves to its own root after a delete marked it
// fails closed. The create does not invalidate the root or clear its slots.
func TestFixtureOwnerDelete_SealRecoveryKeepsMarkedSlots(t *testing.T) {
	t.Parallel()
	f := newFenceFixture(t)
	ctx := t.Context()
	claim := f.begin(f.admit, f.root("aaaa000000000001"))
	arn := claimOwner(f.t, claim).Root.LoadBalancerArn

	marked := false
	f.admitKV.setBefore(func(op, key string) {
		if op != "Update" || key != claim.Key || marked {
			return
		}
		marked = true
		_, err := f.del.Seal(ctx, claim)
		require.NoError(t, err)
		_, err = f.del.MarkDeleting(ctx, arn, fixtureRegion, testAccountID)
		require.NoError(t, err)
	})
	out, err := f.admit.admitAndSeal(ctx, claim)
	require.ErrorIs(t, err, errFixtureDeleting)
	assert.Nil(t, out)
	require.True(t, marked, "the delete ran before the create's seal")
	owner := claimOwner(f.t, claim).OwnerID
	assert.Equal(t, owner, f.slotOwner(f.vpcSlot()), "the marked owner keeps its VPC slot")
	assert.Equal(t, owner, f.slotOwner(f.subnetSlot()), "the marked owner keeps its subnet slot")
	require.True(t, f.claimPresent(claim.Key))
	stored, err := f.del.GetSealedOwner(ctx, claimOwner(f.t, claim).Root.Name, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, stored.Deleting)
	requireFenceCode(t, f.deleteSubnet(), awserrors.ErrorDependencyViolation)
}
