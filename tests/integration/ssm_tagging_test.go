//go:build integration

package integration

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	rgt "github.com/aws/aws-sdk-go/service/resourcegroupstaggingapi"
	"github.com/aws/aws-sdk-go/service/ssm"
	"github.com/stretchr/testify/require"
)

// These cases replay the CLI calls made in ap-southeast-2 through the signed
// gateway. An ARN lookup also visits ELBv2, which has no resources in this test.
func startSSMTagging(t *testing.T) (*Gateway, *ssm.SSM, *rgt.ResourceGroupsTaggingAPI) {
	t.Helper()
	gw := StartGateway(t)
	daemon := StartDaemonLite(t, gw)
	StartLaunchTemplateDaemonLite(t, gw).SetCentralTagStore(daemon.Tags)
	gw.StubSubject(t, "elbv2.DescribeLoadBalancers", []byte(`{}`))
	gw.StubSubject(t, "elbv2.DescribeTargetGroups", []byte(`{}`))
	sess := gw.session(t)
	return gw, ssm.New(sess), rgt.New(sess)
}

// putTaggedParameter verifies each new parameter starts at version one and
// uses the ARN returned by GetParameter for subsequent lookups.
func putTaggedParameter(t *testing.T, gw *Gateway, c *ssm.SSM, input *ssm.PutParameterInput) string {
	t.Helper()
	put, err := c.PutParameter(input)
	require.NoError(t, err)
	require.Equal(t, int64(1), aws.Int64Value(put.Version))
	require.Equal(t, "Standard", aws.StringValue(put.Tier))
	got, err := c.GetParameter(&ssm.GetParameterInput{Name: input.Name})
	require.NoError(t, err)
	require.NotNil(t, got.Parameter)
	require.Equal(t, put.Version, got.Parameter.Version)
	require.Equal(t, input.Name, got.Parameter.Name)
	require.Equal(t, input.Type, got.Parameter.Type)
	require.Equal(t, input.Value, got.Parameter.Value)
	arn := aws.StringValue(got.Parameter.ARN)
	require.Equal(t, "arn:aws:ssm:"+testRegion+":"+gw.AccountID+":parameter"+aws.StringValue(input.Name), arn)
	return arn
}

func deleteTaggedParameter(t *testing.T, c *ssm.SSM, name string) {
	t.Helper()
	_, err := c.DeleteParameter(&ssm.DeleteParameterInput{Name: aws.String(name)})
	require.NoError(t, err)
}

func taggedResources(t *testing.T, c *rgt.ResourceGroupsTaggingAPI, in *rgt.GetResourcesInput) *rgt.GetResourcesOutput {
	t.Helper()
	out, err := c.GetResources(in)
	require.NoError(t, err)
	require.NotNil(t, out.ResourceTagMappingList)
	return out
}

func TestSSMTaggingLifecycle(t *testing.T) {
	gw, params, tags := startSSMTagging(t)
	const name = "/spinifex-test/tagging"
	arn := putTaggedParameter(t, gw, params, &ssm.PutParameterInput{
		Name: aws.String(name), Type: aws.String("String"), Tier: aws.String("Standard"),
		Value: aws.String("test"), Overwrite: aws.Bool(false),
	})
	byType := &rgt.GetResourcesInput{ResourceTypeFilters: aws.StringSlice([]string{"ssm:parameter"})}
	byARN := &rgt.GetResourcesInput{ResourceARNList: aws.StringSlice([]string{arn})}
	filter := func(value string) *rgt.GetResourcesInput {
		return &rgt.GetResourcesInput{
			ResourceTypeFilters: byType.ResourceTypeFilters,
			TagFilters:          []*rgt.TagFilter{{Key: aws.String("Environment"), Values: aws.StringSlice([]string{value})}},
		}
	}
	check := func(label string, input *rgt.GetResourcesInput, want []*rgt.Tag) {
		t.Helper()
		t.Run(label, func(t *testing.T) {
			out := taggedResources(t, tags, input)
			require.Empty(t, aws.StringValue(out.PaginationToken))
			if want == nil {
				require.Empty(t, out.ResourceTagMappingList)
				return
			}
			require.Len(t, out.ResourceTagMappingList, 1)
			item := out.ResourceTagMappingList[0]
			require.Equal(t, arn, aws.StringValue(item.ResourceARN))
			require.NotNil(t, item.Tags)
			require.ElementsMatch(t, want, item.Tags)
		})
	}

	check("never-tagged-by-type", byType, nil)
	check("never-tagged-by-ARN", byARN, nil)
	_, err := params.AddTagsToResource(&ssm.AddTagsToResourceInput{
		ResourceType: aws.String("Parameter"), ResourceId: aws.String(name),
		Tags: []*ssm.Tag{
			{Key: aws.String("Environment"), Value: aws.String("dev")},
			{Key: aws.String("Project"), Value: aws.String("spinifex")},
		},
	})
	require.NoError(t, err)
	want := []*rgt.Tag{
		{Key: aws.String("Project"), Value: aws.String("spinifex")},
		{Key: aws.String("Environment"), Value: aws.String("dev")},
	}
	check("tagged-by-type", byType, want)
	check("tagged-by-service", &rgt.GetResourcesInput{ResourceTypeFilters: aws.StringSlice([]string{"ssm"})}, want)
	check("tagged-by-ARN", byARN, want)
	check("matching-filter", filter("dev"), want)
	check("non-matching-filter", filter("prod"), nil)
	_, err = params.RemoveTagsFromResource(&ssm.RemoveTagsFromResourceInput{
		ResourceType: aws.String("Parameter"), ResourceId: aws.String(name),
		TagKeys: aws.StringSlice([]string{"Environment", "Project"}),
	})
	require.NoError(t, err)
	check("previously-tagged-by-type", byType, []*rgt.Tag{})
	check("previously-tagged-by-ARN", byARN, []*rgt.Tag{})
	deleteTaggedParameter(t, params, name)
	check("deleted-by-ARN", byARN, nil)
}

func TestSSMTaggingPaginationAndRecreation(t *testing.T) {
	gw, params, tags := startSSMTagging(t)
	const a, b = "/spinifex-test/page/a", "/spinifex-test/page/b"
	key, value := aws.String("SpinifexTagProbe"), aws.String("spinifex-pagination")
	tag := &ssm.Tag{Key: key, Value: value}
	create := func(name string, tags ...*ssm.Tag) string {
		t.Helper()
		return putTaggedParameter(t, gw, params, &ssm.PutParameterInput{
			Name: aws.String(name), Type: aws.String("String"), Tier: aws.String("Standard"),
			Value: aws.String("temporary-probe"), Tags: tags,
		})
	}
	first := create(a, tag)
	second := create(b, tag)
	client := gw.EC2Client(t)
	created, err := client.CreateLaunchTemplate(&ec2.CreateLaunchTemplateInput{
		LaunchTemplateName: value, ClientToken: value,
		LaunchTemplateData: &ec2.RequestLaunchTemplateData{InstanceType: aws.String("t3.micro")},
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("launch-template"), Tags: []*ec2.Tag{{Key: key, Value: value}},
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, created.LaunchTemplate)
	id := created.LaunchTemplate.LaunchTemplateId
	require.NotEmpty(t, aws.StringValue(id))
	template := "arn:aws:ec2:" + testRegion + ":" + gw.AccountID + ":launch-template/" + *id
	in := &rgt.GetResourcesInput{
		ResourceTypeFilters: aws.StringSlice([]string{"ec2", "ssm"}),
		TagFilters:          []*rgt.TagFilter{{Key: key, Values: []*string{value}}},
		ResourcesPerPage:    aws.Int64(100),
	}
	// AWS interleaved SSM and EC2 in the capture. Compare membership across
	// pages here. The gateway unit test checks Spinifex's stable lister order.
	want := []string{first, second, template}
	read := func() []string {
		t.Helper()
		out := taggedResources(t, tags, in)
		in.PaginationToken = out.PaginationToken
		var arns []string
		for _, item := range out.ResourceTagMappingList {
			require.Equal(t, []*rgt.Tag{{Key: key, Value: value}}, item.Tags)
			arns = append(arns, aws.StringValue(item.ResourceARN))
		}
		return arns
	}
	require.ElementsMatch(t, want, read())
	require.Empty(t, aws.StringValue(in.PaginationToken))
	in.ResourcesPerPage = aws.Int64(1)
	in.PaginationToken = nil
	var got []string
	for i := range want {
		page := read()
		require.Len(t, page, 1)
		got = append(got, page...)
		require.Equal(t, i < len(want)-1, aws.StringValue(in.PaginationToken) != "")
	}
	require.ElementsMatch(t, want, got)

	byARN := &rgt.GetResourcesInput{ResourceARNList: []*string{aws.String(first)}}
	lookup := func() []*rgt.ResourceTagMapping {
		t.Helper()
		return taggedResources(t, tags, byARN).ResourceTagMappingList
	}
	require.Equal(t, []*rgt.ResourceTagMapping{{ResourceARN: aws.String(first), Tags: []*rgt.Tag{{Key: key, Value: value}}}}, lookup())
	_, err = params.RemoveTagsFromResource(&ssm.RemoveTagsFromResourceInput{
		ResourceType: aws.String("Parameter"), ResourceId: aws.String(a), TagKeys: []*string{key},
	})
	require.NoError(t, err)
	require.Equal(t, []*rgt.ResourceTagMapping{{ResourceARN: aws.String(first), Tags: []*rgt.Tag{}}}, lookup())
	deleteTaggedParameter(t, params, a)
	require.Equal(t, first, create(a))
	for range 3 {
		require.Empty(t, lookup())
	}

	_, err = client.DeleteLaunchTemplate(&ec2.DeleteLaunchTemplateInput{LaunchTemplateId: id})
	require.NoError(t, err)
	deleteTaggedParameter(t, params, a)
	deleteTaggedParameter(t, params, b)
	in.ResourcesPerPage = aws.Int64(100)
	in.PaginationToken = nil
	require.Empty(t, read())
}
