package awsgw

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2tags "github.com/mulgadc/spinifex/spinifex/domains/ec2/tags"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/domains/tagging"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

// The TestCurrentBehaviour_Tagging_GetResources tests pin today's Resource
// Groups Tagging API outcomes through the aggregator AWSGW wires. They run the
// real EC2 tag service and Parameter Store on an embedded JetStream. EC2
// uses only the central tag index, without the daemon's record mirrors.

const (
	authzAccountID = "123456789012"
	authzRegion    = "ap-southeast-2"
)

// newTaggingCBAggregator returns the gateway's GetResources wiring and the
// EC2 tag client and Parameter Store that supply its resources.
func newTaggingCBAggregator(t *testing.T) (*tagging.Aggregator, ec2tags.TagsService, *ssm.Store) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := ec2tags.GetOrCreateTagsBucket(t.Context(), js)
	require.NoError(t, err)
	svc := ec2tags.NewTagsServiceImplWithStore(&config.Config{}, nil, kv)

	serve := func(subject string, fn func(*nats.Msg)) {
		sub, err := nc.Subscribe(subject, fn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	serve("ec2.CreateTags", func(msg *nats.Msg) {
		natsmsg.ServeNATSRequestCtx(msg, func(ctx context.Context, in *ec2.CreateTagsInput) (*ec2.CreateTagsOutput, error) {
			return svc.CreateTags(ctx, in, natsmsg.AccountIDFromMsg(msg))
		})
	})
	serve("ec2.DeleteTags", func(msg *nats.Msg) {
		natsmsg.ServeNATSRequestCtx(msg, func(ctx context.Context, in *ec2.DeleteTagsInput) (*ec2.DeleteTagsOutput, error) {
			return svc.DeleteTags(ctx, in, natsmsg.AccountIDFromMsg(msg))
		})
	})
	serve("ec2.DescribeTags", func(msg *nats.Msg) {
		natsmsg.ServeNATSRequestCtx(msg, func(ctx context.Context, in *ec2.DescribeTagsInput) (*ec2.DescribeTagsOutput, error) {
			return svc.DescribeTags(ctx, in, natsmsg.AccountIDFromMsg(msg))
		})
	})

	// Explicit ARN lookups walk all resource owners, including ELBv2.
	for _, subject := range []string{"elbv2.DescribeLoadBalancers", "elbv2.DescribeTargetGroups"} {
		serve(subject, func(msg *nats.Msg) {
			natsmsg.ServeNATSRequestCtx(msg, func(context.Context, *map[string]any) (*struct{}, error) {
				return &struct{}{}, nil
			})
		})
	}
	parameters, err := ssm.Open(t.Context(), js, make([]byte, 32))
	require.NoError(t, err)
	return NewTaggingAggregator(nc, authzRegion, parameters), ec2tags.NewNATSTagsService(nc), parameters
}

// createTags writes tags over the ec2.CreateTags subject the gateway's EC2
// CreateTags dispatch uses.
func createTags(t *testing.T, tags ec2tags.TagsService, resources []string, kv map[string]string) {
	t.Helper()
	in := &ec2.CreateTagsInput{Resources: aws.StringSlice(resources)}
	for k, v := range kv {
		in.Tags = append(in.Tags, &ec2.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := tags.CreateTags(t.Context(), in, authzAccountID)
	require.NoError(t, err)
}

// deleteAllTags sends DeleteTags with no Tag list, which clears every tag.
func deleteAllTags(t *testing.T, tags ec2tags.TagsService, resource string) {
	t.Helper()
	_, err := tags.DeleteTags(t.Context(), &ec2.DeleteTagsInput{Resources: aws.StringSlice([]string{resource})}, authzAccountID)
	require.NoError(t, err)
}

type getResourcesPage struct {
	ResourceTagMappingList []struct {
		ResourceARN string `json:"ResourceARN"`
		Tags        []struct {
			Key   string `json:"Key"`
			Value string `json:"Value"`
		} `json:"Tags"`
	} `json:"ResourceTagMappingList"`
	PaginationToken string `json:"PaginationToken"`
}

// getResources runs GetResources for the test account and decodes the body the
// gateway would write for it.
func getResources(t *testing.T, agg *tagging.Aggregator, body string) (getResourcesPage, error) {
	t.Helper()
	out, err := agg.GetResources(t.Context(), authzAccountID, []byte(body))
	if err != nil {
		return getResourcesPage{}, err
	}
	w := httptest.NewRecorder()
	envelope.WriteJSONResult(w, out)
	var page getResourcesPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	return page, nil
}

func pageARNs(p getResourcesPage) []string {
	out := make([]string, 0, len(p.ResourceTagMappingList))
	for _, m := range p.ResourceTagMappingList {
		out = append(out, m.ResourceARN)
	}
	return out
}

// Observed with AWS GetResources in ap-southeast-2. Even an explicit ARN
// misses a never-tagged parameter. After the last tag is removed the same
// lookup returns the ARN with an empty Tags array.
func TestGetResourcesSSMTagLifecycle(t *testing.T) {
	t.Parallel()
	agg, _, store := newTaggingCBAggregator(t)
	ctx := t.Context()
	const name = "/spinifex-test/tagging"
	const arn = "arn:aws:ssm:" + authzRegion + ":" + authzAccountID + ":parameter" + name
	const byType = `{"ResourceTypeFilters":["ssm:parameter"]}`
	const byARN = `{"ResourceARNList":["` + arn + `"]}`
	read := func(body string) getResourcesPage {
		t.Helper()
		page, err := getResources(t, agg, body)
		require.NoError(t, err)
		require.NotNil(t, page.ResourceTagMappingList, body)
		return page
	}
	put := ssm.PutRequest{Account: authzAccountID, Region: authzRegion, Name: name, Type: "String", Value: "test"}
	_, err := store.Put(ctx, put)
	require.NoError(t, err)
	for _, body := range []string{byType, byARN} {
		assert.Empty(t, read(body).ResourceTagMappingList)
	}

	tags := []ssm.Tag{{Key: "Project", Value: "spinifex"}, {Key: "Environment", Value: "dev"}}
	require.NoError(t, store.AddTags(ctx, authzAccountID, authzRegion, name, tags))
	for _, body := range []string{
		byType, `{"ResourceTypeFilters":["ssm"]}`, byARN, `{}`,
		`{"ResourceTypeFilters":["ssm:parameter"],"TagFilters":[{"Key":"Environment","Values":["dev"]}]}`,
	} {
		page := read(body)
		require.Equal(t, []string{arn}, pageARNs(page), body)
		got := make(map[string]string)
		for _, tag := range page.ResourceTagMappingList[0].Tags {
			got[tag.Key] = tag.Value
		}
		assert.Equal(t, map[string]string{"Environment": "dev", "Project": "spinifex"}, got, body)
	}
	assert.Empty(t, read(`{"ResourceTypeFilters":["ssm:parameter"],"TagFilters":[{"Key":"Environment","Values":["prod"]}]}`).ResourceTagMappingList)

	require.NoError(t, store.RemoveTags(ctx, authzAccountID, authzRegion, name, []string{"Project", "Environment"}))
	for _, body := range []string{byType, byARN} {
		page := read(body)
		require.Equal(t, []string{arn}, pageARNs(page), body)
		assert.NotNil(t, page.ResourceTagMappingList[0].Tags)
		assert.Empty(t, page.ResourceTagMappingList[0].Tags)
	}
	require.NoError(t, store.Delete(ctx, authzAccountID, authzRegion, name))
	_, err = store.Put(ctx, put)
	require.NoError(t, err)
	assert.Empty(t, read(byARN).ResourceTagMappingList)
}

// With one resource per page, the first token switches from EC2 to SSM.
// The second resumes within SSM at the next parameter name.
func TestGetResourcesPagesFromEC2IntoSSM(t *testing.T) {
	t.Parallel()
	agg, ec2Tags, store := newTaggingCBAggregator(t)
	createTags(t, ec2Tags, []string{"vol-00000000000000000"}, map[string]string{"env": "dev"})
	for _, name := range []string{"root", "/app/db"} {
		_, err := store.Put(t.Context(), ssm.PutRequest{
			Account: authzAccountID, Region: authzRegion, Name: name, Type: "SecureString",
			Value: "test", Tags: []ssm.Tag{{Key: "env", Value: "dev"}},
		})
		require.NoError(t, err)
	}
	const prefix = "arn:aws:ssm:" + authzRegion + ":" + authzAccountID + ":parameter/"
	want := []string{
		"arn:aws:ec2:" + authzRegion + ":" + authzAccountID + ":volume/vol-00000000000000000",
		prefix + "app/db", prefix + "root",
	}
	token := ""
	for i, arn := range want {
		body := `{"ResourceTypeFilters":["ec2","ssm"],"ResourcesPerPage":1,"PaginationToken":"` + token + `"}`
		page, err := getResources(t, agg, body)
		require.NoError(t, err)
		require.Equal(t, []string{arn}, pageARNs(page))
		token = page.PaginationToken
		if i < len(want)-1 {
			require.NotEmpty(t, token)
		}
	}
	assert.Empty(t, token)
}

// GetResources lists whatever the central index holds: a well-formed ID naming
// no resource is reported as that resource. An ID with no recognised prefix
// never reaches the index, because CreateTags rejects it as InvalidID.
func TestCurrentBehaviour_Tagging_GetResourcesListsUnresolvedEC2IDs(t *testing.T) {
	t.Parallel()
	agg, tags, _ := newTaggingCBAggregator(t)

	_, err := tags.CreateTags(t.Context(), &ec2.CreateTagsInput{
		Resources: aws.StringSlice([]string{"not-a-real-id"}),
		Tags:      []*ec2.Tag{{Key: aws.String("env"), Value: aws.String("prod")}},
	}, authzAccountID)
	require.EqualError(t, err, awserrors.ErrorInvalidID)
	createTags(t, tags, []string{"vol-00000000000000000"}, map[string]string{"env": "prod"})

	page, err := getResources(t, agg, `{"ResourceTypeFilters":["ec2"]}`)
	require.NoError(t, err)
	prefix := "arn:aws:ec2:" + authzRegion + ":" + authzAccountID + ":"
	assert.ElementsMatch(t, []string{
		prefix + "volume/vol-00000000000000000",
	}, pageARNs(page))
}

// DeleteTags with no Tag list clears every tag, and the resource then drops
// out of GetResources even though it was tagged before.
func TestCurrentBehaviour_Tagging_GetResourcesOmitsResourceWhoseTagsWereAllRemoved(t *testing.T) {
	t.Parallel()
	agg, tags, _ := newTaggingCBAggregator(t)
	const sg = "sg-0a1b2c3d4e5f60718"

	createTags(t, tags, []string{sg}, map[string]string{"env": "prod"})
	page, err := getResources(t, agg, `{"ResourceTypeFilters":["ec2"]}`)
	require.NoError(t, err)
	require.Len(t, page.ResourceTagMappingList, 1)

	deleteAllTags(t, tags, sg)
	page, err = getResources(t, agg, `{"ResourceTypeFilters":["ec2"]}`)
	require.NoError(t, err)
	assert.Empty(t, page.ResourceTagMappingList)
}

// The pagination token resumes at the next resource ID, not at an offset. A
// resource tagged between two page reads that sorts ahead of the token is not
// returned, and the second page does not repeat the first.
func TestCurrentBehaviour_Tagging_GetResourcesTokenResumesByResourceAfterInterleavedWrite(t *testing.T) {
	t.Parallel()
	agg, tags, _ := newTaggingCBAggregator(t)

	createTags(t, tags, []string{"sg-0000000000000000b", "sg-0000000000000000c"}, map[string]string{"env": "prod"})

	first, err := getResources(t, agg, `{"ResourceTypeFilters":["ec2"],"ResourcesPerPage":1}`)
	require.NoError(t, err)
	require.Len(t, first.ResourceTagMappingList, 1)
	require.NotEmpty(t, first.PaginationToken)

	createTags(t, tags, []string{"sg-0000000000000000a"}, map[string]string{"env": "prod"})

	second, err := getResources(t, agg, `{"ResourceTypeFilters":["ec2"],"ResourcesPerPage":1,"PaginationToken":"`+first.PaginationToken+`"}`)
	require.NoError(t, err)
	prefix := "arn:aws:ec2:" + authzRegion + ":" + authzAccountID + ":security-group/"
	assert.Equal(t, []string{prefix + "sg-0000000000000000b"}, pageARNs(first))
	assert.Equal(t, []string{prefix + "sg-0000000000000000c"}, pageARNs(second))
	assert.Empty(t, second.PaginationToken)
}

// A token GetResources did not issue, and a page size outside 1 to 100, are
// both refused with InvalidParameterException, as AWS does.
func TestCurrentBehaviour_Tagging_GetResourcesPaginationValidation(t *testing.T) {
	t.Parallel()
	agg, tags, _ := newTaggingCBAggregator(t)
	createTags(t, tags, []string{"sg-0000000000000000a"}, map[string]string{"env": "prod"})

	for _, body := range []string{
		`{"PaginationToken":"not-a-token","ResourceTypeFilters":["ec2"]}`,
		`{"ResourcesPerPage":500,"ResourceTypeFilters":["ec2"]}`,
		`{"ResourcesPerPage":0,"ResourceTypeFilters":["ec2"]}`,
		`{"ResourcesPerPage":9223372036854775807,"PaginationToken":"1","ResourceTypeFilters":["ec2"]}`,
		`{"PaginationToken":"1","ResourceTypeFilters":["ec2"]}`,
	} {
		_, err := getResources(t, agg, body)
		code, ok := awserrors.ResolveErrorCode(err)
		require.True(t, ok, "%s: error %v carries no AWS code", body, err)
		assert.Equal(t, "InvalidParameterException", code, body)
	}

	page, err := getResources(t, agg, `{"ResourcesPerPage":100,"ResourceTypeFilters":["ec2"]}`)
	require.NoError(t, err)
	assert.Len(t, page.ResourceTagMappingList, 1)
}

func TestCurrentBehaviour_Tagging_GetResourcesSkipsUnsupportedTypes(t *testing.T) {
	t.Parallel()
	agg, tags, _ := newTaggingCBAggregator(t)
	createTags(t, tags, []string{"sg-0000000000000000a"}, map[string]string{"env": "prod"})

	for _, filter := range []string{"rds", "ecs:cluster", "eks:cluster", "ecr:repository", "acm:certificate", "iam:role", "elasticloadbalancing:listener", "ssm:document"} {
		t.Run(filter, func(t *testing.T) {
			t.Parallel()
			page, err := getResources(t, agg, `{"ResourceTypeFilters":["`+filter+`"]}`)
			require.NoError(t, err)
			assert.Empty(t, page.ResourceTagMappingList)
		})
	}
}
