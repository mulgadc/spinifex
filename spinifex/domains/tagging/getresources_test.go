//test:in-package — filterByTags and tagMapToRGT are unexported
// helpers of the aggregator and are tested directly.

package tagging

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	rgt "github.com/aws/aws-sdk-go/service/resourcegroupstaggingapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

const testAccountID = "123456789012"

// fakeLister pages canned resources by an index token so GetResources can be
// exercised without a NATS backend. read counts the resources it returned.
type fakeLister struct {
	out       []TaggedResource
	err       error
	gotFilter map[string]bool
	read      int
}

var _ TaggedLister = (*fakeLister)(nil)

func (f *fakeLister) ListTagged(_ context.Context, _ string, typeFilters map[string]bool, page ListPage) ([]TaggedResource, string, error) {
	f.gotFilter = typeFilters
	if f.err != nil {
		return nil, "", f.err
	}
	start := 0
	if page.Token != "" {
		start, _ = strconv.Atoi(page.Token)
	}
	end := min(start+page.Limit, len(f.out))
	f.read += end - start
	if end == len(f.out) {
		return f.out[start:end], "", nil
	}
	return f.out[start:end], strconv.Itoa(end), nil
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

func getPage(t *testing.T, agg *Aggregator, input rgt.GetResourcesInput) *rgt.GetResourcesOutput {
	t.Helper()
	out, err := agg.GetResources(context.Background(), testAccountID, mustJSON(t, input))
	require.NoError(t, err)
	res, ok := out.(*rgt.GetResourcesOutput)
	require.True(t, ok)
	return res
}

func pageARNs(res *rgt.GetResourcesOutput) []string {
	var arns []string
	for _, m := range res.ResourceTagMappingList {
		arns = append(arns, aws.StringValue(m.ResourceARN))
	}
	return arns
}

// Each page asks the listers for at most ResourcesPerPage resources, so a
// walk reads every resource once rather than once per page.
func TestGetResources_PagesWithoutRereadingTheListers(t *testing.T) {
	elbv2 := &fakeLister{out: []TaggedResource{{ARN: "arn:elb:a"}, {ARN: "arn:elb:b"}, {ARN: "arn:elb:c"}}}
	ec2 := &fakeLister{out: []TaggedResource{{ARN: "arn:ec2:a"}, {ARN: "arn:ec2:b"}}}
	agg := NewAggregator(elbv2, ec2)

	input := rgt.GetResourcesInput{ResourcesPerPage: aws.Int64(2)}
	var pages [][]string
	for range 10 {
		res := getPage(t, agg, input)
		pages = append(pages, pageARNs(res))
		if aws.StringValue(res.PaginationToken) == "" {
			break
		}
		input.PaginationToken = res.PaginationToken
	}
	assert.Equal(t, [][]string{{"arn:elb:a", "arn:elb:b"}, {"arn:elb:c", "arn:ec2:a"}, {"arn:ec2:b"}}, pages)
	assert.Equal(t, 3, elbv2.read, "each ELBv2 resource is read once")
	assert.Equal(t, 2, ec2.read, "each EC2 resource is read once")
}

// The tag filters apply to the page the listers returned, so a page can be
// short while the token says more remain.
func TestGetResources_TagFiltersApplyToEachPage(t *testing.T) {
	ec2 := &fakeLister{out: []TaggedResource{
		{ARN: "arn:ec2:a", Tags: map[string]string{"env": "dev"}},
		{ARN: "arn:ec2:b", Tags: map[string]string{"env": "prod"}},
		{ARN: "arn:ec2:c", Tags: map[string]string{"env": "prod"}},
	}}
	agg := NewAggregator(ec2)
	input := rgt.GetResourcesInput{TagFilters: []*rgt.TagFilter{tagFilter("env", "prod")}, ResourcesPerPage: aws.Int64(2)}

	first := getPage(t, agg, input)
	assert.Equal(t, []string{"arn:ec2:b"}, pageARNs(first))
	require.NotEmpty(t, aws.StringValue(first.PaginationToken))

	input.PaginationToken = first.PaginationToken
	last := getPage(t, agg, input)
	assert.Equal(t, []string{"arn:ec2:c"}, pageARNs(last))
	assert.Empty(t, aws.StringValue(last.PaginationToken))
}

// AWS accepts ResourcesPerPage of 1 to 100 and reports out-of-range or
// malformed pagination input as InvalidParameterException.
func TestGetResources_RejectsInvalidPagingAsInvalidParameterException(t *testing.T) {
	agg := NewAggregator(&fakeLister{}, &fakeLister{})
	cases := map[string]rgt.GetResourcesInput{
		"zero page size":          {ResourcesPerPage: aws.Int64(0)},
		"negative page size":      {ResourcesPerPage: aws.Int64(-1)},
		"page size above 100":     {ResourcesPerPage: aws.Int64(101)},
		"max int64 page size":     {ResourcesPerPage: aws.Int64(math.MaxInt64)},
		"token it did not issue":  {PaginationToken: aws.String("1")},
		"lister past the last":    {PaginationToken: aws.String(paging.EncodeToken("2:"))},
		"lister index not number": {PaginationToken: aws.String(paging.EncodeToken("x:"))},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := agg.GetResources(context.Background(), testAccountID, mustJSON(t, input))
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
