package run

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// pluginDir is the OpenTofu plugin cache in the work directory. All
// accounts share it.
const pluginDir = "plugins"

// Reasons that hold an account retirement, in addition to the drain reasons.
const (
	RetireListIncomplete  = "listing-incomplete"
	RetireUnsupported     = "key-unsupported"
	RetireUnmarked        = "record-unmarked"
	RetireDeleteFailed    = "delete-failed"
	RetireRemains         = "remains-after-delete"
	RetireWorkDirUnproven = "work-directory-unproven"
)

// RetireReport is the result of one retirement pass. Clean is true only when
// fresh, complete reads after the deletes found nothing of the account.
type RetireReport struct {
	Clean         bool
	Drain         DrainReport
	ObjectsClean  bool
	WorkDirsClean bool
	RecordsClean  bool
	Blocked       []DrainBlocker
	Removed       int
}

// AccountRetire removes the migration data of a sealed account after its
// drain: the objects under its prefix, the OpenTofu work directory of each
// owner node, and last its keys in the migration bucket. It keeps the seal,
// the cleanup obligation, the CA, the plugin cache and other accounts.
type AccountRetire struct {
	Drain *AccountDrain
	// Objects is the platform object store that holds Drain.Store.Bucket.
	Objects objectstore.ObjectStore
	// WorkDirs returns nil only when every owner node has removed the
	// account's work directory and read it back as absent.
	WorkDirs func(ctx context.Context, accountID string) error
}

// Retire runs one pass. It deletes nothing unless the seal and IAM name the
// caller's operation and fence and the drain is done, and it proves that
// authority again before each delete. Run it again until Clean.
func (r *AccountRetire) Retire(ctx context.Context, accountID, operationID string, fence uint64) (RetireReport, error) {
	if r.Drain == nil || r.Drain.Store == nil || r.Drain.Sealer == nil || r.Objects == nil {
		return RetireReport{}, errors.New("account retirement is not wired")
	}
	if !validName(accountID) || accountID == pluginDir {
		return RetireReport{}, fmt.Errorf("invalid account ID %q", accountID)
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
	p := retirePass{r: r, ctx: ctx, account: accountID, rep: &rep, proven: func(before string) error {
		if err := r.Drain.Sealer.Proven(ctx, accountID, operationID, fence); err != nil {
			return fmt.Errorf("authority lost before %s: %w", before, err)
		}
		return nil
	}}
	if rep.ObjectsClean, err = p.objects(); err != nil || !rep.ObjectsClean {
		return rep, err
	}
	if rep.WorkDirsClean, err = p.workDirs(); err != nil || !rep.WorkDirsClean {
		return rep, err
	}
	if rep.RecordsClean, err = p.records(); err != nil || !rep.RecordsClean {
		return rep, err
	}
	if err := p.proven("the retirement result"); err != nil {
		return RetireReport{}, err
	}
	rep.Clean = true
	return rep, nil
}

type retirePass struct {
	r       *AccountRetire
	ctx     context.Context
	account string
	rep     *RetireReport
	proven  func(before string) error
}

func (p *retirePass) block(reason, key string) {
	p.rep.Blocked = append(p.rep.Blocked, DrainBlocker{Reason: reason, Key: key})
}

// objects deletes each owned object under the account prefix, then lists the
// prefix again. A key that no builder makes is kept and holds the class.
func (p *retirePass) objects() (bool, error) {
	prefix := "migration/" + p.account + "/"
	keys, err := p.listObjects(prefix)
	if err != nil {
		p.block(RetireListIncomplete, prefix)
		return false, nil
	}
	held := map[string]bool{}
	for _, key := range keys {
		if !ownedObject(p.account, key) {
			p.block(RetireUnsupported, key)
			held[key] = true
			continue
		}
		if err := p.proven("the delete of " + key); err != nil {
			return false, err
		}
		if _, err := p.r.Objects.DeleteObject(p.ctx, &s3.DeleteObjectInput{Bucket: aws.String(p.r.Drain.Store.Bucket), Key: aws.String(key)}); err != nil {
			p.block(RetireDeleteFailed, key)
			held[key] = true
			continue
		}
		p.rep.Removed++
	}
	left, err := p.listObjects(prefix)
	if err != nil {
		p.block(RetireListIncomplete, prefix)
		return false, nil
	}
	for _, key := range left {
		if !held[key] {
			p.block(RetireRemains, key)
		}
	}
	return len(left) == 0, nil
}

func (p *retirePass) listObjects(prefix string) ([]string, error) {
	objs, _, err := objectstore.ListAll(p.ctx, p.r.Objects, &s3.ListObjectsV2Input{Bucket: aws.String(p.r.Drain.Store.Bucket), Prefix: aws.String(prefix)})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(objs))
	for _, o := range objs {
		if o == nil || o.Key == nil {
			return nil, errors.New("the listing holds an object with no key")
		}
		keys = append(keys, *o.Key)
	}
	return keys, nil
}

func (p *retirePass) workDirs() (bool, error) {
	if p.r.WorkDirs == nil {
		p.block(RetireWorkDirUnproven, p.account)
		return false, nil
	}
	if err := p.proven("the work directory removal"); err != nil {
		return false, err
	}
	if err := p.r.WorkDirs(p.ctx, p.account); err != nil {
		p.block(RetireWorkDirUnproven, err.Error())
		return false, nil
	}
	return true, nil
}

// retireKey is one validated key and the revision that was read.
type retireKey struct {
	key    string
	rev    uint64
	record bool
}

// records purges the account's validated keys: summaries, admissions, client
// tokens and index entries first, then the records, but only when nothing
// else of the account is held. It lists every family again at the end.
func (p *retirePass) records() (bool, error) {
	kv := p.r.Drain.Store.KV
	keys, complete := p.listRecords(kv)
	if !complete {
		return false, nil
	}
	var valid []retireKey
	for _, key := range keys {
		e, err := kv.Get(p.ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			p.block(BlockUnreadable, key)
			continue
		}
		record, err := checkAccountKey(p.account, key, e.Value())
		switch {
		case errors.Is(err, errUnmarked):
			p.block(RetireUnmarked, key)
		case err != nil:
			p.block(RetireUnsupported, key)
		default:
			valid = append(valid, retireKey{key: key, rev: e.Revision(), record: record})
		}
	}
	slices.SortStableFunc(valid, func(a, b retireKey) int {
		switch {
		case a.record == b.record:
			return 0
		case a.record:
			return 1
		}
		return -1
	})
	for _, k := range valid {
		if k.record && len(p.rep.Blocked) > 0 {
			break
		}
		if err := p.proven("the purge of " + k.key); err != nil {
			return false, err
		}
		if err := kv.Purge(p.ctx, k.key, jetstream.LastRevision(k.rev)); err != nil {
			p.block(RetireDeleteFailed, k.key)
			continue
		}
		p.rep.Removed++
	}
	held := len(p.rep.Blocked)
	left, complete := p.listRecords(kv)
	if !complete {
		return false, nil
	}
	if held == 0 {
		for _, key := range left {
			p.block(RetireRemains, key)
		}
	}
	return len(left) == 0, nil
}

// listRecords lists every key family of the account completely. A family
// that ends early holds the class.
func (p *retirePass) listRecords(kv jetstream.KeyValue) ([]string, bool) {
	var keys []string
	complete := true
	for _, f := range accountFilters(p.account) {
		got, err := accounttermination.ListKeys(p.ctx, kv, f)
		if err != nil {
			p.block(RetireListIncomplete, f)
			complete = false
			continue
		}
		keys = append(keys, got...)
	}
	return keys, complete
}

// accountFilters match every migration key of the account in the shared
// bucket except its seal, its cleanup obligation and its admissions.
func accountFilters(accountID string) []string {
	f := []string{}
	for _, prefix := range []string{"asum", "msum", "admit", "jobtoken", "assess", "mig"} {
		f = append(f, prefix+"."+accountID+".>")
	}
	for _, kind := range []string{"assess", "mig"} {
		f = append(f, indexHeadKey(kind, accountID), indexHeadKey(kind, accountID)+".>")
	}
	return append(f, connect.AccountFilters(accountID)...)
}

var errUnmarked = errors.New("the record is not marked for deletion")

// checkAccountKey validates one key of the account and its value: the
// account, the kind, the record identity and the schema. record is true for
// an assessment, migration or connection record.
func checkAccountKey(accountID, key string, raw []byte) (record bool, err error) {
	bad := fmt.Errorf("%w: %s", ErrRecordShape, key)
	kind, rest, _ := strings.Cut(key, ".")
	switch kind {
	case "jobidx":
		return false, checkIndexKey(accountID, key, raw)
	case "token", "connidx", "conn":
		return connect.CheckAccountKey(accountID, key, raw)
	}
	id, ok := strings.CutPrefix(rest, accountID+".")
	if !ok {
		return false, bad
	}
	switch kind {
	case "asum":
		var st AssessmentStatus
		if !validJobID("asmt", id) || strict(raw, &st) != nil || st.AccountID != accountID || st.AssessmentID != id {
			return false, bad
		}
	case "msum":
		var st MigrationStatus
		if !validJobID("mig", id) || strict(raw, &st) != nil || st.AccountID != accountID || st.MigrationID != id {
			return false, bad
		}
	case "admit":
		var adm Admission
		if !validJobID("asmt", id) || strict(raw, &adm) != nil || adm.AssessmentID != id {
			return false, bad
		}
	case "jobtoken":
		if h, err := hex.DecodeString(id); err != nil || len(h) != 16 || hex.EncodeToString(h) != id ||
			!(validJobID("asmt", string(raw)) || validJobID("mig", string(raw))) {
			return false, bad
		}
	case "assess":
		var a Assessment
		if !validJobID("asmt", id) || strict(raw, &a) != nil || a.AccountID != accountID || a.AssessmentID != id ||
			!slices.Contains([]string{StatusRunning, StatusSucceeded, StatusFailed}, a.Status) {
			return false, bad
		}
		return true, nil
	case "mig":
		var m Migration
		if !validJobID("mig", id) || strict(raw, &m) != nil || m.checkShape(accountID, id) != nil {
			return false, bad
		}
		if !m.DeleteRequested {
			return false, fmt.Errorf("%w: %s", errUnmarked, key)
		}
		return true, nil
	default:
		return false, bad
	}
	return false, nil
}

func checkIndexKey(accountID, key string, raw []byte) error {
	bad := fmt.Errorf("%w: %s", ErrRecordShape, key)
	for _, kind := range []string{"assess", "mig"} {
		head := indexHeadKey(kind, accountID)
		if key == head {
			var h indexHead
			if strict(raw, &h) != nil || h.Last < 0 {
				return bad
			}
			return nil
		}
		if n, ok := strings.CutPrefix(key, head+"."); ok {
			i, err := strconv.Atoi(n)
			var ids indexIDs
			if err != nil || indexChunkKey(kind, accountID, i) != key || strict(raw, &ids) != nil {
				return bad
			}
			return nil
		}
	}
	return bad
}

// ownedObject is true only for a key that a key builder makes for the
// account: a map page, a project file or archive, or a results page.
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
	switch {
	case parts[0] == "assessments" && len(parts) == 4 && parts[2] == "map" && validJobID("asmt", id):
		n, err := strconv.Atoi(strings.TrimSuffix(parts[3], ".json"))
		return err == nil && mapPageKey(accountID, id, n) == key
	case parts[0] != "migrations" || !validJobID("mig", id):
		return false
	case len(parts) == 3:
		return projectFileKey(accountID, id, archiveName) == key
	case parts[2] == "results" && len(parts) == 5:
		rev, err1 := strconv.ParseUint(parts[3], 10, 64)
		n, err2 := strconv.Atoi(strings.TrimSuffix(parts[4], ".json"))
		return err1 == nil && err2 == nil && resultsPageKey(accountID, id, rev, n) == key
	case parts[2] == "files":
		name := strings.Join(parts[3:], "/")
		return validFileName(name) == nil && projectFileKey(accountID, id, name) == key
	}
	return false
}

// RetireWorkDir removes the account's OpenTofu work directory on this node
// and reads it back as absent. It removes nothing if an entry is not a
// migration directory or a run of this process still uses one.
func (s *Service) RetireWorkDir(ctx context.Context, accountID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Config.WorkDir == "" || !validName(accountID) || accountID == pluginDir {
		return fmt.Errorf("no work directory of account %q to retire", accountID)
	}
	root := filepath.Join(s.Config.WorkDir, accountID)
	fi, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", root, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory; nothing is removed", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read %s: %w", root, err)
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() || !validJobID("mig", e.Name()) {
			return fmt.Errorf("%s holds %s, which is not a migration directory; nothing is removed", root, e.Name())
		}
		dirs = append(dirs, filepath.Join(root, e.Name()))
	}
	for i, dir := range dirs {
		if !s.enterDir(dir) {
			for _, d := range dirs[:i] {
				s.leaveDir(d)
			}
			return fmt.Errorf("a run of this process uses %s; nothing is removed", dir)
		}
	}
	defer func() {
		for _, d := range dirs {
			s.leaveDir(d)
		}
	}()
	for _, dir := range dirs {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}
	if err := os.Remove(root); err != nil {
		return fmt.Errorf("remove %s: %w", root, err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s is still present after the removal", root)
	}
	return nil
}

// strict decodes one JSON value and refuses fields this build does not know.
func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

func validName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, ".*>/\\ \t\r\n")
}

func validJobID(prefix, id string) bool {
	return strings.HasPrefix(id, prefix+"-") && len(id) > len(prefix)+1 && validName(id)
}
