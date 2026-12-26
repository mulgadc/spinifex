package awsgw

import (
	"context"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2tags "github.com/mulgadc/spinifex/spinifex/domains/ec2/tags"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/domains/tagging"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/nats-io/nats.go"
)

// NewTaggingAggregator wires GetResources to ELBv2, EC2 and Parameter Store.
// GetResources tokens identify each lister by its index, so new owners go last.
func NewTaggingAggregator(nc *nats.Conn, region string, parameters *ssm.Store) *tagging.Aggregator {
	return tagging.NewAggregator(newELBv2Lister(nc), newEC2IndexLister(nc, region), &ssmLister{parameters, region})
}

// ssmLister reads parameter tags directly from the gateway's Parameter Store.
// Listing a SecureString requires only its name and tags, never its value.
type ssmLister struct {
	store  *ssm.Store
	region string
}

// MatchesTypes accepts both "ssm" and "ssm:parameter" for Parameter Store.
func (*ssmLister) MatchesTypes(typeFilters map[string]bool) bool {
	return tagging.MatchesType(typeFilters, "ssm:parameter")
}

// ListTagged pages current and previously tagged parameters in ARN order.
// The resume key drops the leading slash just as FormatSSMParameter does.
func (l *ssmLister) ListTagged(ctx context.Context, accountID string, typeFilters map[string]bool, page tagging.ListPage) ([]tagging.TaggedResource, string, error) {
	if !l.MatchesTypes(typeFilters) {
		return nil, "", nil
	}
	req, err := paging.NewRequest("tagging:ssm", page.Limit, page.Token)
	if err != nil {
		return nil, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter, "PaginationToken is not valid")
	}
	params, err := l.store.ListTaggedParameters(ctx, accountID, l.region)
	if err != nil {
		return nil, "", err
	}
	params, next := paging.Page(params, func(p ssm.ParameterTags) string {
		return strings.TrimPrefix(p.Name, "/")
	}, req)
	out := make([]tagging.TaggedResource, 0, len(params))
	for _, p := range params {
		out = append(out, tagging.TaggedResource{ARN: arn.FormatSSMParameter(l.region, accountID, p.Name), Tags: p.Tags})
	}
	return out, next, nil
}

// elbv2DescribeTagsBatchSize is the AWS ceiling on ARNs per ELBv2 DescribeTags call.
const elbv2DescribeTagsBatchSize = 20

// ec2IndexLister lists EC2 resources from the central tag index over the
// ec2.DescribeTags subject, building each ARN in the gateway's region.
type ec2IndexLister struct {
	svc    ec2tags.TagsService
	region string
}

var _ tagging.TaggedLister = (*ec2IndexLister)(nil)

func newEC2IndexLister(nc *nats.Conn, region string) *ec2IndexLister {
	return &ec2IndexLister{svc: ec2tags.NewNATSTagsService(nc), region: region}
}

// MatchesTypes uses the same filter rules as the DescribeTags request so a
// page can resume at EC2 without querying the tag index ahead of time.
func (*ec2IndexLister) MatchesTypes(typeFilters map[string]bool) bool {
	_, admits := ec2ResourceTypeFilters(typeFilters)
	return admits
}

// ec2PageRows is the DescribeTags MaxResults one GetResources page asks for:
// rows for limit+1 resources of 50 tags, never fewer than two such resources,
// and never more than DescribeTags allows.
func ec2PageRows(limit int) int {
	return min(1000, max(100, (limit+1)*50))
}

// ListTagged reads one DescribeTags page and returns only whole resources: a
// resource the row limit may have cut short is left for the next page.
func (l *ec2IndexLister) ListTagged(ctx context.Context, accountID string, typeFilters map[string]bool, page tagging.ListPage) ([]tagging.TaggedResource, string, error) {
	filters, admits := ec2ResourceTypeFilters(typeFilters)
	if !admits {
		return nil, "", nil
	}
	rows := ec2PageRows(page.Limit)
	in := &ec2.DescribeTagsInput{Filters: filters, MaxResults: aws.Int64(int64(rows))}
	if page.Token != "" {
		in.NextToken = aws.String(page.Token)
	}
	out, err := l.svc.DescribeTags(ctx, in, accountID)
	if err != nil {
		if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorInvalidParameterValue && page.Token != "" {
			return nil, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter, "PaginationToken is not valid")
		}
		return nil, "", err
	}

	var ids []string
	for _, td := range out.Tags {
		if id := aws.StringValue(td.ResourceId); id != "" && (len(ids) == 0 || ids[len(ids)-1] != id) {
			ids = append(ids, id)
		}
	}
	next := aws.StringValue(out.NextToken)
	cut := ""
	switch {
	case len(ids) > page.Limit:
		cut = ids[page.Limit]
	case next != "" && len(out.Tags) == rows && len(ids) > 1:
		cut = ids[len(ids)-1]
	}
	tags := out.Tags
	if cut != "" {
		next = ec2tags.ResourcePageToken(cut)
		end := slices.IndexFunc(tags, func(td *ec2.TagDescription) bool { return aws.StringValue(td.ResourceId) == cut })
		tags = tags[:end]
	}
	return ec2TaggedResources(tags, l.region, accountID, typeFilters), next, nil
}

// ec2ResourceTypeFilters turns GetResources type filters into a DescribeTags
// resource-type filter, so DescribeTags reads only the stores those types need.
// It reports false when the filters admit no EC2 type at all.
func ec2ResourceTypeFilters(typeFilters map[string]bool) ([]*ec2.Filter, bool) {
	if len(typeFilters) == 0 || typeFilters["ec2"] {
		return nil, true
	}
	var types []string
	for f := range typeFilters {
		if t, ok := strings.CutPrefix(f, "ec2:"); ok {
			types = append(types, t)
		}
	}
	if len(types) == 0 {
		return nil, false
	}
	slices.Sort(types)
	return []*ec2.Filter{{Name: aws.String("resource-type"), Values: aws.StringSlice(types)}}, true
}

// ec2TaggedResources groups tag descriptions by resource ID, in the order the
// IDs first appear, and keeps those whose "ec2:<type>" passes typeFilters. The
// type comes from the first stored tag record for the ID, and an empty ID is
// skipped.
func ec2TaggedResources(tagDescriptions []*ec2.TagDescription, region, accountID string, typeFilters map[string]bool) []tagging.TaggedResource {
	type resourceTags struct {
		id       string
		fullType string
		tags     map[string]string
	}
	var order []*resourceTags
	byResource := make(map[string]*resourceTags)
	for _, td := range tagDescriptions {
		id := aws.StringValue(td.ResourceId)
		if id == "" {
			continue
		}
		rt := byResource[id]
		if rt == nil {
			rt = &resourceTags{id: id, fullType: "ec2:" + aws.StringValue(td.ResourceType), tags: map[string]string{}}
			byResource[id] = rt
			order = append(order, rt)
		}
		rt.tags[aws.StringValue(td.Key)] = aws.StringValue(td.Value)
	}

	var out []tagging.TaggedResource
	for _, rt := range order {
		if !tagging.MatchesType(typeFilters, rt.fullType) {
			continue
		}
		out = append(out, tagging.TaggedResource{ARN: ec2ARN(region, accountID, rt.fullType, rt.id), Tags: rt.tags})
	}
	return out
}

// ec2ARN builds an arn:aws:ec2 ARN for a resource. fullType is "ec2:<type>",
// read from the stored tag record rather than from the id.
func ec2ARN(region, accountID, fullType, id string) string {
	kind := arn.EC2ResourceType(strings.TrimPrefix(fullType, "ec2:"))
	return arn.FormatEC2(kind, region, accountID, id)
}

// elbv2Lister lists ELBv2 load balancers and target groups admitted by the
// type filters, tagged or not, with tags from batched DescribeTags calls.
type elbv2Lister struct {
	svc elbv2domain.ELBv2Service
}

var _ tagging.TaggedLister = (*elbv2Lister)(nil)

func newELBv2Lister(nc *nats.Conn) *elbv2Lister {
	return &elbv2Lister{svc: elbv2domain.NewNATSELBv2Service(nc)}
}

// MatchesTypes covers the two ELBv2 resource types that ListTagged can return.
func (*elbv2Lister) MatchesTypes(typeFilters map[string]bool) bool {
	return tagging.MatchesType(typeFilters, "elasticloadbalancing:loadbalancer") ||
		tagging.MatchesType(typeFilters, "elasticloadbalancing:targetgroup")
}

// ListTagged lists the ARNs, then reads tags only for the page's ARNs, in ARN
// order. The token is the ARN the next page starts at.
func (l *elbv2Lister) ListTagged(ctx context.Context, accountID string, typeFilters map[string]bool, page tagging.ListPage) ([]tagging.TaggedResource, string, error) {
	wantLB := tagging.MatchesType(typeFilters, "elasticloadbalancing:loadbalancer")
	wantTG := tagging.MatchesType(typeFilters, "elasticloadbalancing:targetgroup")
	if !wantLB && !wantTG {
		return nil, "", nil
	}
	req, err := paging.NewRequest("tagging:elbv2", page.Limit, page.Token)
	if err != nil {
		return nil, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter, "PaginationToken is not valid")
	}

	var arns []string
	if wantLB {
		lbs, err := l.svc.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{}, accountID)
		if err != nil {
			return nil, "", err
		}
		for _, lb := range lbs.LoadBalancers {
			if lb.LoadBalancerArn != nil {
				arns = append(arns, *lb.LoadBalancerArn)
			}
		}
	}
	if wantTG {
		tgs, err := l.svc.DescribeTargetGroups(ctx, &elbv2.DescribeTargetGroupsInput{}, accountID)
		if err != nil {
			return nil, "", err
		}
		for _, tg := range tgs.TargetGroups {
			if tg.TargetGroupArn != nil {
				arns = append(arns, *tg.TargetGroupArn)
			}
		}
	}
	arns, next := paging.Page(arns, func(a string) string { return a }, req)
	if len(arns) == 0 {
		return nil, next, nil
	}

	out := make([]tagging.TaggedResource, 0, len(arns))
	for start := 0; start < len(arns); start += elbv2DescribeTagsBatchSize {
		end := min(start+elbv2DescribeTagsBatchSize, len(arns))
		tagsOut, err := l.svc.DescribeTags(ctx, &elbv2.DescribeTagsInput{
			ResourceArns: aws.StringSlice(arns[start:end]),
		}, accountID)
		if err != nil {
			return nil, "", err
		}
		for _, td := range tagsOut.TagDescriptions {
			tags := make(map[string]string, len(td.Tags))
			for _, t := range td.Tags {
				tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
			}
			out = append(out, tagging.TaggedResource{ARN: aws.StringValue(td.ResourceArn), Tags: tags})
		}
	}
	return out, next, nil
}
