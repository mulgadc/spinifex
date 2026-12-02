package elbv2

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const applianceID = "lb-0000000000000a"

// shareClock gives the shared name store the fixture clock, so one advance
// ages both the fixture owner and the shared claim check.
func (h *ovnCreateHarness) shareClock() { h.svc.store.now = h.clock.now }

// nameRow reads the exact bytes and revision of the name key, outside the
// wrapped KV. ok is false when the key is absent.
func (h *ovnCreateHarness) nameRow(name string) (value []byte, rev uint64, ok bool) {
	entry, err := h.bucket(KVBucketELBv2).Get(h.t.Context(), LBNameKey(name, testAccountID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, false
	}
	require.NoError(h.t, err)
	return entry.Value(), entry.Revision(), true
}

func (h *ovnCreateHarness) putNameRow(name string, value []byte) {
	_, err := h.bucket(KVBucketELBv2).Put(h.t.Context(), LBNameKey(name, testAccountID), value)
	require.NoError(h.t, err)
}

// A synchronous appliance create of the same name after the claim TTL keeps a
// sealed or marked fixture owner: duplicate, one name lookup, no write.
func TestOVNFixtureName_SyncCreateKeepsRetainedClaim(t *testing.T) {
	for name, marked := range map[string]bool{"marked owner": true, "live sealed owner": false} {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			p := h.projected(true)
			h.restart()
			h.shareClock()
			if marked {
				require.NoError(t, h.deleteLB(p.root.LoadBalancerArn, testAccountID))
			}
			value, rev, ok := h.nameRow(p.root.Name)
			require.True(t, ok)
			ipamBefore, ipamRev := h.ipamRow(h.subnetID)
			sideBefore := h.sideEffects()
			h.clock.advance(lbNameClaimTTL + time.Second)
			h.takeOps()

			_, err := h.svc.CreateLoadBalancerSync(h.input(p.root.Name, h.subnetID, h.groups[0]), testAccountID)
			code, _, _ := awserrors.ResolveErrorDetail(err)
			assert.Equal(t, awserrors.ErrorELBv2DuplicateLoadBalancer, code, "error: %v", err)
			nameKey := LBNameKey(p.root.Name, testAccountID)
			ops := h.takeOps()[KVBucketELBv2]
			assert.Equal(t, 1, countOps(ops, "Keys *"), "only the first name lookup lists the bucket: %v", ops)
			assert.Zero(t, countOps(ops, "Update "+nameKey)+countOps(ops, "Delete "+nameKey), "no name write: %v", ops)

			after, afterRev, ok := h.nameRow(p.root.Name)
			assert.True(t, ok, "the owner keeps its name key")
			assert.Equal(t, string(value), string(after), "the owner bytes stay")
			assert.Equal(t, rev, afterRev)
			vpc, subnet := h.parentsBlocked()
			assert.True(t, vpc, "the VPC slot still blocks")
			assert.True(t, subnet, "the subnet slot still blocks")
			assert.Equal(t, sideBefore, h.sideEffects(), "no ENI, group, route or address change")
			assert.Zero(t, h.launches())
			h.openVIPs()
			row, rowRev := h.ipamRow(h.subnetID)
			assert.Equal(t, ipamBefore, row)
			assert.Equal(t, ipamRev, rowRev)
			h.requireOneVIP(p.root.LoadBalancerID, p.vip)
		})
	}
}

// The shared claim check keeps any row that names a deletion field or a sealed
// fixture owner. Expired appliance claims and pending fixture claims are still
// taken over as before.
func TestOVNFixtureName_SharedClaimTakeover(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.shareClock()
	created := h.sealedOVN("ovn-nlb")
	owner := h.owner("ovn-nlb")
	require.NotNil(t, created)
	populated, err := json.Marshal(owner)
	require.NoError(t, err)
	withMark := func(mark string) []byte {
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(populated, &row))
		row["deleting"] = json.RawMessage(mark)
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		return raw
	}
	expired := h.clock.now().Add(-lbNameClaimTTL - time.Second)
	timestamped, err := json.Marshal(lbNameClaim{OwnerID: applianceID, ClaimedAt: expired})
	require.NoError(t, err)
	pending, err := json.Marshal(fixtureOwner{OwnerID: owner.OwnerID, ClaimedAt: expired, OwnerRevision: fixtureOwnerRevision, Root: owner.Root})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		row      []byte
		retained bool
	}{
		"sealed fixture owner":       {populated, true},
		"marked fixture owner":       {withMark("true"), true},
		"null deletion field":        {withMark("null"), true},
		"false deletion field":       {withMark("false"), true},
		"sealed alias":               {[]byte(strings.Replace(string(populated), `"sealed":true`, `"Sealed":true`, 1)), true},
		"null deletion alias":        {[]byte(strings.Replace(string(populated), `"sealed":true`, `"Sealed":true,"Deleting":null`, 1)), true},
		"conflicting deletion alias": {[]byte(strings.Replace(string(populated), `"sealed":true`, `"sealed":true,"deleting":true,"Deleting":false`, 1)), true},
		"expired timestamped claim":  {timestamped, false},
		"bare legacy claim":          {[]byte(applianceID), false},
		"expired pending fixture":    {pending, false},
	} {
		t.Run(name, func(t *testing.T) {
			h.putNameRow("ovn-nlb", tc.row)
			_, rev, _ := h.nameRow("ovn-nlb")
			h.clock.advance(lbNameClaimTTL + time.Second)
			ok, dup, err := h.svc.store.ClaimLBName(t.Context(), "ovn-nlb", testAccountID, "lb-0000000000000b")
			after, afterRev, _ := h.nameRow("ovn-nlb")
			if tc.retained {
				require.ErrorIs(t, err, errLBNameRetained)
				assert.False(t, ok)
				assert.False(t, dup)
				assert.Equal(t, string(tc.row), string(after), "the row stays")
				assert.Equal(t, rev, afterRev)
				return
			}
			require.NoError(t, err)
			assert.True(t, ok, "an expired claim is taken over")
			assert.False(t, dup)
			assert.Equal(t, "lb-0000000000000b", decodeLBNameClaim(after).OwnerID)
		})
	}
}

// A late appliance release, after a fixture took the freed name and recorded
// deletion, reads the row and writes nothing.
func TestOVNFixtureName_LateApplianceReleaseKeepsMarkedOwner(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.shareClock()
	ok, _, err := h.svc.store.ClaimLBName(t.Context(), "ovn-nlb", testAccountID, applianceID)
	require.NoError(t, err)
	require.True(t, ok)
	h.svc.releaseLBNameClaim(t.Context(), "ovn-nlb", testAccountID, applianceID)
	_, _, ok = h.nameRow("ovn-nlb")
	require.False(t, ok, "the first delete frees the name")

	created := h.sealedOVN("ovn-nlb")
	require.NoError(t, h.deleteLB(*created.LoadBalancerArn, testAccountID))
	value, rev, ok := h.nameRow("ovn-nlb")
	require.True(t, ok)
	h.takeOps()

	h.svc.releaseLBNameClaim(t.Context(), "ovn-nlb", testAccountID, applianceID)
	nameKey := LBNameKey("ovn-nlb", testAccountID)
	assert.Equal(t, []string{"Get " + nameKey}, h.takeOps()[KVBucketELBv2], "the late release only reads")
	after, afterRev, ok := h.nameRow("ovn-nlb")
	require.True(t, ok, "the marked owner keeps its name")
	assert.Equal(t, string(value), string(after))
	assert.Equal(t, rev, afterRev)
	assert.True(t, h.owner("ovn-nlb").Deleting)
	vpc, subnet := h.parentsBlocked()
	assert.True(t, vpc)
	assert.True(t, subnet)
}

// ReleaseLBName deletes only its own appliance claim, at the revision it read,
// for both legacy claim formats.
func TestOVNFixtureName_ReleaseIsOwnerScoped(t *testing.T) {
	stamp := func(id string) []byte {
		raw, err := json.Marshal(lbNameClaim{OwnerID: id, ClaimedAt: time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)})
		require.NoError(t, err)
		return raw
	}
	formats := map[string]func(id string) []byte{
		"timestamped": stamp,
		"bare":        func(id string) []byte { return []byte(id) },
	}
	for format, claim := range formats {
		t.Run(format+"/matching owner", func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.putNameRow("app-lb", claim(applianceID))
			require.NoError(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID))
			_, _, ok := h.nameRow("app-lb")
			assert.False(t, ok, "the owner's claim is released")
			require.NoError(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID), "a repeat release succeeds")
		})
		t.Run(format+"/other owner", func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.putNameRow("app-lb", claim("lb-0000000000000b"))
			_, rev, _ := h.nameRow("app-lb")
			require.NoError(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID))
			after, afterRev, ok := h.nameRow("app-lb")
			require.True(t, ok, "another owner's claim stays")
			assert.Equal(t, string(claim("lb-0000000000000b")), string(after))
			assert.Equal(t, rev, afterRev)
		})
		t.Run(format+"/replaced before the delete", func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.putNameRow("app-lb", claim(applianceID))
			h.elbKV.beforeDelete(LBNameKey("app-lb", testAccountID), func() { h.putNameRow("app-lb", claim("lb-0000000000000b")) })
			require.NoError(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID))
			after, _, ok := h.nameRow("app-lb")
			require.True(t, ok, "the replacement stays")
			assert.Equal(t, string(claim("lb-0000000000000b")), string(after))
		})
		t.Run(format+"/rewritten by the same owner before the delete", func(t *testing.T) {
			h := newOVNCreateHarness(t)
			h.putNameRow("app-lb", claim(applianceID))
			h.elbKV.beforeDelete(LBNameKey("app-lb", testAccountID), func() { h.putNameRow("app-lb", claim(applianceID)) })
			require.NoError(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID))
			_, _, ok := h.nameRow("app-lb")
			assert.False(t, ok, "a recheck of the same owner releases the newer revision")
			ops := h.takeOps()[KVBucketELBv2]
			assert.Equal(t, 2, countOps(ops, "Delete "+LBNameKey("app-lb", testAccountID)), "one refused and one exact delete: %v", ops)
		})
	}
	t.Run("unreadable claim", func(t *testing.T) {
		h := newOVNCreateHarness(t)
		h.putNameRow("app-lb", stamp(applianceID))
		h.elbKV.setFailGetPrefix(KeyPrefixLBName, errInjectedRead)
		require.Error(t, h.svc.store.ReleaseLBName(t.Context(), "app-lb", testAccountID, applianceID))
		h.elbKV.setFailGet(nil)
		_, _, ok := h.nameRow("app-lb")
		assert.True(t, ok, "unreadable evidence deletes nothing")
		ops := h.takeOps()[KVBucketELBv2]
		assert.Zero(t, countOps(ops, "Delete "+LBNameKey("app-lb", testAccountID)), "%v", ops)
	})
}
