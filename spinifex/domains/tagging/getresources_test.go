//test:in-package — filterByTags, paginate and tagMapToRGT are unexported
// helpers of the aggregator and are tested directly.

package tagging

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	rgt "github.com/aws/aws-sdk-go/service/resourcegroupstaggingapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

const testAccountID = "123456789012"

// fakeLister returns canned resources so GetResources can be exercised without
// a NATS backend.
type fakeLister struct {
	out       []TaggedResource
	err       error
	gotFilter map[string]bool
}

var _ TaggedLister = (*fakeLister)(nil)

func (f *fakeLister) ListTagged(_ context.Context, _ string, typeFilters map[string]bool) ([]TaggedResource, error) {
	f.gotFilter = typeFilters
	return f.out, f.err
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func mapping(arn string, kv ...string) *rgt.ResourceTagMapping {
	var tags []*rgt.Tag
	for i := 0; i+1 < len(kv); i += 2 {
		tags = append(tags, &rgt.Tag{Key: aws.String(kv[i]), Value: aws.String(kv[i+1])})
	}
	return &rgt.ResourceTagMapping{ResourceARN: aws.String(arn), Tags: tags}
}

func tagFilter(key string, values ...string) *rgt.TagFilter {
	return &rgt.TagFilter{Key: aws.String(key), Values: aws.StringSlice(values)}
}

func TestFilterByTags(t *testing.T) {
	in := []*rgt.ResourceTagMapping{
		mapping("arn:a", "elbv2.k8s.aws/cluster", "prod", "env", "live"),
		mapping("arn:b", "elbv2.k8s.aws/cluster", "dev"),
		mapping("arn:c", "env", "live"),
	}

	// No filters: passthrough.
	assert.Len(t, filterByTags(in, nil), 3)

	// Key-only filter: any value for the key.
	got := filterByTags(in, []*rgt.TagFilter{tagFilter("elbv2.k8s.aws/cluster")})
	require.Len(t, got, 2)

	// Key+value filter: exact value match (OR over values).
	got = filterByTags(in, []*rgt.TagFilter{tagFilter("elbv2.k8s.aws/cluster", "prod", "staging")})
	require.Len(t, got, 1)
	assert.Equal(t, "arn:a", aws.StringValue(got[0].ResourceARN))

	// AND across filters.
	got = filterByTags(in, []*rgt.TagFilter{
		tagFilter("elbv2.k8s.aws/cluster", "prod"),
		tagFilter("env", "live"),
	})
	require.Len(t, got, 1)
	assert.Equal(t, "arn:a", aws.StringValue(got[0].ResourceARN))

	// Filter on a key no resource has: empty result.
	assert.Empty(t, filterByTags(in, []*rgt.TagFilter{tagFilter("missing")}))
}

func TestPaginate(t *testing.T) {
	all := []*rgt.ResourceTagMapping{
		mapping("arn:0"), mapping("arn:1"), mapping("arn:2"), mapping("arn:3"), mapping("arn:4"),
	}

	// Default page size returns everything in one page.
	page, next, err := paginate(all, nil, nil)
	require.NoError(t, err)
	assert.Len(t, page, 5)
	assert.Empty(t, next)

	// The page-size bounds themselves are accepted.
	page, next, err = paginate(all, nil, aws.Int64(1))
	require.NoError(t, err)
	assert.Len(t, page, 1)
	assert.NotEmpty(t, next)

	page, next, err = paginate(all, nil, aws.Int64(100))
	require.NoError(t, err)
	assert.Len(t, page, 5)
	assert.Empty(t, next)
}

// A token resumes at the first ARN not below the one it names, so deleting a
// resource between pages neither skips nor repeats a result.
func TestPaginate_WalkSurvivesDeletionBetweenPages(t *testing.T) {
	all := []*rgt.ResourceTagMapping{
		mapping("arn:4"), mapping("arn:0"), mapping("arn:3"), mapping("arn:1"), mapping("arn:2"),
	}

	page, next, err := paginate(all, nil, aws.Int64(2))
	require.NoError(t, err)
	assert.Equal(t, []string{"arn:0", "arn:1"}, arnsOf(page))
	require.NotEmpty(t, next)

	// arn:1 (already returned) and arn:2 (the next page's first item) go away.
	remaining := []*rgt.ResourceTagMapping{mapping("arn:4"), mapping("arn:0"), mapping("arn:3")}
	page, next, err = paginate(remaining, aws.String(next), aws.Int64(2))
	require.NoError(t, err)
	assert.Equal(t, []string{"arn:3", "arn:4"}, arnsOf(page))
	assert.Empty(t, next)
}

func arnsOf(mappings []*rgt.ResourceTagMapping) []string {
	out := make([]string, 0, len(mappings))
	for _, m := range mappings {
		out = append(out, aws.StringValue(m.ResourceARN))
	}
	return out
}

// AWS accepts ResourcesPerPage of 1 to 100 and reports out-of-range or
// malformed pagination input as InvalidParameterException.
func TestPaginate_RejectsInvalidInputAsInvalidParameterException(t *testing.T) {
	all := []*rgt.ResourceTagMapping{mapping("arn:0"), mapping("arn:1")}

	cases := map[string]struct {
		token   *string
		perPage *int64
	}{
		"zero page size":             {perPage: aws.Int64(0)},
		"negative page size":         {perPage: aws.Int64(-1)},
		"page size above 100":        {perPage: aws.Int64(101)},
		"max int64 page with offset": {token: aws.String("1"), perPage: aws.Int64(math.MaxInt64)},
		"non-numeric token":          {token: aws.String("not-a-number")},
		"negative token":             {token: aws.String("-1")},
		"forged offset token":        {token: aws.String("999999")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := paginate(all, tc.token, tc.perPage)
			code, ok := awserrors.ResolveErrorCode(err)
			require.True(t, ok, "error %v carries no AWS code", err)
			assert.Equal(t, "InvalidParameterException", code)
		})
	}
}
func TestGetResources_MergesFiltersSortsPaginates(t *testing.T) {
	elbv2 := &fakeLister{out: []TaggedResource{
		{ARN: "arn:elb:c", Tags: map[string]string{"elbv2.k8s.aws/cluster": "prod"}},
		{ARN: "arn:elb:a", Tags: map[string]string{"elbv2.k8s.aws/cluster": "dev"}},
	}}
	ec2 := &fakeLister{out: []TaggedResource{
		{ARN: "arn:ec2:b", Tags: map[string]string{"elbv2.k8s.aws/cluster": "prod"}},
	}}
	agg := NewAggregator(elbv2, ec2)

	// Tag-filter to prod + page size 1: two matches (arn:ec2:b, arn:elb:c),
	// ARN-sorted, first page returns arn:ec2:b with a next token.
	body := mustJSON(t, rgt.GetResourcesInput{
		TagFilters:       []*rgt.TagFilter{tagFilter("elbv2.k8s.aws/cluster", "prod")},
		ResourcesPerPage: aws.Int64(1),
	})
	out, err := agg.GetResources(context.Background(), testAccountID, body)
	require.NoError(t, err)
	res, ok := out.(*rgt.GetResourcesOutput)
	require.True(t, ok)
	require.Len(t, res.ResourceTagMappingList, 1)
	assert.Equal(t, "arn:ec2:b", aws.StringValue(res.ResourceTagMappingList[0].ResourceARN))
	token := aws.StringValue(res.PaginationToken)
	require.NotEmpty(t, token)

	// Follow the token: last page, arn:elb:c, empty token.
	body = mustJSON(t, rgt.GetResourcesInput{
		TagFilters:       []*rgt.TagFilter{tagFilter("elbv2.k8s.aws/cluster", "prod")},
		ResourcesPerPage: aws.Int64(1),
		PaginationToken:  aws.String(token),
	})
	out, err = agg.GetResources(context.Background(), testAccountID, body)
	require.NoError(t, err)
	res, ok = out.(*rgt.GetResourcesOutput)
	require.True(t, ok)
	require.Len(t, res.ResourceTagMappingList, 1)
	assert.Equal(t, "arn:elb:c", aws.StringValue(res.ResourceTagMappingList[0].ResourceARN))
	assert.Empty(t, aws.StringValue(res.PaginationToken))
}

func TestGetResources_ResourceARNListNarrowsResult(t *testing.T) {
	agg := NewAggregator(&fakeLister{out: []TaggedResource{
		{ARN: "arn:a", Tags: map[string]string{"k": "1"}},
		{ARN: "arn:b", Tags: map[string]string{"k": "2"}},
		{ARN: "arn:c", Tags: map[string]string{"k": "3"}},
	}})
	body := mustJSON(t, rgt.GetResourcesInput{
		ResourceARNList: aws.StringSlice([]string{"arn:c", "arn:a", "arn:missing", strings.Repeat("a", maxResourceARNLength)}),
	})
	out, err := agg.GetResources(context.Background(), testAccountID, body)
	require.NoError(t, err)
	res, ok := out.(*rgt.GetResourcesOutput)
	require.True(t, ok)
	assert.Equal(t, []string{"arn:a", "arn:c"}, arnsOf(res.ResourceTagMappingList))
	assert.Empty(t, aws.StringValue(res.PaginationToken))
}

// AWS refuses ResourceARNList with a filter or a pagination parameter, outside
// 1-100 entries, or with an entry outside 1-1011 characters, as InvalidParameterException.
func TestGetResources_ResourceARNListRefusedCombinations(t *testing.T) {
	arns := aws.StringSlice([]string{"arn:a"})
	tooMany := make([]*string, maxResourceARNs+1)
	for i := range tooMany {
		tooMany[i] = aws.String("arn:x")
	}
	cases := map[string]rgt.GetResourcesInput{
		"with TagFilters":          {ResourceARNList: arns, TagFilters: []*rgt.TagFilter{tagFilter("k")}},
		"with ResourceTypeFilters": {ResourceARNList: arns, ResourceTypeFilters: aws.StringSlice([]string{"ec2"})},
		"with ResourcesPerPage":    {ResourceARNList: arns, ResourcesPerPage: aws.Int64(10)},
		"with TagsPerPage":         {ResourceARNList: arns, TagsPerPage: aws.Int64(100)},
		"with PaginationToken":     {ResourceARNList: arns, PaginationToken: aws.String(paging.EncodeToken("arn:a"))},
		"empty list":               {ResourceARNList: []*string{}},
		"above 100 ARNs":           {ResourceARNList: tooMany},
		"empty ARN":                {ResourceARNList: aws.StringSlice([]string{"arn:a", ""})},
		"null ARN":                 {ResourceARNList: []*string{nil}},
		"ARN above 1011 chars":     {ResourceARNList: aws.StringSlice([]string{strings.Repeat("a", maxResourceARNLength+1)})},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewAggregator(&fakeLister{}).GetResources(context.Background(), testAccountID, mustJSON(t, in))
			code, ok := awserrors.ResolveErrorCode(err)
			require.True(t, ok, "error %v carries no AWS code", err)
			assert.Equal(t, "InvalidParameterException", code)
		})
	}
}

func TestGetResources_ResourceTypeFiltersLowercasedAndPassed(t *testing.T) {
	lister := &fakeLister{}
	body := mustJSON(t, rgt.GetResourcesInput{
		ResourceTypeFilters: aws.StringSlice([]string{"ElasticLoadBalancing:LoadBalancer"}),
	})
	_, err := NewAggregator(lister).GetResources(context.Background(), testAccountID, body)
	require.NoError(t, err)
	assert.True(t, lister.gotFilter["elasticloadbalancing:loadbalancer"])
}

func TestGetResources_ListerErrorPropagates(t *testing.T) {
	agg := NewAggregator(&fakeLister{err: assert.AnError}, &fakeLister{})
	_, err := agg.GetResources(context.Background(), testAccountID, []byte("{}"))
	require.ErrorIs(t, err, assert.AnError)
}

func TestGetResources_InvalidBody(t *testing.T) {
	_, err := NewAggregator(&fakeLister{}).GetResources(context.Background(), testAccountID, []byte("not-json"))
	require.Error(t, err)
}

func TestTagMapToRGT_SortedDeterministic(t *testing.T) {
	out := tagMapToRGT(map[string]string{"b": "2", "a": "1", "c": "3"})
	require.Len(t, out, 3)
	assert.Equal(t, "a", aws.StringValue(out[0].Key))
	assert.Equal(t, "b", aws.StringValue(out[1].Key))
	assert.Equal(t, "c", aws.StringValue(out[2].Key))
}
