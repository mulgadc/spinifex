package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	rgt "github.com/aws/aws-sdk-go/service/resourcegroupstaggingapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

// ResourcesPerPage bounds, from the AWS API reference; the default applies
// when the caller omits it.
const (
	minResourcesPerPage     = 1
	maxResourcesPerPage     = 100
	defaultResourcesPerPage = maxResourcesPerPage
	maxResourceARNs         = 100
	minResourceARNLength    = 1
	maxResourceARNLength    = 1011
)

// Aggregator serves GetResources over the owner listers the composition root
// wires. Listers are called in the order given; it holds no state of its own.
type Aggregator struct {
	listers []TaggedLister
}

// NewAggregator returns an Aggregator that lists from each lister in order.
func NewAggregator(listers ...TaggedLister) *Aggregator {
	return &Aggregator{listers: listers}
}

// GetResources implements the RGT GetResources call, aggregating the account's
// listed resources with type, tag or ARN filtering. Pages are ARN-sorted and a
// PaginationToken resumes at the first ARN not below the one it names.
func (a *Aggregator) GetResources(ctx context.Context, accountID string, body []byte) (any, error) {
	var input rgt.GetResourcesInput
	if len(body) > 0 {
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}

	arns, err := resourceARNSet(&input)
	if err != nil {
		return nil, err
	}
	typeFilters := lowerStringSlice(input.ResourceTypeFilters)

	var mappings []*rgt.ResourceTagMapping
	for _, l := range a.listers {
		resources, err := l.ListTagged(ctx, accountID, typeFilters)
		if err != nil {
			return nil, err
		}
		for _, r := range resources {
			if arns != nil && !arns[r.ARN] {
				continue
			}
			mappings = append(mappings, &rgt.ResourceTagMapping{
				ResourceARN: aws.String(r.ARN),
				Tags:        tagMapToRGT(r.Tags),
			})
		}
	}

	mappings = filterByTags(mappings, input.TagFilters)

	page, next, err := paginate(mappings, input.PaginationToken, input.ResourcesPerPage)
	if err != nil {
		return nil, err
	}

	out := &rgt.GetResourcesOutput{ResourceTagMappingList: page}
	out.PaginationToken = aws.String(next) // AWS expects empty string, not nil, on last page
	return out, nil
}

// resourceARNSet returns the ARNs ResourceARNList names, or nil when it is not
// set. AWS refuses the list together with a filter or a pagination parameter.
func resourceARNSet(input *rgt.GetResourcesInput) (map[string]bool, error) {
	if input.ResourceARNList == nil {
		return nil, nil
	}
	if len(input.ResourceARNList) == 0 || len(input.ResourceARNList) > maxResourceARNs {
		return nil, awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
			"ResourceARNList must contain between 1 and %d ARNs", maxResourceARNs)
	}
	if input.TagFilters != nil || input.ResourceTypeFilters != nil {
		return nil, awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
			"ResourceARNList cannot be specified with TagFilters or ResourceTypeFilters")
	}
	if aws.StringValue(input.PaginationToken) != "" || input.ResourcesPerPage != nil || input.TagsPerPage != nil {
		return nil, awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
			"ResourceARNList cannot be specified with ResourcesPerPage, TagsPerPage or PaginationToken")
	}
	set := make(map[string]bool, len(input.ResourceARNList))
	for _, arn := range input.ResourceARNList {
		v := aws.StringValue(arn)
		if len(v) < minResourceARNLength || len(v) > maxResourceARNLength {
			return nil, awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
				"each ResourceARNList entry must be %d to %d characters", minResourceARNLength, maxResourceARNLength)
		}
		set[v] = true
	}
	return set, nil
}

// filterByTags keeps resources matching every TagFilter (AND semantics).
// A non-empty Values list within a filter is an OR; an empty list matches any value.
func filterByTags(mappings []*rgt.ResourceTagMapping, filters []*rgt.TagFilter) []*rgt.ResourceTagMapping {
	if len(filters) == 0 {
		return mappings
	}
	out := mappings[:0]
	for _, m := range mappings {
		if matchesAllTagFilters(m.Tags, filters) {
			out = append(out, m)
		}
	}
	return out
}

func matchesAllTagFilters(tags []*rgt.Tag, filters []*rgt.TagFilter) bool {
	tagMap := make(map[string]string, len(tags))
	for _, t := range tags {
		tagMap[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
	}
	for _, f := range filters {
		key := aws.StringValue(f.Key)
		if key == "" {
			continue
		}
		val, ok := tagMap[key]
		if !ok {
			return false
		}
		if len(f.Values) == 0 {
			continue
		}
		if !slices.ContainsFunc(f.Values, func(v *string) bool {
			return aws.StringValue(v) == val
		}) {
			return false
		}
	}
	return true
}

// paginate sorts the mappings by ARN and returns the page the token and size
// select, plus the next token (empty when exhausted).
func paginate(mappings []*rgt.ResourceTagMapping, token *string, perPage *int64) ([]*rgt.ResourceTagMapping, string, error) {
	size := defaultResourcesPerPage
	if perPage != nil {
		if *perPage < minResourcesPerPage || *perPage > maxResourcesPerPage {
			return nil, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
				"ResourcesPerPage must be between %d and %d", minResourcesPerPage, maxResourcesPerPage)
		}
		size = int(*perPage)
	}
	from, err := paging.DecodeToken(aws.StringValue(token))
	if err != nil {
		return nil, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter, "PaginationToken is not valid")
	}
	page, next := paging.Page(mappings, func(m *rgt.ResourceTagMapping) string {
		return aws.StringValue(m.ResourceARN)
	}, paging.Request{Limit: size, From: from})
	return page, next, nil
}

func tagMapToRGT(tags map[string]string) []*rgt.Tag {
	keys := slices.Sorted(maps.Keys(tags))
	out := make([]*rgt.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, &rgt.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

func lowerStringSlice(in []*string) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	for _, s := range in {
		if s != nil {
			out[strings.ToLower(*s)] = true
		}
	}
	return out
}
