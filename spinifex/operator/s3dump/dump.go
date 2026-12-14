package s3dump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// maxBucketPages stops a store that never ends a bucket listing.
const maxBucketPages = 10000

// DumpOptions selects what a dump holds.
type DumpOptions struct {
	Source  Source
	Filters []FilterRule
	// Region is the store's Region. A selected bucket that reports another
	// Region stops the dump before it writes.
	Region      string
	ToolVersion string
	// Now gives the creation time. Nil uses time.Now.
	Now func() time.Time
}

// DumpPlan is the listing of a dump: the manifest and the totals.
type DumpPlan struct {
	Manifest Manifest
	Buckets  []BucketTotal
	Objects  int
	Bytes    int64
}

// BucketTotal is the object count and bytes of one bucket at list time.
type BucketTotal struct {
	Name    string
	Objects int
	Bytes   int64
}

// DumpResult is what a dump wrote.
type DumpResult struct {
	Written int
	Skipped []SkippedObject
	Bytes   int64
}

// OtherRegionError names the selected buckets that report a Region other than
// the store's Region.
type OtherRegionError struct {
	Region  string
	Buckets []objectprovider.Bucket
}

func (e *OtherRegionError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d selected buckets are not in Region %s:", len(e.Buckets), e.Region)
	for _, bk := range e.Buckets {
		fmt.Fprintf(&b, " %s (%s)", bk.Name, bk.Region)
	}
	b.WriteString(`; dump each Region with its own --region, and leave these buckets out of this run with --exclude "<bucket>/*"`)
	return b.String()
}

// PlanDump lists the source and applies the filters. It reads no object body.
func PlanDump(ctx context.Context, store objectprovider.ObjectStore, opts DumpOptions) (*DumpPlan, error) {
	filter, err := NewFilter(opts.Source, opts.Filters)
	if err != nil {
		return nil, err
	}
	buckets, err := dumpBuckets(ctx, store, opts, filter)
	if err != nil {
		return nil, err
	}

	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	plan := &DumpPlan{Manifest: Manifest{
		FormatVersion: FormatVersion,
		Source:        opts.Source.String(),
		Filters:       slices.Clone(opts.Filters),
		Created:       now().UTC(),
		ToolVersion:   opts.ToolVersion,
	}}
	for _, bucket := range buckets {
		objects, _, err := objectprovider.ListAll(ctx, store, objectprovider.ListObjectsRequest{
			Bucket: bucket,
			Prefix: opts.Source.ListPrefix(),
		})
		if err != nil {
			return nil, fmt.Errorf("list bucket %s: %w", bucket, err)
		}
		total := BucketTotal{Name: bucket}
		for _, o := range objects {
			if !filter.Match(bucket, o.Key) {
				continue
			}
			if err := objectprovider.CheckKey(o.Key); err != nil {
				return nil, fmt.Errorf("bucket %s: %w; leave it out with --exclude", bucket, err)
			}
			if len(plan.Manifest.Objects) == MaxObjects {
				return nil, fmt.Errorf("the dump selects more than %d objects", MaxObjects)
			}
			plan.Manifest.Objects = append(plan.Manifest.Objects, ManifestObject{
				Index: len(plan.Manifest.Objects) + 1, Bucket: bucket, Key: o.Key, Size: o.Size,
			})
			total.Objects++
			total.Bytes += o.Size
		}
		plan.Manifest.Buckets = append(plan.Manifest.Buckets, ManifestBucket{Name: bucket})
		plan.Buckets = append(plan.Buckets, total)
		plan.Objects += total.Objects
		plan.Bytes += total.Bytes
	}
	return plan, nil
}

// dumpBuckets returns the buckets of the source that the filters do not
// exclude. For s3://, a selected bucket in another Region is an error.
func dumpBuckets(ctx context.Context, store objectprovider.ObjectStore, opts DumpOptions, filter *Filter) ([]string, error) {
	if opts.Source.Bucket != "" {
		if err := objectprovider.CheckBucket(opts.Source.Bucket); err != nil {
			return nil, err
		}
		return []string{opts.Source.Bucket}, nil
	}

	var names []string
	var other []objectprovider.Bucket
	seen := map[string]bool{}
	req := objectprovider.ListBucketsRequest{}
	for page := 0; ; page++ {
		if page == maxBucketPages {
			return nil, fmt.Errorf("the bucket listing did not finish within %d pages", maxBucketPages)
		}
		resp, err := store.ListBuckets(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("list buckets: %w", err)
		}
		for _, b := range resp.Buckets {
			if seen[b.Name] || filter.ExcludesBucket(b.Name) {
				continue
			}
			seen[b.Name] = true
			if b.Region != "" && b.Region != opts.Region {
				other = append(other, b)
				continue
			}
			names = append(names, b.Name)
		}
		if resp.ContinuationToken == "" {
			break
		}
		if resp.ContinuationToken == req.ContinuationToken {
			return nil, errors.New("the bucket listing returned the same continuation token twice")
		}
		req.ContinuationToken = resp.ContinuationToken
	}
	if len(other) > 0 {
		return nil, &OtherRegionError{Region: opts.Region, Buckets: other}
	}
	slices.Sort(names)
	return names, nil
}

// WriteDump writes the archive of plan to w. An object deleted after the
// listing is a skipped entry; any other read error stops the dump.
func WriteDump(ctx context.Context, store objectprovider.ObjectStore, plan *DumpPlan, w io.Writer, compress bool) (_ *DumpResult, err error) {
	aw, err := NewWriter(w, plan.Manifest, compress)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = aw.fail(err)
		}
	}()
	res := &DumpResult{}
	for _, o := range plan.Manifest.Objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := store.GetObject(ctx, objectprovider.GetObjectRequest{Bucket: o.Bucket, Key: o.Key})
		if errors.Is(err, objectprovider.ErrNoSuchKey) {
			reason := "deleted after the listing"
			if err := aw.Skip(o.Index, reason); err != nil {
				return nil, err
			}
			res.Skipped = append(res.Skipped, SkippedObject{Index: o.Index, Bucket: o.Bucket, Key: o.Key, Reason: reason})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get %s/%s: %w", o.Bucket, o.Key, err)
		}
		obj := resp.Object
		_, err = aw.WriteObject(o.Index, obj.Size, resp.Body, ObjectInfo{
			ETag: obj.ETag, ContentType: obj.ContentType, Metadata: obj.Metadata, LastModified: obj.LastModified,
		})
		closeErr := resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("dump %s/%s: %w", o.Bucket, o.Key, err)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("dump %s/%s: close body: %w", o.Bucket, o.Key, closeErr)
		}
		res.Written++
		res.Bytes += obj.Size
	}
	if err := aw.Close(); err != nil {
		return nil, err
	}
	return res, nil
}
