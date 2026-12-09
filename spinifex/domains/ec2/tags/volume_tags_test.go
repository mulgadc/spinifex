package tags

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeVolumeTags serves volume records and records whether each call was a
// list (nil IDs) or a point read.
type fakeVolumeTags struct {
	tags   map[string]map[string]string
	calls  [][]string
	listed int
}

func (f *fakeVolumeTags) VolumeTags(_ context.Context, _ string, volumeIDs []string) (map[string]map[string]string, error) {
	f.calls = append(f.calls, volumeIDs)
	out := map[string]map[string]string{}
	for id, tags := range f.tags {
		if volumeIDs == nil || slices.Contains(volumeIDs, id) {
			out[id] = tags
		}
	}
	return out, nil
}

func (f *fakeVolumeTags) VolumeIDs(context.Context, string) ([]string, error) {
	f.listed++
	return slices.Collect(maps.Keys(f.tags)), nil
}

// volumeTagsService has one instance tagged in the tag store, a stale vol- row
// in the tag store, and two volume records that carry the authoritative tags.
func volumeTagsService(t *testing.T) (*TagsServiceImpl, *fakeVolumeTags) {
	t.Helper()
	svc, _ := setupTestTagsService(t)
	_, err := svc.CreateTags(t.Context(), &ec2.CreateTagsInput{
		Resources: []*string{aws.String("i-test1"), aws.String("vol-aaa")},
		Tags:      []*ec2.Tag{{Key: aws.String("Stale"), Value: aws.String("index")}},
	}, testAccountID)
	require.NoError(t, err)
	vols := &fakeVolumeTags{tags: map[string]map[string]string{
		"vol-aaa": {"Name": "data"},
		"vol-bbb": {"Name": "root", "Team": "storage"},
	}}
	svc.SetVolumeTagReader(vols)
	return svc, vols
}

type row struct{ id, typ, key, value string }

func describeRows(t *testing.T, svc *TagsServiceImpl, filters ...*ec2.Filter) []row {
	t.Helper()
	out, err := svc.DescribeTags(t.Context(), &ec2.DescribeTagsInput{Filters: filters}, testAccountID)
	require.NoError(t, err)
	var rows []row
	for _, tag := range out.Tags {
		rows = append(rows, row{aws.StringValue(tag.ResourceId), aws.StringValue(tag.ResourceType), aws.StringValue(tag.Key), aws.StringValue(tag.Value)})
	}
	return rows
}

func filter(name string, values ...string) *ec2.Filter {
	return &ec2.Filter{Name: aws.String(name), Values: aws.StringSlice(values)}
}

func TestDescribeTags_VolumeRowsComeFromVolumeRecords(t *testing.T) {
	svc, vols := volumeTagsService(t)

	rows := describeRows(t, svc)
	assert.ElementsMatch(t, []row{
		{"i-test1", "instance", "Stale", "index"},
		{"vol-aaa", "volume", "Name", "data"},
		{"vol-bbb", "volume", "Name", "root"},
		{"vol-bbb", "volume", "Team", "storage"},
	}, rows, "the stale vol- row in the tag store is not served")
	assert.Equal(t, [][]string{nil}, vols.calls, "an unfiltered call lists the volumes")
}

func TestDescribeTags_ExactVolumeIDIsAPointRead(t *testing.T) {
	svc, vols := volumeTagsService(t)

	rows := describeRows(t, svc, filter("resource-id", "vol-bbb", "i-test1", "vol-missing"))
	assert.ElementsMatch(t, []row{
		{"i-test1", "instance", "Stale", "index"},
		{"vol-bbb", "volume", "Name", "root"},
		{"vol-bbb", "volume", "Team", "storage"},
	}, rows)
	assert.Equal(t, [][]string{{"vol-bbb", "vol-missing"}}, vols.calls)
}

func TestDescribeTags_WildcardVolumeIDListsTheVolumes(t *testing.T) {
	svc, vols := volumeTagsService(t)

	rows := describeRows(t, svc, filter("resource-id", "vol-a*"))
	assert.Equal(t, []row{{"vol-aaa", "volume", "Name", "data"}}, rows)
	assert.Equal(t, [][]string{nil}, vols.calls)
}

func TestDescribeTags_KeyFilterAppliesToVolumeRows(t *testing.T) {
	svc, _ := volumeTagsService(t)

	rows := describeRows(t, svc, filter("key", "Team"))
	assert.Equal(t, []row{{"vol-bbb", "volume", "Team", "storage"}}, rows)
}

func TestDescribeTags_InstanceTypeFilterSkipsVolumes(t *testing.T) {
	svc, vols := volumeTagsService(t)

	rows := describeRows(t, svc, filter("resource-type", "instance"))
	assert.Equal(t, []row{{"i-test1", "instance", "Stale", "index"}}, rows)
	assert.Empty(t, vols.calls, "no volume read when the type filter excludes volumes")
}

// failingVolumeTags fails every read, so a test can show a request never
// reaches the volume records.
type failingVolumeTags struct{}

func (failingVolumeTags) VolumeTags(context.Context, string, []string) (map[string]map[string]string, error) {
	return nil, errors.New("volume store unavailable")
}

func (failingVolumeTags) VolumeIDs(context.Context, string) ([]string, error) {
	return nil, errors.New("volume store unavailable")
}

func TestDescribeTags_PatternThatCannotMatchAVolumeSkipsVolumeReads(t *testing.T) {
	svc, _ := volumeTagsService(t)
	svc.SetVolumeTagReader(failingVolumeTags{})

	rows := describeRows(t, svc, filter("resource-id", "i-*"))
	assert.Equal(t, []row{{"i-test1", "instance", "Stale", "index"}}, rows)
}

func TestDescribeTags_PatternThatCanMatchAVolumeListsVolumes(t *testing.T) {
	for _, pattern := range []string{"*", "v*", "vol-?aa", "*aaa"} {
		svc, vols := volumeTagsService(t)
		describeRows(t, svc, filter("resource-id", pattern))
		assert.Equal(t, [][]string{nil}, vols.calls, "pattern %q", pattern)
	}
}

// unlistableKV fails any listing of the tag bucket.
type unlistableKV struct{ jetstream.KeyValue }

func (unlistableKV) Keys(context.Context, ...jetstream.WatchOpt) ([]string, error) {
	return nil, errors.New("tag bucket unavailable")
}

func TestDescribeTags_ExactVolumeIDsDoNotListTheTagStore(t *testing.T) {
	svc, _ := volumeTagsService(t)
	svc.kv = unlistableKV{svc.kv}

	rows := describeRows(t, svc, filter("resource-id", "vol-bbb"))
	assert.ElementsMatch(t, []row{
		{"vol-bbb", "volume", "Name", "root"},
		{"vol-bbb", "volume", "Team", "storage"},
	}, rows)
}

// describePages walks DescribeTags by MaxResults and returns each page's rows.
func describePages(t *testing.T, svc *TagsServiceImpl, maxResults int64, filters ...*ec2.Filter) [][]row {
	t.Helper()
	input := &ec2.DescribeTagsInput{Filters: filters, MaxResults: aws.Int64(maxResults)}
	var pages [][]row
	for range 100 {
		out, err := svc.DescribeTags(t.Context(), input, testAccountID)
		require.NoError(t, err)
		var rows []row
		for _, tag := range out.Tags {
			rows = append(rows, row{aws.StringValue(tag.ResourceId), aws.StringValue(tag.ResourceType), aws.StringValue(tag.Key), aws.StringValue(tag.Value)})
		}
		require.LessOrEqual(t, len(rows), int(maxResults))
		pages = append(pages, rows)
		if out.NextToken == nil {
			return pages
		}
		input.NextToken = out.NextToken
	}
	t.Fatal("DescribeTags did not finish paging")
	return nil
}

func TestDescribeTags_PagesResumeInsideAResourceAndNeverListVolumeRecords(t *testing.T) {
	svc, vols := volumeTagsService(t)
	seven := make([]*ec2.Tag, 0, 7)
	for i := range 7 {
		seven = append(seven, &ec2.Tag{Key: aws.String(fmt.Sprintf("k%d", i)), Value: aws.String("v")})
	}
	_, err := svc.CreateTags(t.Context(), &ec2.CreateTagsInput{Resources: aws.StringSlice([]string{"sg-1"}), Tags: seven}, testAccountID)
	require.NoError(t, err)

	want := describeRows(t, svc)
	vols.calls = nil
	pages := describePages(t, svc, 5)
	var all []row
	for _, p := range pages {
		all = append(all, p...)
	}
	assert.Equal(t, want, all, "the pages return every row once, in order")
	assert.Len(t, pages[0], 5)
	assert.Equal(t, row{"sg-1", "security-group", "k3", "v"}, pages[0][4], "the first page stops inside sg-1")
	assert.Equal(t, row{"sg-1", "security-group", "k4", "v"}, pages[1][0], "the next page resumes at its next key")
	assert.NotContains(t, vols.calls, []string(nil), "a paged request reads volume records by ID only")
}

func TestDescribeTags_PageReadsAtMostMaxResultsVolumeRecords(t *testing.T) {
	svc, vols := volumeTagsService(t)
	for i := range 12 {
		vols.tags[fmt.Sprintf("vol-%03d", i)] = map[string]string{"Name": "x"}
	}

	pages := describePages(t, svc, 5, filter("key", "Name"))
	var ids []string
	for _, p := range pages {
		for _, r := range p {
			ids = append(ids, r.id)
		}
	}
	assert.Len(t, ids, 14, "every Name row of the 14 volumes")
	for _, call := range vols.calls {
		assert.LessOrEqual(t, len(call), 5, "one page reads at most MaxResults volume records")
		assert.NotNil(t, call)
	}
}

func TestDescribeTags_RefusesATokenItDidNotIssue(t *testing.T) {
	svc, _ := volumeTagsService(t)
	_, err := svc.DescribeTags(t.Context(), &ec2.DescribeTagsInput{NextToken: aws.String("garbage")}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "Value ( garbage ) for parameter NextToken is invalid. The token is invalid.")
}

func TestDescribeTags_RefusesATokenFromDescribeVolumes(t *testing.T) {
	svc, _ := volumeTagsService(t)
	token := paging.EncodeToken("DescribeVolumes", "vol-1")
	_, err := svc.DescribeTags(t.Context(), &ec2.DescribeTagsInput{NextToken: aws.String(token)}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "Value ( "+token+" ) for parameter NextToken is invalid. The token is invalid.")
}
