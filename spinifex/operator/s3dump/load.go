package s3dump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// MaxSinglePut is the largest object that one PutObject writes on S3 and on
// Predastore. Load writes a larger object with a multipart upload.
const MaxSinglePut int64 = 5 << 30

// Multipart limits of S3, and the part size that load starts from.
const (
	maxPartSize  int64 = 5 << 30
	maxParts           = 10_000
	minPartSize  int64 = 64 << 20
	abortTimeout       = 2 * time.Minute
)

// ErrConflict is returned when a target key exists and SkipExisting is off.
var ErrConflict = errors.New("target objects exist")

// ErrTrailingSlash is returned when the load selects a key that ends in "/"
// and the store can write it under another key.
var ErrTrailingSlash = errors.New("the store can drop the final / of a key")

// LoadOptions selects what a load writes and where.
type LoadOptions struct {
	Filters []FilterRule
	// Renames maps a dumped bucket name to the bucket to write it to.
	Renames      map[string]string
	SkipExisting bool
	// SpoolDir holds each body while it is checked. Empty uses os.TempDir.
	SpoolDir string
	// ReportDir receives the JSON report of a failed load. Empty writes none.
	ReportDir string
	// Now gives the report time. Nil uses time.Now.
	Now func() time.Time
	// DropsTrailingSlash is set for a store that can write the key "dir/" as
	// "dir". Load then refuses a selected key that ends in "/".
	DropsTrailingSlash bool

	// Tests set these to small values, so that no test writes 5 GiB. Zero
	// uses MaxSinglePut, minPartSize and completeDeadline.
	multipartAbove int64
	minPart        int64
	deadline       func(size int64) time.Duration
}

func (o LoadOptions) multipartLimit() int64 {
	if o.multipartAbove > 0 {
		return o.multipartAbove
	}
	return MaxSinglePut
}

func (o LoadOptions) minPartSize() int64 {
	if o.minPart > 0 {
		return o.minPart
	}
	return minPartSize
}

func (o LoadOptions) completeDeadline(size int64) time.Duration {
	if o.deadline != nil {
		return o.deadline(size)
	}
	return completeDeadline(size)
}

// completeDeadline bounds the wait for a complete: a store can write the whole
// object again before it replies, so the bound grows with the size.
func completeDeadline(size int64) time.Duration {
	return 2*time.Minute + time.Duration(ceilDiv(size, 1<<30))*time.Minute
}

// LoadPlan is the result of pass 1: what pass 2 creates, writes and skips.
type LoadPlan struct {
	CreateBuckets []string
	Write         []PlannedObject
	Skip          []PlannedObject
}

// PlannedObject is a dumped object and the bucket that it is loaded into.
type PlannedObject struct {
	Index        int
	SourceBucket string
	Bucket       string
	Key          string
	Size         int64
}

// LoadReport records what a load did. A failed load deletes nothing, so the
// report is the list of what the operator can remove.
type LoadReport struct {
	Time           time.Time       `json:"time"`
	Complete       bool            `json:"complete"`
	Error          string          `json:"error,omitempty"`
	CreatedBuckets []string        `json:"created_buckets"`
	Written        []WrittenObject `json:"written"`
	Skipped        []SkippedKey    `json:"skipped"`
	// Uncertain lists the writes that failed with no definite refusal. The
	// store can hold them, but an entry does not prove that load wrote it.
	Uncertain []UncertainKey `json:"uncertain"`
	// OpenUploads lists the multipart uploads that load could not close. An
	// entry with no upload ID is a create whose reply did not come.
	OpenUploads []OpenUpload `json:"open_uploads"`
	// ReportPath is the file that the report was written to, if any.
	ReportPath string `json:"-"`
}

// WrittenObject is one object that the load wrote.
type WrittenObject struct {
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	ETag      string `json:"etag"`
	VersionID string `json:"version_id,omitempty"`
}

// UncertainKey is one object whose write failed after the request was sent.
type UncertainKey struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
}

// OpenUpload is one multipart upload that can still hold parts.
type OpenUpload struct {
	Bucket   string `json:"bucket"`
	Key      string `json:"key"`
	UploadID string `json:"upload_id,omitempty"`
}

// SkippedKey is one selected object that the load did not write.
type SkippedKey struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// ConflictError lists the target keys that exist.
type ConflictError struct {
	Keys []PlannedObject
}

func (e *ConflictError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d target objects exist; use --skip-existing to leave them as they are:", len(e.Keys))
	for i, k := range e.Keys {
		if i == 20 {
			fmt.Fprintf(&b, " and %d more", len(e.Keys)-i)
			break
		}
		fmt.Fprintf(&b, " %s/%s", k.Bucket, k.Key)
	}
	return b.String()
}

func (e *ConflictError) Unwrap() error { return ErrConflict }

// ParseRenames parses src:dest arguments. A source can appear once.
func ParseRenames(args []string) (map[string]string, error) {
	renames := make(map[string]string, len(args))
	for _, a := range args {
		src, dest, ok := strings.Cut(a, ":")
		if !ok || src == "" || dest == "" {
			return nil, fmt.Errorf("--rename %q: use src:dest", a)
		}
		if _, dup := renames[src]; dup {
			return nil, fmt.Errorf("--rename: bucket %s is renamed twice", src)
		}
		renames[src] = dest
	}
	return renames, nil
}

// PlanLoad is pass 1. It reads only the manifest and makes no write: it
// applies the filters and the renames, then looks for each target key.
func PlanLoad(ctx context.Context, store objectprovider.ObjectStore, ar *Reader, opts LoadOptions) (*LoadPlan, error) {
	m := ar.Manifest()
	filter, err := NewFilter(Source{}, opts.Filters)
	if err != nil {
		return nil, err
	}
	dest, err := destinations(m, filter, opts.Renames)
	if err != nil {
		return nil, err
	}

	owned, err := ownedBuckets(ctx, store)
	if err != nil {
		return nil, err
	}
	plan := &LoadPlan{}
	missing := map[string]bool{}
	for _, b := range m.Buckets {
		if d, ok := dest[b.Name]; ok && !owned[d] {
			missing[d] = true
		}
	}

	var conflicts []PlannedObject
	var slashKeys []string
	for _, o := range m.Objects {
		d, ok := dest[o.Bucket]
		if !ok || !filter.Match(o.Bucket, o.Key) {
			continue
		}
		if err := objectprovider.CheckKey(o.Key); err != nil {
			return nil, fmt.Errorf("object %d in bucket %s: %w", o.Index, o.Bucket, err)
		}
		if opts.DropsTrailingSlash && strings.HasSuffix(o.Key, "/") {
			slashKeys = append(slashKeys, o.Bucket+"/"+o.Key)
			continue
		}
		p := PlannedObject{Index: o.Index, SourceBucket: o.Bucket, Bucket: d, Key: o.Key, Size: o.Size}
		if !missing[d] {
			_, err := store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: d, Key: o.Key})
			switch {
			case err == nil:
				conflicts = append(conflicts, p)
				continue
			case errors.Is(err, objectprovider.ErrNoSuchBucket):
				missing[d] = true
			case !errors.Is(err, objectprovider.ErrNoSuchKey):
				return nil, fmt.Errorf("check %s/%s: %w", d, o.Key, err)
			}
		}
		plan.Write = append(plan.Write, p)
	}
	if len(slashKeys) > 0 {
		return nil, fmt.Errorf(`%w, so it cannot load %d keys (%s); leave them out with --exclude "*/"`,
			ErrTrailingSlash, len(slashKeys), strings.Join(slashKeys[:min(len(slashKeys), 20)], " "))
	}
	if len(conflicts) > 0 && !opts.SkipExisting {
		return nil, &ConflictError{Keys: conflicts}
	}
	plan.Skip = conflicts
	for d := range missing {
		plan.CreateBuckets = append(plan.CreateBuckets, d)
	}
	slices.Sort(plan.CreateBuckets)
	return plan, nil
}

// destinations maps each dumped bucket that the filters do not exclude to its
// target name, and checks the renames and the target names.
func destinations(m *Manifest, filter *Filter, renames map[string]string) (map[string]string, error) {
	dumped := map[string]bool{}
	for _, b := range m.Buckets {
		dumped[b.Name] = true
	}
	for src := range renames {
		if !dumped[src] {
			return nil, fmt.Errorf("--rename: bucket %s is not in the dump", src)
		}
	}
	dest := map[string]string{}
	from := map[string]string{}
	for _, b := range m.Buckets {
		if filter.ExcludesBucket(b.Name) {
			continue
		}
		d := b.Name
		if r, ok := renames[b.Name]; ok {
			d = r
		}
		if err := checkBucketName(d); err != nil {
			return nil, err
		}
		if prev, ok := from[d]; ok {
			return nil, fmt.Errorf("buckets %s and %s both load into %s", prev, b.Name, d)
		}
		from[d] = b.Name
		dest[b.Name] = d
	}
	return dest, nil
}

// ownedBuckets lists every bucket of the caller.
func ownedBuckets(ctx context.Context, store objectprovider.ObjectStore) (map[string]bool, error) {
	owned := map[string]bool{}
	req := objectprovider.ListBucketsRequest{}
	for range maxBucketPages {
		resp, err := store.ListBuckets(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("list buckets: %w", err)
		}
		for _, b := range resp.Buckets {
			owned[b.Name] = true
		}
		if resp.ContinuationToken == "" {
			return owned, nil
		}
		if resp.ContinuationToken == req.ContinuationToken {
			return nil, errors.New("the bucket listing returned the same continuation token twice")
		}
		req.ContinuationToken = resp.ContinuationToken
	}
	return nil, fmt.Errorf("the bucket listing did not finish within %d pages", maxBucketPages)
}

// checkBucketName applies the S3 general purpose bucket naming rules.
func checkBucketName(name string) error {
	bad := func(why string) error { return fmt.Errorf("%q is not a valid bucket name: %s", name, why) }
	if len(name) < 3 || len(name) > 63 {
		return bad("it must have 3 to 63 characters")
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return bad("use only lower-case letters, digits, '.' and '-'")
		}
	}
	if !isAlnum(name[0]) || !isAlnum(name[len(name)-1]) {
		return bad("it must start and end with a letter or a digit")
	}
	if strings.Contains(name, "..") {
		return bad("it must not have two adjacent periods")
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return bad("it must not be an IP address")
	}
	for _, p := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, p) {
			return bad("it must not start with " + p)
		}
	}
	for _, s := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, s) {
			return bad("it must not end with " + s)
		}
	}
	return nil
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || '0' <= c && c <= '9'
}

// RunLoad is pass 2. It creates the missing buckets before any object write,
// then writes each planned object only after its body matches its record, and
// checks that the archive is complete. It deletes nothing. On failure the
// report lists what was written, and it is saved in ReportDir.
func RunLoad(ctx context.Context, store objectprovider.ObjectStore, ar *Reader, plan *LoadPlan, opts LoadOptions) (*LoadReport, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	rep := &LoadReport{CreatedBuckets: []string{}, Written: []WrittenObject{}, Skipped: []SkippedKey{}, Uncertain: []UncertainKey{}, OpenUploads: []OpenUpload{}}
	err := RedactError(runLoad(ctx, store, ar, plan, opts, rep))
	rep.Time = now().UTC()
	if err == nil {
		rep.Complete = true
		return rep, nil
	}
	rep.Error = err.Error()
	if opts.ReportDir != "" {
		path, werr := writeReport(opts.ReportDir, rep)
		if werr != nil {
			return rep, fmt.Errorf("%w (and the report was not saved: %w)", err, werr)
		}
		rep.ReportPath = path
	}
	return rep, err
}

func runLoad(ctx context.Context, store objectprovider.ObjectStore, ar *Reader, plan *LoadPlan, opts LoadOptions, rep *LoadReport) error {
	for _, b := range plan.CreateBuckets {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := store.CreateBucket(ctx, objectprovider.CreateBucketRequest{Bucket: b})
		switch {
		case err == nil:
			rep.CreatedBuckets = append(rep.CreatedBuckets, b)
		case errors.Is(err, objectprovider.ErrBucketAlreadyOwned):
		case errors.Is(err, objectprovider.ErrUnsupportedOperation):
			return fmt.Errorf("create bucket %s: %w; this store cannot create buckets safely, so create it first and load again", b, err)
		default:
			return fmt.Errorf("create bucket %s: %w", b, err)
		}
	}

	write := make(map[int]PlannedObject, len(plan.Write))
	for _, p := range plan.Write {
		write[p.Index] = p
	}
	for _, p := range plan.Skip {
		rep.Skipped = append(rep.Skipped, SkippedKey{Bucket: p.Bucket, Key: p.Key, Reason: "the target object exists"})
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		obj, err := ar.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		p, ok := write[obj.Index]
		if !ok {
			if _, err := obj.Verify(); err != nil {
				return err
			}
			continue
		}
		if err := loadObject(ctx, store, obj, p, opts, rep); err != nil {
			return err
		}
	}
	for _, s := range ar.End().Skipped {
		if p, ok := write[s.Index]; ok {
			rep.Skipped = append(rep.Skipped, SkippedKey{Bucket: p.Bucket, Key: p.Key, Reason: "not in the dump: " + s.Reason})
		}
	}
	return nil
}

// loadObject spools the body to a temporary file, verifies it and only then
// writes it with IfNoneMatch.
func loadObject(ctx context.Context, store objectprovider.ObjectStore, obj *Object, p PlannedObject, opts LoadOptions, rep *LoadReport) error {
	spool, err := os.CreateTemp(opts.SpoolDir, "s3load-*")
	if err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}()
	if _, err := io.Copy(spool, obj.Body); err != nil {
		return fmt.Errorf("spool %s/%s: %w", p.SourceBucket, p.Key, err)
	}
	rec, err := obj.Verify()
	if err != nil {
		return err
	}
	if rec.Size > opts.multipartLimit() {
		return loadMultipart(ctx, store, spool, rec, p, opts, rep)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	resp, err := store.PutObject(ctx, objectprovider.PutObjectRequest{
		Bucket:      p.Bucket,
		Key:         p.Key,
		Body:        spool,
		Size:        rec.Size,
		ContentType: rec.ContentType,
		Metadata:    rec.Metadata,
		IfNoneMatch: true,
	})
	switch {
	case err == nil:
		rep.Written = append(rep.Written, WrittenObject{Bucket: p.Bucket, Key: p.Key, ETag: resp.ETag, VersionID: resp.VersionID})
		return nil
	case errors.Is(err, objectprovider.ErrPreconditionFailed) && opts.SkipExisting:
		rep.Skipped = append(rep.Skipped, SkippedKey{Bucket: p.Bucket, Key: p.Key, Reason: "another client wrote the target object during the load"})
		return nil
	case errors.Is(err, objectprovider.ErrPreconditionFailed):
		return fmt.Errorf("put %s/%s: another client wrote it during the load: %w", p.Bucket, p.Key, err)
	case refused(err):
		return fmt.Errorf("put %s/%s: %w", p.Bucket, p.Key, err)
	default:
		rep.Uncertain = append(rep.Uncertain, UncertainKey{Bucket: p.Bucket, Key: p.Key})
		return fmt.Errorf("put %s/%s: %w", p.Bucket, p.Key, err)
	}
}

// partSize is the smallest part size, at least minPart, that writes size bytes
// in at most maxParts parts. A size that needs a part above maxPartSize is
// larger than any store accepts.
func partSize(size, minPart int64) (int64, error) {
	ps := minPart
	if need := ceilDiv(size, maxParts); need > ps {
		ps = ceilDiv(need, 1<<20) << 20
	}
	if ps > maxPartSize {
		return 0, fmt.Errorf("%w: %d bytes need parts above 5 GiB, which no store accepts", objectprovider.ErrInvalidArgument, size)
	}
	return ps, nil
}

func ceilDiv(a, b int64) int64 {
	return (a + b - 1) / b
}

// loadMultipart writes a verified spool file in parts. A key that exists
// before the complete is left as it is; a write by another client between that
// check and the end of the complete is replaced, because it has no condition.
func loadMultipart(ctx context.Context, store objectprovider.ObjectStore, spool *os.File, rec *ObjectRecord, p PlannedObject, opts LoadOptions, rep *LoadReport) error {
	size, err := partSize(rec.Size, opts.minPartSize())
	if err != nil {
		return fmt.Errorf("put %s/%s: %w", p.Bucket, p.Key, err)
	}
	created, err := store.CreateMultipartUpload(ctx, objectprovider.CreateMultipartUploadRequest{
		Bucket: p.Bucket, Key: p.Key, ContentType: rec.ContentType, Metadata: rec.Metadata,
	})
	if err != nil {
		if !refused(err) {
			rep.OpenUploads = append(rep.OpenUploads, OpenUpload{Bucket: p.Bucket, Key: p.Key})
		}
		return fmt.Errorf("start upload of %s/%s: %w", p.Bucket, p.Key, err)
	}
	id := created.UploadID
	// abort runs after an interrupt too, and cannot hang the exit. An upload
	// that it cannot close goes in the report.
	abort := func(cause error) error {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()
		err := store.AbortMultipartUpload(actx, objectprovider.AbortMultipartUploadRequest{Bucket: p.Bucket, Key: p.Key, UploadID: id})
		if err == nil {
			return cause
		}
		rep.OpenUploads = append(rep.OpenUploads, OpenUpload{Bucket: p.Bucket, Key: p.Key, UploadID: id})
		if cause == nil {
			return fmt.Errorf("abort upload %s of %s/%s: %w", id, p.Bucket, p.Key, err)
		}
		// RedactError rewrites only the first S3 error, so each one is redacted.
		return fmt.Errorf("%w (and the abort of upload %s failed: %w)", RedactError(cause), id, RedactError(err))
	}

	parts := make([]objectprovider.CompletedPart, 0, ceilDiv(rec.Size, size))
	for n, off := int32(1), int64(0); off < rec.Size; n, off = n+1, off+size {
		if err := ctx.Err(); err != nil {
			return abort(err)
		}
		length := min(size, rec.Size-off)
		resp, err := store.UploadPart(ctx, objectprovider.UploadPartRequest{
			Bucket: p.Bucket, Key: p.Key, UploadID: id, PartNumber: n, Body: io.NewSectionReader(spool, off, length), Size: length,
		})
		if err != nil {
			return abort(fmt.Errorf("put part %d of %s/%s: %w", n, p.Bucket, p.Key, err))
		}
		parts = append(parts, objectprovider.CompletedPart{PartNumber: n, ETag: resp.ETag})
	}

	_, err = store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: p.Bucket, Key: p.Key})
	switch {
	case err == nil && opts.SkipExisting:
		if err := abort(nil); err != nil {
			return err
		}
		rep.Skipped = append(rep.Skipped, SkippedKey{Bucket: p.Bucket, Key: p.Key, Reason: "another client wrote the target object during the load"})
		return nil
	case err == nil:
		return abort(fmt.Errorf("put %s/%s: another client wrote it during the load: %w", p.Bucket, p.Key, objectprovider.ErrPreconditionFailed))
	case !errors.Is(err, objectprovider.ErrNoSuchKey):
		return abort(fmt.Errorf("check %s/%s before the complete: %w", p.Bucket, p.Key, err))
	}

	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	cctx, cancel := context.WithTimeout(ctx, opts.completeDeadline(rec.Size))
	defer cancel()
	resp, err := store.CompleteMultipartUpload(cctx, objectprovider.CompleteMultipartUploadRequest{
		Bucket: p.Bucket, Key: p.Key, UploadID: id, Parts: parts,
	})
	switch {
	case err == nil:
		rep.Written = append(rep.Written, WrittenObject{Bucket: p.Bucket, Key: p.Key, ETag: resp.ETag, VersionID: resp.VersionID})
		return nil
	case errors.Is(err, objectprovider.ErrNoSuchUpload):
		// Another client closed the upload, so nothing is written and nothing is open.
		return fmt.Errorf("complete %s/%s: %w", p.Bucket, p.Key, err)
	case refused(err):
		return abort(fmt.Errorf("complete %s/%s: %w", p.Bucket, p.Key, err))
	default:
		// The complete can have landed, so an abort could remove the object.
		rep.Uncertain = append(rep.Uncertain, UncertainKey{Bucket: p.Bucket, Key: p.Key})
		rep.OpenUploads = append(rep.OpenUploads, OpenUpload{Bucket: p.Bucket, Key: p.Key, UploadID: id})
		return fmt.Errorf("complete %s/%s: %w", p.Bucket, p.Key, err)
	}
}

// writeReport saves rep as a new JSON file in dir.
func writeReport(dir string, rep *LoadReport) (string, error) {
	f, err := os.CreateTemp(dir, "spx-s3-load-report-*.json")
	if err != nil {
		return "", err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return filepath.Clean(f.Name()), nil
}

// refused reports an error with which the store refused the write, so the
// object was not written.
func refused(err error) bool {
	for _, e := range []error{
		objectprovider.ErrAccessDenied, objectprovider.ErrInvalidArgument,
		objectprovider.ErrNoSuchBucket, objectprovider.ErrUnsupportedOperation,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
