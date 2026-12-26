package tags

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	ec2key "github.com/mulgadc/spinifex/spinifex/domains/ec2/key"
	ec2tgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/tgw"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Ensure TagsServiceImpl implements TagsService.
var _ TagsService = (*TagsServiceImpl)(nil)

// Ensure TagsServiceImpl can project instance record tags into the store.
var _ ec2instance.InstanceTagWriter = (*TagsServiceImpl)(nil)

// Ensure TagsServiceImpl can both project and clear vpc/subnet/sg/eni record tags.
var _ ec2vpc.CentralTagStore = (*TagsServiceImpl)(nil)

// Ensure TagsServiceImpl can both project and clear key-pair record tags.
var _ ec2key.CentralTagStore = (*TagsServiceImpl)(nil)

// Ensure TagsServiceImpl can project, scan and clear peering connection tags.
var _ ec2vpcpeering.CentralTagStore = (*TagsServiceImpl)(nil)

// Implements ec2tgw.CentralTagStore so the Transit Gateway service can write
// and sweep the central index.
var _ ec2tgw.CentralTagStore = (*TagsServiceImpl)(nil)

// TagsServiceImpl implements TagsService over a JetStream KV bucket, one entry
// per resource, scoped by account in the key.
//
// The bucket replaced a per-resource S3 object because a tag write is a
// read-modify-write of the whole set and the handler answers on a cluster-wide
// queue group: only a compare-and-swap keeps two nodes from losing each other's
// keys. The object store is still held to read resources written before the
// move; nothing writes to it.
type TagsServiceImpl struct {
	config  *config.Config
	store   objectstore.ObjectStore
	kv      jetstream.KeyValue
	volumes VolumeTagReader
}

// VolumeTagReader reads volume tags from the volume record, the record
// DescribeVolumes reads. A nil volumeIDs lists every volume of the account;
// an ID with no record is left out of the result.
type VolumeTagReader interface {
	VolumeTags(ctx context.Context, accountID string, volumeIDs []string) (map[string]map[string]string, error)
	// VolumeIDs lists the account's volume IDs without reading a record.
	VolumeIDs(ctx context.Context, accountID string) ([]string, error)
}

// SetVolumeTagReader makes DescribeTags take its volume rows from r instead of
// from the tag store, so DescribeTags and DescribeVolumes cannot disagree.
func (s *TagsServiceImpl) SetVolumeTagReader(r VolumeTagReader) {
	s.volumes = r
}

// NewTagsServiceImpl creates a new tags service implementation.
func NewTagsServiceImpl(cfg *config.Config, kv jetstream.KeyValue) *TagsServiceImpl {
	store := objectstore.NewS3ObjectStoreFromConfig(
		cfg.Predastore.Host,
		cfg.Predastore.Region,
		cfg.Predastore.AccessKey,
		cfg.Predastore.SecretKey,
	)

	return &TagsServiceImpl{
		config: cfg,
		store:  store,
		kv:     kv,
	}
}

// NewTagsServiceImplWithStore creates a tags service with a custom ObjectStore (for testing).
func NewTagsServiceImplWithStore(cfg *config.Config, store objectstore.ObjectStore, kv jetstream.KeyValue) *TagsServiceImpl {
	return &TagsServiceImpl{
		config: cfg,
		store:  store,
		kv:     kv,
	}
}

// describeTagsResourceType is the resource-type filter value DescribeTags
// reports. An unrecognised prefix keeps emitting "unknown" so the filter's wire
// behaviour is unchanged; authorization treats it as unresolvable instead.
func describeTagsResourceType(resourceID string) string {
	// Launch templates carry an explicit type in EC2 requests, but the
	// central tag index has only the ID when GetResources needs the ARN.
	if strings.HasPrefix(resourceID, "lt-") {
		return string(arn.EC2LaunchTemplate)
	}
	kind, ok := arn.EC2TypeForID(resourceID)
	if !ok {
		return "unknown"
	}
	return string(kind)
}

// Taggable resources whose ids arn.EC2TypeForID does not type, because their
// ARN type is named by a parameter rather than derived from the id.
var untypedTaggablePrefixes = []string{"lt-", "cr-", "sir-"}

// A recognised prefix followed by characters that cannot break the tag store's
// KV key, which a wildcard, space or dot in the id would.
var taggableIDShape = regexp.MustCompile(`^[a-z]+-[A-Za-z0-9_-]+$`)

// isTaggableID reports whether CreateTags accepts resourceID. Only new writes
// are checked: entries already stored under an untypable id are left in place
// and stay visible to DescribeTags and removable by DeleteTags.
func isTaggableID(resourceID string) bool {
	if !taggableIDShape.MatchString(resourceID) {
		return false
	}
	if _, ok := arn.EC2TypeForID(resourceID); ok {
		return true
	}
	return slices.ContainsFunc(untypedTaggablePrefixes, func(p string) bool {
		return strings.HasPrefix(resourceID, p)
	})
}

// getTagsKey returns the S3 key for storing tags for a resource, scoped by account.
func getTagsKey(accountID, resourceID string) string {
	return "tags/" + accountID + "/" + resourceID + ".json"
}

// getTagsPrefix returns the S3 prefix for listing all tags for an account.
func getTagsPrefix(accountID string) string {
	return "tags/" + accountID + "/"
}

// decodeTags decodes a stored tag map into a non-nil map, so a stored JSON
// "null" (which Unmarshal leaves untouched without error) yields an empty map
// rather than a nil one a caller would panic on when indexing.
func decodeTags(data []byte) (map[string]string, error) {
	tags := make(map[string]string)
	if len(data) == 0 {
		return tags, nil
	}
	if err := json.Unmarshal(data, &tags); err != nil {
		return nil, err
	}
	if tags == nil {
		tags = make(map[string]string)
	}
	return tags, nil
}

func encodeTags(tags map[string]string) ([]byte, error) {
	if tags == nil {
		tags = make(map[string]string)
	}
	return json.Marshal(tags)
}

// legacyTags reads a resource's tags from the object store the tag index used
// before it moved to KV. An absent object means the resource was never written
// there, which is the ordinary case for anything tagged since.
func (s *TagsServiceImpl) legacyTags(ctx context.Context, accountID, resourceID string) (map[string]string, error) {
	if s.store == nil {
		return make(map[string]string), nil
	}

	result, err := s.store.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.config.Predastore.Bucket),
		Key:    aws.String(getTagsKey(accountID, resourceID)),
	})
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}
	defer result.Body.Close()

	data, err := io.ReadAll(result.Body)
	if err != nil {
		return nil, err
	}
	return decodeTags(data)
}

// deleteLegacyTags removes a resource's pre-move object. Without it a resource
// whose KV entry is deleted would have its old tags reappear from the fallback
// read on the next describe.
func (s *TagsServiceImpl) deleteLegacyTags(ctx context.Context, accountID, resourceID string) error {
	if s.store == nil {
		return nil
	}
	_, err := s.store.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.config.Predastore.Bucket),
		Key:    aws.String(getTagsKey(accountID, resourceID)),
	})
	if err != nil && !objectstore.IsNoSuchKeyError(err) {
		return err
	}
	return nil
}

// getResourceTags returns a resource's tags, preferring the KV entry and falling
// back to the pre-move object for a resource not yet written since.
func (s *TagsServiceImpl) getResourceTags(ctx context.Context, accountID, resourceID string) (map[string]string, error) {
	tags, found, err := s.readKVTags(ctx, accountID, resourceID)
	if err != nil {
		return nil, err
	}
	if found {
		return tags, nil
	}
	return s.legacyTags(ctx, accountID, resourceID)
}

// DeleteAllTags removes the stored tags for a resource, so describe-tags stops
// reporting a resource that is gone. Instance terminate uses it while the
// terminated record keeps its own tags until TTL; the vpc delete paths use it
// to retire the entry outright. Idempotent: an absent entry is not an error.
func (s *TagsServiceImpl) DeleteAllTags(ctx context.Context, accountID, resourceID string) error {
	if err := s.deleteTagsEntry(ctx, accountID, resourceID); err != nil {
		return err
	}
	return s.deleteLegacyTags(ctx, accountID, resourceID)
}

// CreateTags adds or overwrites tags for the specified resources.
func (s *TagsServiceImpl) CreateTags(ctx context.Context, input *ec2.CreateTagsInput, accountID string) (*ec2.CreateTagsOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if len(input.Resources) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	if len(input.Tags) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	slog.InfoContext(ctx, "CreateTags request", "resources", len(input.Resources), "tags", len(input.Tags))

	for _, resourceID := range input.Resources {
		if resourceID != nil && !isTaggableID(*resourceID) {
			slog.InfoContext(ctx, "CreateTags rejected unrecognised resource id", "resourceId", *resourceID)
			return nil, errors.New(awserrors.ErrorInvalidID)
		}
		// The only prefix list is AWS-managed and derived, with no record to hold
		// a per-account tag.
		if resourceID != nil && strings.HasPrefix(*resourceID, "pl-") {
			return nil, awserrors.Errorf(awserrors.ErrorUnsupportedOperation, "The action is not supported for an AWS-managed prefix list.")
		}
	}

	for _, resourceID := range input.Resources {
		if resourceID == nil {
			continue
		}

		// The merge runs inside the CAS attempt, so a writer that loses the race
		// re-reads the other writer's keys and adds its own on top of them.
		err := s.mutateTags(ctx, accountID, *resourceID, func(tags map[string]string) {
			for _, tag := range input.Tags {
				if tag.Key != nil && tag.Value != nil {
					tags[*tag.Key] = *tag.Value
				}
			}
		})
		if err != nil {
			slog.ErrorContext(ctx, "CreateTags failed to save tags", "resourceId", *resourceID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		slog.InfoContext(ctx, "CreateTags applied", "resourceId", *resourceID, "tagCount", len(input.Tags))
	}

	return &ec2.CreateTagsOutput{}, nil
}

// taggedResourceIDs lists every resource the account has tags for, across both
// the KV bucket and the objects written before the store moved.
//
// The two are unioned rather than read in preference order because a resource
// migrated by a write since the move exists in both, and a resource never
// touched since exists only in the object store. Sorting keeps a describe's
// order stable between calls, which the KV listing does not guarantee on its
// own.
func (s *TagsServiceImpl) taggedResourceIDs(ctx context.Context, accountID string) ([]string, error) {
	seen := make(map[string]struct{})

	keys, err := kvstore.Keys(ctx, s.kv)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, fmt.Errorf("list tag keys: %w", err)
	}
	for _, key := range keys {
		if resourceID, ok := resourceIDFromKVKey(key, accountID); ok {
			seen[resourceID] = struct{}{}
		}
	}

	if s.store != nil {
		objects, _, lerr := objectstore.ListAll(ctx, s.store, &s3.ListObjectsV2Input{
			Bucket: aws.String(s.config.Predastore.Bucket),
			Prefix: aws.String(getTagsPrefix(accountID)),
		})
		if lerr != nil {
			return nil, fmt.Errorf("list legacy tag objects: %w", lerr)
		}
		for _, obj := range objects {
			if obj == nil || obj.Key == nil {
				continue
			}
			resourceID := strings.TrimPrefix(*obj.Key, getTagsPrefix(accountID))
			resourceID = strings.TrimSuffix(resourceID, ".json")
			if resourceID == "" {
				continue
			}
			seen[resourceID] = struct{}{}
		}
	}

	return slices.Sorted(maps.Keys(seen)), nil
}

var describeTagsValidFilters = map[string]bool{
	"resource-id":   true,
	"resource-type": true,
	"key":           true,
	"value":         true,
	"tag-key":       true,
	"tag-value":     true,
}

// DescribeTags returns the tag rows matching the filters, ordered by resource
// ID then key. With MaxResults, one page reads at most MaxResults resources'
// tags, and NextToken resumes at the first row it did not return.
func (s *TagsServiceImpl) DescribeTags(ctx context.Context, input *ec2.DescribeTagsInput, accountID string) (*ec2.DescribeTagsOutput, error) {
	if input == nil {
		input = &ec2.DescribeTagsInput{}
	}
	filters, err := awsfilters.ParseFilters(input.Filters, describeTagsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeTags: invalid filter", "err", err)
		return nil, err
	}
	// The gateway checks the MaxResults range; only the token is checked here.
	page, err := paging.EC2{}.Parse("DescribeTags", nil, input.NextToken, 0)
	if err != nil {
		return nil, err
	}
	limit := int(aws.Int64Value(input.MaxResults))

	slog.InfoContext(ctx, "DescribeTags request", "maxResults", limit)

	ids, listedVolumes, listed, err := s.describeCandidates(ctx, accountID, filters, limit > 0)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTags failed to list tagged resources", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	fromID, fromKey, _ := strings.Cut(page.From, rowKeySeparator)
	start, _ := slices.BinarySearch(ids, fromID)
	ids = ids[start:]
	var next *string
	if limit > 0 && len(ids) > limit {
		next = aws.String(ResourcePageToken(ids[limit]))
		ids = ids[:limit]
	}

	tagsByID, err := s.readDescribeTags(ctx, accountID, ids, listedVolumes, listed)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTags failed to read volume tags", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var tags []*ec2.TagDescription
rows:
	for _, resourceID := range ids {
		resourceType := describeTagsResourceType(resourceID)
		resourceTags := tagsByID[resourceID]
		for _, key := range slices.Sorted(maps.Keys(resourceTags)) {
			value := resourceTags[key]
			if (resourceID == fromID && key < fromKey) || !rowMatchesFilters(filters, key, value) {
				continue
			}
			if limit > 0 && len(tags) == limit {
				next = aws.String(paging.EncodeToken("DescribeTags", resourceID+rowKeySeparator+key))
				break rows
			}
			tags = append(tags, &ec2.TagDescription{
				ResourceId:   aws.String(resourceID),
				ResourceType: aws.String(resourceType),
				Key:          aws.String(key),
				Value:        aws.String(value),
			})
		}
	}

	slog.InfoContext(ctx, "DescribeTags completed", "count", len(tags))

	return &ec2.DescribeTagsOutput{Tags: tags, NextToken: next}, nil
}

// rowKeySeparator joins a resource ID and a tag key in a page token. It sorts
// before every character an ID can hold, so the joined keys keep row order.
const rowKeySeparator = "\x00"

// ResourcePageToken is the DescribeTags NextToken that resumes at the first
// row of resourceID, so a caller can page by whole resources.
func ResourcePageToken(resourceID string) string {
	return paging.EncodeToken("DescribeTags", resourceID+rowKeySeparator)
}

// rowMatchesFilters applies the row filters to one tag. On DescribeTags, AWS
// applies tag-key and tag-value to each tag row, exactly as key and value.
func rowMatchesFilters(filters map[string][]string, key, value string) bool {
	return awsfilters.MatchesAny(filters["key"], key) &&
		awsfilters.MatchesAny(filters["value"], value) &&
		awsfilters.MatchesAny(filters["tag-key"], key) &&
		awsfilters.MatchesAny(filters["tag-value"], value) &&
		rowMatchesTagFilters(filters, key, value)
}

func isVolumeID(resourceID string) bool {
	return strings.HasPrefix(resourceID, "vol-")
}

const filterWildcards = `*?\`

// exactResourceIDs reports whether every resource-id filter value names one
// resource the tag store can hold, so the request needs no listing.
func exactResourceIDs(ids []string) bool {
	return len(ids) > 0 && !slices.ContainsFunc(ids, func(id string) bool {
		return strings.ContainsAny(id, filterWildcards) || !taggableIDShape.MatchString(id)
	})
}

// mayMatchVolumeID reports whether a wildcard resource-id pattern can match a
// volume ID, judged from its literal text before the first wildcard.
func mayMatchVolumeID(pattern string) bool {
	lit := pattern
	if i := strings.IndexAny(pattern, filterWildcards); i >= 0 {
		lit = pattern[:i]
	}
	return strings.HasPrefix(lit, "vol-") || strings.HasPrefix("vol-", lit)
}

// describeCandidates returns the sorted IDs that pass the resource-id and
// resource-type filters, from keys only. Exact IDs need no listing. An
// unpaged listing reads the volume records whole and returns their tags.
func (s *TagsServiceImpl) describeCandidates(ctx context.Context, accountID string, filters map[string][]string, paged bool) (ids []string, volumeTags map[string]map[string]string, listed bool, err error) {
	patterns := filters["resource-id"]
	if exactResourceIDs(patterns) {
		ids = slices.Clone(patterns)
	} else {
		listed = true
		if ids, err = s.taggedResourceIDs(ctx, accountID); err != nil {
			return nil, nil, false, err
		}
		if s.volumes != nil {
			ids = slices.DeleteFunc(ids, isVolumeID)
			wantVolumes := awsfilters.MatchesAny(filters["resource-type"], "volume") &&
				(len(patterns) == 0 || slices.ContainsFunc(patterns, mayMatchVolumeID))
			switch {
			case wantVolumes && paged:
				volumeIDs, verr := s.volumes.VolumeIDs(ctx, accountID)
				if verr != nil {
					return nil, nil, false, verr
				}
				ids = append(ids, volumeIDs...)
			case wantVolumes:
				if volumeTags, err = s.volumes.VolumeTags(ctx, accountID, nil); err != nil {
					return nil, nil, false, err
				}
				ids = slices.AppendSeq(ids, maps.Keys(volumeTags))
			}
		}
	}
	ids = slices.DeleteFunc(ids, func(id string) bool {
		return !awsfilters.MatchesAny(patterns, id) ||
			!awsfilters.MatchesAny(filters["resource-type"], describeTagsResourceType(id))
	})
	slices.Sort(ids)
	return slices.Compact(ids), volumeTags, listed, nil
}

// readDescribeTags reads the tags of ids. Volume IDs come from volumeTags
// when the listing already read them, else from one batch of point reads.
func (s *TagsServiceImpl) readDescribeTags(ctx context.Context, accountID string, ids []string, volumeTags map[string]map[string]string, listed bool) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string, len(ids))
	var volumeIDs []string
	for _, id := range ids {
		if s.volumes != nil && isVolumeID(id) {
			if volumeTags == nil {
				volumeIDs = append(volumeIDs, id)
			} else if t, ok := volumeTags[id]; ok {
				out[id] = t
			}
			continue
		}
		t, err := s.getResourceTags(ctx, accountID, id)
		if err != nil {
			slog.WarnContext(ctx, "DescribeTags failed to get tags", "resourceId", id, "err", err)
			continue
		}
		out[id] = t
	}
	if len(volumeIDs) == 0 {
		return out, nil
	}
	read, err := s.volumes.VolumeTags(ctx, accountID, volumeIDs)
	if err != nil && listed {
		// A listing skips a record it cannot read, as a whole-account read does.
		read = make(map[string]map[string]string)
		for _, id := range volumeIDs {
			t, verr := s.volumes.VolumeTags(ctx, accountID, []string{id})
			if verr != nil {
				slog.WarnContext(ctx, "DescribeTags skipped an unreadable volume", "resourceId", id, "err", verr)
				continue
			}
			maps.Copy(read, t)
		}
	} else if err != nil {
		return nil, err
	}
	maps.Copy(out, read)
	return out, nil
}

// rowMatchesTagFilters applies each tag:<key> filter to one tag row, as
// tag-key and tag-value are applied here: the row must be that key, with a
// value the filter names.
func rowMatchesTagFilters(filters map[string][]string, key, value string) bool {
	for name, values := range filters {
		tagKey, ok := strings.CutPrefix(name, "tag:")
		if !ok {
			continue
		}
		if key != tagKey || !awsfilters.MatchesAny(values, value) {
			return false
		}
	}
	return true
}

// DeleteTags removes tags from the specified resources.
func (s *TagsServiceImpl) DeleteTags(ctx context.Context, input *ec2.DeleteTagsInput, accountID string) (*ec2.DeleteTagsOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if len(input.Resources) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	slog.InfoContext(ctx, "DeleteTags request", "resources", len(input.Resources), "tags", len(input.Tags))

	remove := tagmirror.RemoveTagsMut(input)

	for _, resourceID := range input.Resources {
		if resourceID == nil {
			continue
		}

		var remaining int
		err := s.mutateTags(ctx, accountID, *resourceID, func(tags map[string]string) {
			remove(tags)
			remaining = len(tags)
		})
		if err != nil {
			slog.ErrorContext(ctx, "DeleteTags failed to save tags", "resourceId", *resourceID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		slog.InfoContext(ctx, "DeleteTags applied", "resourceId", *resourceID, "remainingTags", remaining)
	}

	return &ec2.DeleteTagsOutput{}, nil
}
