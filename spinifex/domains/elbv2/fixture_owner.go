package elbv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// realizationOVN marks a load balancer whose data path OVN builds.
const realizationOVN = "ovn"

// fixtureOwnerRevision is the owner revision a new root is created and sealed at.
// Each accepted listener or target edit advances it by one.
const fixtureOwnerRevision = 1

var (
	// errFixtureNameBusy reports an account/name held by another owner that has
	// not expired, or by a sealed root of another load balancer.
	errFixtureNameBusy = errors.New("elbv2: load balancer name is owned by another create")
	// errFixtureOwnerLost reports that the claim no longer holds the caller's
	// pending root, so the caller may not seal or invalidate it.
	errFixtureOwnerLost = errors.New("elbv2: load balancer name claim is no longer owned")
	// errFixtureSealed reports an attempt to invalidate a sealed root.
	errFixtureSealed = errors.New("elbv2: load balancer root is sealed")
	// errFixtureClaimMalformed reports a claim value that is not a complete
	// fixture owner. The store never takes over or hides such a value.
	errFixtureClaimMalformed = errors.New("elbv2: load balancer name claim is malformed")
	// errFixtureSealRejected reports a seal write known not to be stored, with
	// the claim re-read still pending at the caller's revision.
	errFixtureSealRejected = errors.New("elbv2: load balancer seal was rejected")
	// errFixtureDeleting reports an edit or a seal result against an owner that
	// carries the deletion mark. The owner and its slots stay as they are.
	errFixtureDeleting = errors.New("elbv2: load balancer is being deleted")
	// errFixtureProtected reports a delete of an owner with deletion protection.
	errFixtureProtected = errors.New("elbv2: load balancer has deletion protection")
	// errFixtureIdentity reports a stored root whose name, account, region, ID or
	// ARN contradicts its key or one another.
	errFixtureIdentity = errors.New("elbv2: load balancer owner contradicts its key")
	// errFixtureDeleteUncertain reports a deletion mark whose write outcome is
	// unknown and whose re-read does not show the marked owner.
	errFixtureDeleteUncertain = errors.New("elbv2: load balancer delete outcome is unknown")
)

// fixtureOwner is the value at the account/name claim key. OwnerID and
// ClaimedAt keep the appliance claim format; the root is readable only after
// the claim is sealed. A sealed owner past the initial revision has a listener.
// Deleting marks a sealed owner one revision past its last listener state.
type fixtureOwner struct {
	OwnerID       string              `json:"ownerId"`
	ClaimedAt     time.Time           `json:"claimedAt"`
	OwnerRevision uint64              `json:"ownerRevision,omitempty"`
	Sealed        bool                `json:"sealed,omitempty"`
	Root          *LoadBalancerRecord `json:"root,omitempty"`
	Listener      *fixtureListener    `json:"listener,omitempty"`
	Deleting      bool                `json:"deleting,omitempty"`
}

// fixtureClaim is a claim held by the caller: its key, the KV revision the
// caller wrote and the owner bytes at that revision. Seal uses those bytes, so
// a caller change to its root after Begin cannot reach the sealed root.
type fixtureClaim struct {
	Key      string
	Revision uint64
	pending  []byte
}

// snapshot decodes the persisted pending owner. Store logic reads the owner
// token, parents and root only from it.
func (c *fixtureClaim) snapshot() (fixtureOwner, error) {
	owner, err := decodeFixtureOwner(c.pending)
	if err != nil {
		return fixtureOwner{}, fmt.Errorf("pending claim %s: %w", c.Key, err)
	}
	return owner, nil
}

func newFixtureClaim(key string, revision uint64, raw []byte) (*fixtureClaim, error) {
	if _, err := decodeFixtureOwner(raw); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return &fixtureClaim{Key: key, Revision: revision, pending: raw}, nil
}

// fixtureOwnerStore keeps each OVN load balancer root in its account/name
// claim, outside the appliance lb. prefix. Owner and slot reads that decide a
// write or a dependency come from the stream leader, and kv makes the writes.
type fixtureOwnerStore struct {
	kv        jetstream.KeyValue
	leaderGet fixtureLeaderGet
	parents   *ec2vpc.Parents
	now       func() time.Time
	claimTTL  time.Duration
}

func newFixtureOwnerStore(s *Store, parents *ec2vpc.Parents) *fixtureOwnerStore {
	return &fixtureOwnerStore{kv: s.kv, leaderGet: leaderGetOf(s.js, KVBucketELBv2), parents: parents, now: s.now, claimTTL: s.claimTTL}
}

func decodeFixtureOwner(raw []byte) (fixtureOwner, error) {
	var owner fixtureOwner
	if err := json.Unmarshal(raw, &owner); err != nil {
		return fixtureOwner{}, fmt.Errorf("%w: %w", errFixtureClaimMalformed, err)
	}
	// base is the revision of the listener state, before any deletion mark.
	base := owner.OwnerRevision
	if owner.Deleting {
		base--
	}
	if owner.OwnerID == "" || owner.ClaimedAt.IsZero() || owner.OwnerRevision < fixtureOwnerRevision ||
		base < fixtureOwnerRevision || (owner.Deleting && !owner.Sealed) ||
		owner.Root == nil || owner.Root.LoadBalancerID != owner.OwnerID ||
		(owner.Listener == nil) != (base == fixtureOwnerRevision) ||
		(!owner.Sealed && owner.OwnerRevision != fixtureOwnerRevision) {
		return fixtureOwner{}, errFixtureClaimMalformed
	}
	if owner.Listener != nil {
		if err := owner.Listener.check(owner.Root); err != nil {
			return fixtureOwner{}, fmt.Errorf("%w: %w", errFixtureClaimMalformed, err)
		}
	}
	return owner, nil
}

// definiteKVConflict is true when the server refused a conditional write, so
// the write did not happen. Any other error leaves the outcome unknown.
func definiteKVConflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch) ||
		kvstore.IsRevisionConflict(err)
}

// sealWriteRejected is true only for errors that prove the write was not
// stored: the client's payload check before publish, and the stream's
// message-size refusal. Every other error leaves the outcome unknown.
func sealWriteRejected(err error) bool {
	if errors.Is(err, nats.ErrMaxPayload) {
		return true
	}
	apiErr, ok := errors.AsType[*jetstream.APIError](err)
	return ok && apiErr.ErrorCode == jetstream.JSErrCodeStreamMessageExceedsMaximum
}

func (f *fixtureOwnerStore) read(ctx context.Context, key string) (jetstream.KeyValueEntry, *fixtureOwner, error) {
	entry, err := f.leaderGet(ctx, key)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("kv get %s: %w", key, err)
	}
	owner, err := decodeFixtureOwner(entry.Value())
	if err != nil {
		return nil, nil, fmt.Errorf("decode %s: %w", key, err)
	}
	return entry, &owner, nil
}

// Begin claims the root's account/name with a pending root. sealed is
// non-nil when a sealed root already holds the name, so the caller can compare
// it with the request. A pending claim of another owner blocks until it expires.
func (f *fixtureOwnerStore) Begin(ctx context.Context, root *LoadBalancerRecord) (claim *fixtureClaim, sealed *LoadBalancerRecord, err error) {
	if root == nil || root.LoadBalancerID == "" || root.Name == "" || root.AccountID == "" {
		return nil, nil, errors.New("elbv2: fixture root needs an ID, name and account")
	}
	key := LBNameKey(root.Name, root.AccountID)
	owner := fixtureOwner{OwnerID: root.LoadBalancerID, ClaimedAt: f.now(), OwnerRevision: fixtureOwnerRevision, Root: root}
	value, err := json.Marshal(owner)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal fixture owner %s: %w", key, err)
	}
	for range maxLBNameClaimRetries {
		rev, cerr := f.kv.Create(ctx, key, value)
		if cerr == nil {
			c, err := newFixtureClaim(key, rev, value)
			return c, nil, err
		}
		entry, cur, rerr := f.read(ctx, key)
		if rerr != nil {
			return nil, nil, rerr
		}
		if cur == nil {
			if definiteKVConflict(cerr) {
				continue
			}
			return nil, nil, fmt.Errorf("kv create %s: %w", key, cerr)
		}
		if cur.Deleting {
			return nil, nil, errFixtureNameBusy
		}
		if cur.OwnerID == root.LoadBalancerID {
			if cur.Sealed {
				return nil, cur.Root, nil
			}
			c, err := newFixtureClaim(key, entry.Revision(), entry.Value())
			return c, nil, err
		}
		if cur.Sealed {
			return nil, cur.Root, nil
		}
		if f.now().Sub(cur.ClaimedAt) < f.claimTTL {
			return nil, nil, errFixtureNameBusy
		}
		rev, uerr := f.kv.Update(ctx, key, value, entry.Revision())
		if uerr == nil {
			c, err := newFixtureClaim(key, rev, value)
			return c, nil, err
		}
		if !definiteKVConflict(uerr) {
			if _, after, aerr := f.read(ctx, key); aerr == nil && after != nil && after.OwnerID == root.LoadBalancerID && !after.Sealed {
				continue
			}
			return nil, nil, fmt.Errorf("kv update %s: %w", key, uerr)
		}
	}
	return nil, nil, fmt.Errorf("elbv2: claim fixture name %s exhausted retries", key)
}

// Seal makes the pending root readable by a CAS of the exact claim revision.
// A failed write is resolved by re-reading the claim: the caller's own sealed
// root is success, also after a later edit advanced it, unless it is now
// marked for deletion, which is errFixtureDeleting. A missing or replaced
// claim is errFixtureOwnerLost, and a known rejection with the claim still at
// its revision is errFixtureSealRejected.
func (f *fixtureOwnerStore) Seal(ctx context.Context, claim *fixtureClaim) (*LoadBalancerRecord, error) {
	sealed, err := claim.snapshot()
	if err != nil {
		return nil, err
	}
	if sealed.Sealed {
		return nil, fmt.Errorf("pending claim %s: %w", claim.Key, errFixtureClaimMalformed)
	}
	sealed.Sealed = true
	value, err := json.Marshal(sealed)
	if err != nil {
		return nil, fmt.Errorf("marshal fixture owner %s: %w", claim.Key, err)
	}
	_, uerr := f.kv.Update(ctx, claim.Key, value, claim.Revision)
	if uerr == nil {
		return sealed.Root, nil
	}
	entry, cur, rerr := f.read(ctx, claim.Key)
	if rerr != nil {
		return nil, errors.Join(fmt.Errorf("kv update %s: %w", claim.Key, uerr), rerr)
	}
	if cur != nil && cur.OwnerID == sealed.OwnerID && cur.Sealed {
		if cur.Deleting {
			return nil, fmt.Errorf("kv update %s: %w: %w", claim.Key, errFixtureDeleting, uerr)
		}
		return cur.Root, nil
	}
	if cur == nil || cur.OwnerID != sealed.OwnerID || definiteKVConflict(uerr) {
		return nil, errFixtureOwnerLost
	}
	if sealWriteRejected(uerr) && entry.Revision() == claim.Revision {
		return nil, fmt.Errorf("kv update %s: %w: %w", claim.Key, errFixtureSealRejected, uerr)
	}
	return nil, fmt.Errorf("kv update %s: %w", claim.Key, uerr)
}

// Invalidate deletes the caller's exact unsealed claim by revision. It never
// removes a replacement owner's claim or a sealed root, even when the caller
// supplies the sealed revision.
func (f *fixtureOwnerStore) Invalidate(ctx context.Context, claim *fixtureClaim) error {
	mine, err := claim.snapshot()
	if err != nil {
		return err
	}
	entry, cur, err := f.read(ctx, claim.Key)
	switch {
	case err != nil:
		return err
	case cur == nil:
		return nil
	case cur.OwnerID != mine.OwnerID:
		return errFixtureOwnerLost
	case cur.Sealed:
		return errFixtureSealed
	case entry.Revision() != claim.Revision:
		return errFixtureOwnerLost
	}
	derr := f.kv.Delete(ctx, claim.Key, jetstream.LastRevision(claim.Revision))
	if derr == nil {
		return nil
	}
	_, cur, rerr := f.read(ctx, claim.Key)
	if rerr != nil {
		return errors.Join(fmt.Errorf("kv delete %s: %w", claim.Key, derr), rerr)
	}
	switch {
	case cur == nil:
		return nil
	case cur.OwnerID != mine.OwnerID:
		return errFixtureOwnerLost
	case cur.Sealed:
		return errFixtureSealed
	}
	return fmt.Errorf("kv delete %s: %w", claim.Key, derr)
}

// GetSealedOwner point-reads the whole sealed owner for an account/name: root,
// listener and targets at one owner revision. A missing or pending claim reads
// as nil.
func (f *fixtureOwnerStore) GetSealedOwner(ctx context.Context, name, accountID string) (*fixtureOwner, error) {
	_, cur, err := f.read(ctx, LBNameKey(name, accountID))
	if err != nil || cur == nil || !cur.Sealed {
		return nil, err
	}
	return cur, nil
}

// GetSealed point-reads the sealed root for an account/name. A missing or
// pending claim reads as nil.
func (f *fixtureOwnerStore) GetSealed(ctx context.Context, name, accountID string) (*LoadBalancerRecord, error) {
	cur, err := f.GetSealedOwner(ctx, name, accountID)
	if err != nil || cur == nil {
		return nil, err
	}
	return cur.Root, nil
}

// sameFixtureListener compares two listeners by their persisted form.
func sameFixtureListener(a, b *fixtureListener) (bool, error) {
	ra, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("marshal listener: %w", err)
	}
	rb, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("marshal listener: %w", err)
	}
	return bytes.Equal(ra, rb), nil
}

// fixtureEdit returns the listener the owner should hold next, given its own
// copy of the sealed owner just read. It runs again on the latest owner after a
// lost race, so the caller revalidates there. An equal listener writes nothing.
type fixtureEdit func(cur fixtureOwner) (*fixtureListener, error)

// Edit replaces the listener of ownerID's sealed owner at key by one CAS of the
// read revision, at the next owner revision. A definite conflict reruns edit on
// the latest owner; an unknown outcome is adopted only if the re-read shows the
// exact intended snapshot, and is never retried against a newer revision. An
// owner marked for deletion is refused on every read, before edit runs.
func (f *fixtureOwnerStore) Edit(ctx context.Context, key, ownerID string, edit fixtureEdit) (*fixtureOwner, error) {
	for range fixtureEditAttempts {
		entry, cur, err := f.read(ctx, key)
		switch {
		case err != nil:
			return nil, err
		case cur == nil || cur.OwnerID != ownerID:
			return nil, errFixtureOwnerLost
		case !cur.Sealed:
			return nil, errFixtureNotSealed
		case cur.Deleting:
			return nil, errFixtureDeleting
		}
		view, err := decodeFixtureOwner(entry.Value())
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		next, err := edit(view)
		if err != nil {
			return nil, err
		}
		same, err := sameFixtureListener(cur.Listener, next)
		if err != nil {
			return nil, err
		}
		if same {
			return cur, nil
		}
		want := *cur
		want.Listener = next
		want.OwnerRevision = cur.OwnerRevision + 1
		value, err := json.Marshal(want)
		if err != nil {
			return nil, fmt.Errorf("marshal fixture owner %s: %w", key, err)
		}
		if want, err = decodeFixtureOwner(value); err != nil {
			return nil, fmt.Errorf("edit of %s: %w", key, err)
		}
		_, uerr := f.kv.Update(ctx, key, value, entry.Revision())
		if uerr == nil {
			return &want, nil
		}
		if definiteKVConflict(uerr) {
			continue
		}
		after, rerr := f.leaderGet(ctx, key)
		if rerr == nil && bytes.Equal(after.Value(), value) {
			return &want, nil
		}
		if rerr != nil && !errors.Is(rerr, jetstream.ErrKeyNotFound) {
			return nil, errors.Join(fmt.Errorf("kv update %s: %w: %w", key, errFixtureEditUncertain, uerr), rerr)
		}
		return nil, fmt.Errorf("kv update %s: %w: %w", key, errFixtureEditUncertain, uerr)
	}
	return nil, fmt.Errorf("elbv2: edit of %s exhausted retries", key)
}

// fixtureArnName returns the name and ID that a network load balancer ARN of
// this region and account names. ok is false for any other ARN.
func fixtureArnName(arn, region, accountID string) (name, id string, ok bool) {
	parsed, ok := resourcearn.ParseELBv2(arn)
	if !ok || parsed.Kind != resourcearn.ELBv2LoadBalancer || parsed.Region != region || parsed.AccountID != accountID {
		return "", "", false
	}
	parts := strings.Split(parsed.Resource, "/")
	if len(parts) != 3 || parts[0] != resourcearn.ELBv2LBPathSegment(LoadBalancerTypeNetwork) || parts[2] == "" ||
		lbNameProblem(parts[1]) != "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// checkFixtureIdentity requires the stored root to be the network load balancer
// that the key name, the account and the region name, with its canonical ARN.
func checkFixtureIdentity(cur *fixtureOwner, name, region, accountID string) error {
	root := cur.Root
	storedName, storedID, ok := fixtureArnName(root.LoadBalancerArn, region, accountID)
	if !ok || storedName != name || storedID != cur.OwnerID || root.Name != name || root.AccountID != accountID ||
		root.Type != LoadBalancerTypeNetwork ||
		root.LoadBalancerArn != resourcearn.FormatELBv2LoadBalancer(region, accountID, root.Name, root.LoadBalancerID, root.Type) {
		return fmt.Errorf("%w: %s holds root %s", errFixtureIdentity, LBNameKey(name, accountID), root.LoadBalancerArn)
	}
	return nil
}

// MarkDeleting adds the deletion mark to the sealed owner arn names by one CAS
// at the leader-read revision, keeping name, root and listener. nil is absent,
// pending or replaced; a marked owner returns with no write.
func (f *fixtureOwnerStore) MarkDeleting(ctx context.Context, arn, region, accountID string) (*fixtureOwner, error) {
	name, id, ok := fixtureArnName(arn, region, accountID)
	if !ok {
		return nil, nil
	}
	key := LBNameKey(name, accountID)
	// marked is the read outcome: the owner when it already holds the mark for
	// arn, done when no write may follow.
	marked := func(cur *fixtureOwner) (owner *fixtureOwner, done bool, err error) {
		if cur == nil {
			return nil, true, nil
		}
		if err := checkFixtureIdentity(cur, name, region, accountID); err != nil {
			return nil, true, err
		}
		if !cur.Sealed || cur.OwnerID != id || cur.Root.LoadBalancerArn != arn {
			return nil, true, nil
		}
		if cur.Deleting {
			return cur, true, nil
		}
		return nil, false, nil
	}
	for range fixtureEditAttempts {
		entry, cur, err := f.read(ctx, key)
		if err != nil {
			return nil, err
		}
		if owner, done, err := marked(cur); done {
			return owner, err
		}
		if deletionProtected(cur.Root) {
			return nil, errFixtureProtected
		}
		want := *cur
		want.Deleting = true
		want.OwnerRevision = cur.OwnerRevision + 1
		value, err := json.Marshal(want)
		if err != nil {
			return nil, fmt.Errorf("marshal fixture owner %s: %w", key, err)
		}
		if want, err = decodeFixtureOwner(value); err != nil {
			return nil, fmt.Errorf("deletion mark of %s: %w", key, err)
		}
		_, uerr := f.kv.Update(ctx, key, value, entry.Revision())
		if uerr == nil {
			return &want, nil
		}
		if definiteKVConflict(uerr) {
			continue
		}
		_, after, rerr := f.read(ctx, key)
		if rerr != nil {
			return nil, errors.Join(fmt.Errorf("kv update %s: %w: %w", key, errFixtureDeleteUncertain, uerr), rerr)
		}
		owner, _, err := marked(after)
		if err == nil && owner != nil {
			return owner, nil
		}
		return nil, errors.Join(fmt.Errorf("kv update %s: %w: %w", key, errFixtureDeleteUncertain, uerr), err)
	}
	return nil, fmt.Errorf("elbv2: deletion mark of %s exhausted retries", key)
}

// GetSealedByArn resolves a network load balancer ARN in the caller's region
// and account to its sealed root. The stored ARN must match exactly, and a
// name segment outside the load balancer name syntax is absent with no read.
func (f *fixtureOwnerStore) GetSealedByArn(ctx context.Context, arn, region, accountID string) (*LoadBalancerRecord, error) {
	name, id, ok := fixtureArnName(arn, region, accountID)
	if !ok {
		return nil, nil
	}
	root, err := f.GetSealed(ctx, name, accountID)
	if err != nil || root == nil {
		return nil, err
	}
	if root.LoadBalancerArn != arn || root.LoadBalancerID != id || root.AccountID != accountID {
		return nil, nil
	}
	return root, nil
}
