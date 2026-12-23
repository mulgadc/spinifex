package run

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// pluginDir is the OpenTofu plugin cache in the work directory. All
// accounts share it.
const pluginDir = "plugins"

// Reasons that hold an account retirement, in addition to the drain reasons.
const (
	RetireIncomplete   = "inventory-incomplete"
	RetireDeleteFailed = "delete-failed"
	RetireRemains      = "remains-after-delete"
)

// SealProver proves that the account's seal and IAM name the operation and fence.
type SealProver interface {
	Proven(ctx context.Context, accountID, operationID string, fence uint64) error
}

var _ SealProver = (*accounttermination.Sealer)(nil)

// WorkDirOwners are the owner nodes of the OpenTofu work directories.
type WorkDirOwners interface {
	// WorkDirPresent reads whether any owner node holds the account's work
	// directory. An owner that cannot answer is an error.
	WorkDirPresent(ctx context.Context, accountID string) (bool, error)
	// RetireWorkDir removes the directory on every owner node, each owner
	// proving the operation and fence first, and reads it back as absent.
	RetireWorkDir(ctx context.Context, accountID, operationID string, fence uint64) error
}

var _ WorkDirOwners = (*Service)(nil)

// InventoryItem is one owned thing of the account. Reason is empty for an
// item that this build wrote and can remove.
type InventoryItem struct {
	Class  string
	Key    string
	Rev    uint64
	Object bool
	Record bool
	Reason string
	// Unmarked is a valid migration record without a delete request. The
	// inventory counts it; a retirement does not remove it.
	Unmarked bool
}

// AccountInventory is a read-only, validated enumeration of the account's
// migration data, with one report for each declared class.
type AccountInventory struct {
	Items   []InventoryItem
	Classes []accountlifecyclev1.ClassReport
	// WorkDirPresent is true when an owner node holds the work directory.
	WorkDirPresent bool
	// Residue names the admissions and session holders that may still write.
	Residue []string
}

// Clean is true when every declared class is clean.
func (inv AccountInventory) Clean() bool {
	for _, c := range inv.Classes {
		if c.Status != accountlifecyclev1.StatusClean {
			return false
		}
	}
	return len(inv.Classes) > 0
}

// Held is true when an item is invalid or unmarked, a class could not be
// read whole, or a worker or session may still write.
func (inv AccountInventory) Held() bool {
	for _, c := range inv.Classes {
		if c.Status == accountlifecyclev1.StatusIncomplete {
			return true
		}
	}
	for _, it := range inv.Items {
		if it.Unmarked {
			return true
		}
	}
	return len(inv.Residue) > 0
}

// RetireReport is the result of one retirement pass. Clean is true only when
// no step of the pass failed and a fresh inventory after it is clean.
type RetireReport struct {
	Clean     bool
	Drain     DrainReport
	Inventory AccountInventory
	Blocked   []DrainBlocker
	Removed   int
}

// AccountRetire removes the migration data of a sealed account after its
// drain: the objects under its prefix in the store's own bucket, the work
// directory of each owner node, and last its keys in the migration bucket.
type AccountRetire struct {
	Drain    *AccountDrain
	WorkDirs WorkDirOwners
	// PreviewKeys bounds the key entries of one preview; zero is PreviewKeyLimit.
	PreviewKeys int
	// Page is how many items one seal proof covers; zero is RetirePage.
	Page int
}

// RetirePage is how many deletes of a retirement one seal proof covers.
const RetirePage = 100

// Inventory reads the account's data and validates each item. It writes
// nothing. A store, owner or listing that cannot be read whole leaves its
// class incomplete. Until a seal names an operation and while the cleanup
// obligation exists, every class is incomplete and nothing is listed.
func (r *AccountRetire) Inventory(ctx context.Context, accountID string) (AccountInventory, error) {
	if err := r.check(accountID); err != nil {
		return AccountInventory{}, err
	}
	if inv, ok := r.unsealed(ctx, accountID); ok {
		return inv, nil
	}
	if inv, ok := r.pending(ctx, accountID); ok {
		return inv, nil
	}
	return r.scan(ctx, accountID), nil
}

func (r *AccountRetire) check(accountID string) error {
	if r.Drain == nil || r.Drain.Store == nil || r.Drain.Store.KV == nil {
		return errors.New("account inventory is not wired")
	}
	if !validName(accountID) || accountID == pluginDir {
		return fmt.Errorf("invalid account ID %q", accountID)
	}
	return nil
}

// unsealed reports an account that no seal names, or whose seal cannot be
// read at the stream leader, with every class incomplete.
func (r *AccountRetire) unsealed(ctx context.Context, accountID string) (AccountInventory, bool) {
	reason := accountlifecyclev1.ReasonStoreError
	if r.Drain.Sealer != nil {
		sealed, err := r.Drain.Sealer.Sealed(ctx, accountID)
		if err == nil && sealed {
			return AccountInventory{}, false
		}
		if err == nil {
			reason = accountlifecyclev1.ReasonDraining
		}
	}
	return incompleteInventory(reason), true
}

func incompleteInventory(reason string) AccountInventory {
	b := newInventory()
	for _, c := range migrationv1.Declaration().Classes {
		b.fail(c, reason)
	}
	return b.done()
}

// pending reports an account whose cleanup obligation exists at the stream
// leader, or cannot be read there, with every class incomplete. ok is false
// when it has none.
func (r *AccountRetire) pending(ctx context.Context, accountID string) (AccountInventory, bool) {
	if r.Drain.Sealer == nil {
		return incompleteInventory(accountlifecyclev1.ReasonStoreError), true
	}
	found, err := r.Drain.Sealer.Pending(ctx, accountID)
	if err == nil && !found {
		return AccountInventory{}, false
	}
	reason := accountlifecyclev1.ReasonDraining
	if err != nil {
		reason = accountlifecyclev1.ReasonStoreError
	}
	return incompleteInventory(reason), true
}

// scan lists and validates every item of the account.
func (r *AccountRetire) scan(ctx context.Context, accountID string) AccountInventory {
	b := newInventory()
	r.objects(ctx, accountID, b)
	if r.WorkDirs == nil {
		b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonOwnerNotStopped)
	} else if present, err := r.WorkDirs.WorkDirPresent(ctx, accountID); err != nil {
		b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonStoreError)
	} else if present {
		b.inv.WorkDirPresent = true
		b.count(migrationv1.ClassArtifact)
	}
	r.keys(ctx, accountID, b)
	r.sessions(ctx, accountID, b)
	return b.done()
}

// sessions reads, for a sealed account, the processes that have not shown
// that they dropped its sessions at the current seal. An active account
// has no such proof to give.
func (r *AccountRetire) sessions(ctx context.Context, accountID string, b *inventory) {
	m := migrationv1.ClassMigration
	census := r.Drain.Census
	if census == nil {
		b.fail(m, accountlifecyclev1.ReasonStoreError)
		return
	}
	sealed, err := census.Sealed(ctx, accountID)
	if err != nil {
		b.fail(m, accountlifecyclev1.ReasonStoreError)
		return
	}
	if !sealed {
		return
	}
	snap, err := census.Take(ctx, accountID)
	if err != nil {
		b.fail(m, accountlifecyclev1.ReasonStoreError)
		return
	}
	for _, h := range snap.SessionHolders {
		b.inv.Residue = append(b.inv.Residue, h.Process)
		b.count(m)
		b.reason(m, accountlifecyclev1.ReasonDraining)
		if h.State != accounttermination.AdmissionLive {
			b.fail(m, accountlifecyclev1.ReasonOwnerNotStopped)
		}
	}
}

// Retire runs one pass. It deletes nothing unless the seal and IAM name the
// caller's operation and fence, the drain is done and the inventory holds no
// invalid or unread item. It proves the seal again before each page of
// deletes. Run it again until Clean.
func (r *AccountRetire) Retire(ctx context.Context, accountID, operationID string, fence uint64) (RetireReport, error) {
	if err := r.check(accountID); err != nil {
		return RetireReport{}, err
	}
	if r.Drain.Sealer == nil {
		return RetireReport{}, errors.New("account retirement is not wired")
	}
	dr, err := r.Drain.Drain(ctx, accountID, operationID, fence)
	if err != nil {
		return RetireReport{}, err
	}
	rep := RetireReport{Drain: dr}
	if !dr.Done {
		rep.Blocked = dr.Blocked
		return rep, nil
	}
	drainDone()
	inv := r.scan(ctx, accountID)
	rep.Inventory = inv
	if inv.Held() {
		for _, it := range inv.Items {
			switch {
			case it.Reason != "":
				rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: it.Reason, Key: it.Key})
			case it.Unmarked:
				rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: BlockNotMarked, Key: it.Key})
			}
		}
		for _, k := range inv.Residue {
			rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: BlockDraining, Key: k})
		}
		rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: RetireIncomplete, Key: accountID})
		return rep, nil
	}
	proven := func(before string) error {
		if err := r.Drain.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
			return fmt.Errorf("authority lost before %s: %w", before, err)
		}
		return nil
	}
	failed := false
	remove := func(it InventoryItem) {
		err := r.deleteItem(ctx, it)
		if err == nil {
			rep.Removed++
			return
		}
		slog.WarnContext(ctx, "migration retire: delete failed; the pass is blocked", "key", it.Key, "object", it.Object, "err", err)
		rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: RetireDeleteFailed, Key: it.Key})
		failed = true
	}
	page := cmp.Or(max(r.Page, 0), RetirePage)
	// Objects, then the work directories, then the keys, with the records
	// last. A failed step ends the pass, so a later step never runs past it.
	stages := []func(InventoryItem) bool{
		func(it InventoryItem) bool { return it.Object },
		nil,
		func(it InventoryItem) bool { return !it.Object && !it.Record },
		func(it InventoryItem) bool { return it.Record },
	}
	for _, in := range stages {
		if in == nil {
			if inv.WorkDirPresent {
				if err := r.WorkDirs.RetireWorkDir(ctx, accountID, operationID, fence); err != nil {
					if errors.Is(err, accounttermination.ErrOperationMismatch) || errors.Is(err, accounttermination.ErrUnknown) {
						return RetireReport{}, err
					}
					rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: RetireDeleteFailed, Key: err.Error()})
					failed = true
				}
			}
		} else {
			var items []InventoryItem
			for _, it := range inv.Items {
				if in(it) {
					items = append(items, it)
				}
			}
			for batch := range slices.Chunk(items, page) {
				if err := proven("the delete of " + batch[0].Key); err != nil {
					return RetireReport{}, err
				}
				for _, it := range batch {
					remove(it)
				}
			}
		}
		if failed {
			return rep, nil
		}
	}
	after := r.scan(ctx, accountID)
	rep.Inventory = after
	if !after.Clean() {
		for _, it := range after.Items {
			rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: RetireRemains, Key: it.Key})
		}
		if len(after.Items) == 0 {
			rep.Blocked = append(rep.Blocked, DrainBlocker{Reason: RetireRemains, Key: accountID})
		}
		return rep, nil
	}
	if err := proven("the retirement result"); err != nil {
		return RetireReport{}, err
	}
	rep.Clean = true
	return rep, nil
}

// deleteItem removes one item at its listed revision.
func (r *AccountRetire) deleteItem(ctx context.Context, it InventoryItem) error {
	st := r.Drain.Store
	if it.Object {
		_, err := st.Objects.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(it.Key)})
		return err
	}
	return st.KV.Purge(ctx, it.Key, jetstream.LastRevision(it.Rev))
}

// inventory builds the class reports while the items are read.
type inventory struct {
	inv     AccountInventory
	classes map[string]*accountlifecyclev1.ClassReport
}

func newInventory() *inventory {
	b := &inventory{classes: map[string]*accountlifecyclev1.ClassReport{}}
	for _, c := range migrationv1.Declaration().Classes {
		b.classes[c] = &accountlifecyclev1.ClassReport{Class: c, Status: accountlifecyclev1.StatusClean}
	}
	return b
}

func (b *inventory) reason(class, reason string) {
	c := b.classes[class]
	if !slices.Contains(c.Reasons, reason) {
		c.Reasons = append(c.Reasons, reason)
	}
}

func (b *inventory) fail(class, reason string) {
	b.reason(class, reason)
	b.classes[class].Status = accountlifecyclev1.StatusIncomplete
}

func (b *inventory) count(class string) {
	c := b.classes[class]
	c.Remaining++
	if c.Status == accountlifecyclev1.StatusClean {
		c.Status = accountlifecyclev1.StatusPresent
	}
}

func (b *inventory) add(it InventoryItem) {
	b.inv.Items = append(b.inv.Items, it)
	b.count(it.Class)
	if it.Reason != "" {
		b.fail(it.Class, accountlifecyclev1.ReasonUnreadableRecord)
	}
}

func (b *inventory) done() AccountInventory {
	for _, c := range migrationv1.Declaration().Classes {
		b.inv.Classes = append(b.inv.Classes, *b.classes[c])
	}
	return b.inv
}

// PreviewKeyLimit is how many key entries one preview reads over all the
// account's key families before it reports their classes incomplete.
const PreviewKeyLimit = 1000

// Preview counts the account's data within a fixed bound and writes nothing.
// A class it cannot count whole in the bound is incomplete. It never lists
// objects, asks the gateways or takes the session census, so the artifact
// class is always incomplete, and so is the migration class of a sealed account.
func (r *AccountRetire) Preview(ctx context.Context, accountID string) (AccountInventory, error) {
	if err := r.check(accountID); err != nil {
		return AccountInventory{}, err
	}
	if inv, ok := r.pending(ctx, accountID); ok {
		return inv, nil
	}
	a, m := migrationv1.ClassAssessment, migrationv1.ClassMigration
	b := newInventory()
	b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonScanRequired)
	left := cmp.Or(max(r.PreviewKeys, 0), PreviewKeyLimit)
	for _, f := range previewFilters(accountID) {
		n, read, complete, err := accounttermination.CountKeys(ctx, r.Drain.Store.KV, f.filter, left)
		left -= read
		classes := []string{f.class}
		if f.class == "" {
			// A job token's value, not its key, names its job, so either class may hold it.
			classes = []string{a, m}
		}
		for _, class := range classes {
			switch {
			case err != nil && ctx.Err() == nil:
				b.fail(class, accountlifecyclev1.ReasonStoreError)
			case err != nil || !complete || (f.class == "" && n > 0):
				b.fail(class, accountlifecyclev1.ReasonScanRequired)
			}
		}
		if f.class == "" {
			continue
		}
		for range n {
			b.count(f.class)
		}
		if n > 0 && f.residue {
			b.reason(f.class, accountlifecyclev1.ReasonDraining)
		}
	}
	if r.Drain.Census == nil {
		b.fail(m, accountlifecyclev1.ReasonStoreError)
	} else if sealed, err := r.Drain.Census.Sealed(ctx, accountID); err != nil {
		b.fail(m, accountlifecyclev1.ReasonStoreError)
	} else if sealed {
		b.fail(m, accountlifecyclev1.ReasonScanRequired)
	}
	return b.done(), nil
}

// previewFilters are accountFilters with each class read from the key
// alone. A job token's class is empty: only its value names its job.
func previewFilters(accountID string) []keyFamily {
	a, m := migrationv1.ClassAssessment, migrationv1.ClassMigration
	f := []keyFamily{
		{filter: "asum." + accountID + ".>", class: a}, {filter: "admit." + accountID + ".>", class: a},
		{filter: "assess." + accountID + ".>", class: a}, {filter: "msum." + accountID + ".>", class: m},
		{filter: "mig." + accountID + ".>", class: m}, {filter: "jobtoken." + accountID + ".>"},
		{filter: "mretry." + accountID + ".>", class: m},
		{filter: indexHeadKey("assess", accountID), class: a}, {filter: indexHeadKey("assess", accountID) + ".>", class: a},
		{filter: indexHeadKey("mig", accountID), class: m}, {filter: indexHeadKey("mig", accountID) + ".>", class: m},
		{filter: accounttermination.AdmissionFilter(accountID), class: m, residue: true},
	}
	for _, c := range connect.AccountFilters(accountID) {
		f = append(f, keyFamily{filter: c, class: migrationv1.ClassConnection})
	}
	return f
}

// objects lists the account prefix of the store's own bucket to exhaustion.
func (r *AccountRetire) objects(ctx context.Context, accountID string, b *inventory) {
	st := r.Drain.Store
	lister, ok := st.Objects.(objectstore.ObjectStore)
	if !ok || st.Bucket == "" {
		b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonStoreError)
		return
	}
	prefix := "migration/" + accountID + "/"
	objs, prefixes, err := objectstore.ListAll(ctx, lister, &s3.ListObjectsV2Input{Bucket: aws.String(st.Bucket), Prefix: aws.String(prefix)})
	if err != nil || len(prefixes) > 0 {
		b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonStoreError)
		return
	}
	for _, o := range objs {
		if o == nil || o.Key == nil {
			b.fail(migrationv1.ClassArtifact, accountlifecyclev1.ReasonStoreError)
			continue
		}
		it := InventoryItem{Class: migrationv1.ClassArtifact, Key: *o.Key, Object: true}
		if !ownedObject(accountID, it.Key) {
			it.Reason = BlockRecordShape
		}
		b.add(it)
	}
}

// keys lists every key family of the account completely and validates each
// key and value. Admissions are worker residue: they count, and the drain
// alone clears them.
func (r *AccountRetire) keys(ctx context.Context, accountID string, b *inventory) {
	kv := r.Drain.Store.KV
	for _, f := range accountFilters(accountID) {
		keys, err := accounttermination.ListKeys(ctx, kv, f.filter)
		if err != nil {
			b.fail(f.class, accountlifecyclev1.ReasonStoreError)
			continue
		}
		for _, key := range keys {
			if f.residue {
				b.inv.Residue = append(b.inv.Residue, key)
				b.count(f.class)
				b.reason(f.class, accountlifecyclev1.ReasonDraining)
				continue
			}
			e, err := kv.Get(ctx, key)
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				b.fail(f.class, accountlifecyclev1.ReasonStoreError)
				continue
			}
			it := InventoryItem{Class: f.class, Key: key, Rev: e.Revision()}
			class, record, err := checkAccountKey(accountID, key, e.Value())
			switch {
			case errors.Is(err, errUnmarked):
				it.Class, it.Record, it.Unmarked = migrationv1.ClassMigration, true, true
			case err != nil:
				it.Reason = BlockRecordShape
			default:
				it.Class, it.Record = class, record
			}
			b.add(it)
		}
	}
}

// BlockNotMarked is a migration record that carries no delete request.
const BlockNotMarked = "record-unmarked"

type keyFamily struct {
	filter  string
	class   string
	residue bool
}

// accountFilters match every migration key of the account in the shared
// bucket except its seal and its cleanup obligation.
func accountFilters(accountID string) []keyFamily {
	a := migrationv1.ClassAssessment
	m := migrationv1.ClassMigration
	f := []keyFamily{
		{filter: "asum." + accountID + ".>", class: a}, {filter: "admit." + accountID + ".>", class: a},
		{filter: "assess." + accountID + ".>", class: a}, {filter: "msum." + accountID + ".>", class: m},
		{filter: "mig." + accountID + ".>", class: m}, {filter: "jobtoken." + accountID + ".>", class: m},
		{filter: "mretry." + accountID + ".>", class: m},
		{filter: "jobidx.*." + accountID, class: m}, {filter: "jobidx.*." + accountID + ".>", class: m},
		{filter: accounttermination.AdmissionFilter(accountID), class: m, residue: true},
	}
	for _, c := range connect.AccountFilters(accountID) {
		f = append(f, keyFamily{filter: c, class: migrationv1.ClassConnection})
	}
	return f
}

var errUnmarked = errors.New("the record is not marked for deletion")

// checkAccountKey validates one key of the account and its value: the
// account, the kind, the record identity and the schema. It returns the
// declared class and whether the key is a record.
func checkAccountKey(accountID, key string, raw []byte) (class string, record bool, err error) {
	bad := fmt.Errorf("%w: %s", ErrRecordShape, key)
	kind, rest, _ := strings.Cut(key, ".")
	switch kind {
	case "jobidx":
		return checkIndexKey(accountID, key, raw)
	case "token", "connidx", "conn":
		record, err := connect.CheckAccountKey(accountID, key, raw)
		return migrationv1.ClassConnection, record, err
	}
	id, ok := strings.CutPrefix(rest, accountID+".")
	if !ok {
		return "", false, bad
	}
	a, m := migrationv1.ClassAssessment, migrationv1.ClassMigration
	switch kind {
	case "asum":
		var st AssessmentStatus
		if !validJobID("asmt", id) || strict(raw, &st) != nil || st.AccountID != accountID || st.AssessmentID != id {
			return "", false, bad
		}
		return a, false, nil
	case "msum":
		var st MigrationStatus
		if !validJobID("mig", id) || strict(raw, &st) != nil || st.AccountID != accountID || st.MigrationID != id {
			return "", false, bad
		}
		return m, false, nil
	case "mretry":
		if _, err := decodePermit(accountID, id, raw); err != nil {
			return "", false, bad
		}
		return m, false, nil
	case "admit":
		var adm Admission
		if !validJobID("asmt", id) || strict(raw, &adm) != nil || adm.AssessmentID != id {
			return "", false, bad
		}
		return a, false, nil
	case "jobtoken":
		h, err := hex.DecodeString(id)
		if err != nil || len(h) != 16 || hex.EncodeToString(h) != id {
			return "", false, bad
		}
		t, err := decodeToken(accountID, raw)
		switch {
		case err != nil:
			return "", false, bad
		case validJobID("asmt", t.ID):
			return a, false, nil
		case validJobID("mig", t.ID):
			return m, false, nil
		}
		return "", false, bad
	case "assess":
		var as Assessment
		if !validJobID("asmt", id) || strict(raw, &as) != nil || as.AccountID != accountID || as.AssessmentID != id ||
			!slices.Contains([]string{StatusRunning, StatusSucceeded, StatusFailed}, as.Status) {
			return "", false, bad
		}
		return a, true, nil
	case "mig":
		var mg Migration
		if !validJobID("mig", id) || strict(raw, &mg) != nil || mg.checkShape(accountID, id) != nil {
			return "", false, bad
		}
		if !mg.DeleteRequested {
			return "", false, fmt.Errorf("%w: %s", errUnmarked, key)
		}
		return m, true, nil
	}
	return "", false, bad
}

func checkIndexKey(accountID, key string, raw []byte) (string, bool, error) {
	bad := fmt.Errorf("%w: %s", ErrRecordShape, key)
	for kind, class := range map[string]string{"assess": migrationv1.ClassAssessment, "mig": migrationv1.ClassMigration} {
		head := indexHeadKey(kind, accountID)
		if key == head {
			var h indexHead
			if strict(raw, &h) != nil || h.Last < 0 {
				return "", false, bad
			}
			return class, false, nil
		}
		if n, ok := strings.CutPrefix(key, head+"."); ok {
			i, err := strconv.Atoi(n)
			var ids indexIDs
			if err != nil || i < 0 || indexChunkKey(kind, accountID, i) != key || strict(raw, &ids) != nil {
				return "", false, bad
			}
			return class, false, nil
		}
	}
	return "", false, bad
}

// ownedObject is true only for a key that a key builder makes for the
// account: a map page, a project file or archive, a results page, or a
// private checkpoint or intent.
func ownedObject(accountID, key string) bool {
	rest, ok := strings.CutPrefix(key, "migration/"+accountID+"/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return false
	}
	id := parts[1]
	page := func(s string) (int, bool) {
		n, err := strconv.Atoi(strings.TrimSuffix(s, ".json"))
		return n, err == nil && n >= 0
	}
	switch {
	case parts[0] == "assessments" && len(parts) == 4 && parts[2] == "map" && validJobID("asmt", id):
		n, ok := page(parts[3])
		return ok && mapPageKey(accountID, id, n) == key
	case parts[0] != "migrations" || !validJobID("mig", id):
		return false
	case len(parts) == 3:
		return projectFileKey(accountID, id, archiveName) == key
	case parts[2] == "results" && len(parts) == 5:
		rev, err := strconv.ParseUint(parts[3], 10, 64)
		n, ok := page(parts[4])
		return err == nil && ok && resultsPageKey(accountID, id, rev, n) == key
	case parts[2] == "private":
		return privateKey(accountID, id, key, parts)
	case parts[2] == "files":
		name := strings.Join(parts[3:], "/")
		return validFileName(name) == nil && projectFileKey(accountID, id, name) == key
	}
	return false
}

// drainDone runs between a done drain and the inventory. Tests add work there.
var drainDone = func() {}

// workDirOpened runs between the read of the account directory and its
// open. Tests replace the directory there.
var workDirOpened = func() {}

// WorkDirPresent reads whether this node holds the account's work directory.
// A directory that the retirement would refuse is an error, so the account's
// other data is not deleted before it.
func (s *Service) WorkDirPresent(ctx context.Context, accountID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.Config.WorkDir == "" || !validName(accountID) || accountID == pluginDir {
		return false, fmt.Errorf("no work directory of account %q", accountID)
	}
	path := filepath.Join(s.Config.WorkDir, accountID)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("the work directory of %s is not a directory", accountID)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !e.IsDir() || !validJobID("mig", e.Name()) {
			return false, fmt.Errorf("the work directory of %s holds %s, which is not a migration directory", accountID, e.Name())
		}
	}
	return true, nil
}

// RetireWorkDir removes the account's OpenTofu work directory on this node
// and reads it back as absent. It proves the operation and fence first, and
// removes nothing beside an entry that is not a migration directory.
func (s *Service) RetireWorkDir(ctx context.Context, accountID, operationID string, fence uint64) error {
	return s.retireWorkDir(ctx, accountID, operationID, fence, nil)
}

// retireWorkDir is RetireWorkDir with a step that runs on each migration
// directory after the proof and before its removal. A failed step stops the
// retirement.
func (s *Service) retireWorkDir(ctx context.Context, accountID, operationID string, fence uint64,
	each func(ctx context.Context, mig *os.Root, prove func() error) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Config.WorkDir == "" || !validName(accountID) || accountID == pluginDir || s.Seals == nil {
		return fmt.Errorf("no work directory of account %q to retire", accountID)
	}
	base, err := os.OpenRoot(s.Config.WorkDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the work directory: %w", err)
	}
	defer func() { _ = base.Close() }()
	fi, err := base.Lstat(accountID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", accountID, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("the work directory of %s is not a directory; nothing is removed", accountID)
	}
	workDirOpened()
	dir, err := base.OpenRoot(accountID)
	if err != nil {
		return fmt.Errorf("open %s: %w", accountID, err)
	}
	defer func() { _ = dir.Close() }()
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(fi, opened) {
		return fmt.Errorf("the work directory of %s changed while it was opened; nothing is removed", accountID)
	}
	names, err := readNames(dir)
	if err != nil {
		return err
	}
	var held []string
	defer func() {
		for _, d := range held {
			s.leaveDir(d)
		}
	}()
	for _, n := range names {
		e, err := dir.Lstat(n)
		if err != nil || !e.IsDir() || !validJobID("mig", n) {
			return fmt.Errorf("the work directory of %s holds %s, which is not a migration directory; nothing is removed", accountID, n)
		}
		path := filepath.Join(s.Config.WorkDir, accountID, n)
		if !s.enterDir(path) {
			return fmt.Errorf("a run of this process uses %s; nothing is removed", path)
		}
		held = append(held, path)
	}
	prove := func() error { return s.Seals.Proven(ctx, accountID, operationID, fence) }
	for _, n := range names {
		if err := prove(); err != nil {
			return fmt.Errorf("authority lost before the removal of %s: %w", n, err)
		}
		if each != nil {
			if err := eachMig(ctx, dir, n, prove, each); err != nil {
				return fmt.Errorf("retire %s: %w", n, err)
			}
		}
		if err := dir.RemoveAll(n); err != nil {
			return fmt.Errorf("remove %s: %w", n, err)
		}
	}
	if err := s.Seals.Proven(ctx, accountID, operationID, fence); err != nil {
		return fmt.Errorf("authority lost before the removal of %s: %w", accountID, err)
	}
	if now, err := base.Lstat(accountID); err != nil || !os.SameFile(fi, now) {
		return fmt.Errorf("the work directory of %s changed during the removal", accountID)
	}
	if err := base.Remove(accountID); err != nil {
		return fmt.Errorf("remove %s: %w", accountID, err)
	}
	if _, err := base.Lstat(accountID); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the work directory of %s is still present after the removal", accountID)
	}
	return nil
}

func eachMig(ctx context.Context, dir *os.Root, name string, prove func() error,
	each func(ctx context.Context, mig *os.Root, prove func() error) error) error {
	mig, err := dir.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { _ = mig.Close() }()
	return each(ctx, mig, prove)
}

func readNames(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

// strict decodes exactly one JSON value and refuses fields this build does
// not know and anything after the value.
func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the value")
	}
	return nil
}

func validName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, ".*>/\\ \t\r\n")
}

func validJobID(prefix, id string) bool {
	return strings.HasPrefix(id, prefix+"-") && len(id) > len(prefix)+1 && validName(id)
}
