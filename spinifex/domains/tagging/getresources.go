package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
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

// GetResources implements the RGT GetResources call. It asks the listers in
// order for one page of at most ResourcesPerPage resources, so a page never
// lists more than it returns; the tag filters then apply to that page. The
// token names the lister to resume and that lister's own token.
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
	if arns != nil {
		return a.getResourcesByARN(ctx, accountID, arns)
	}
	size, lister, inner, err := a.parsePage(input.PaginationToken, input.ResourcesPerPage)
	if err != nil {
		return nil, err
	}
	typeFilters := lowerStringSlice(input.ResourceTypeFilters)

	// A non-nil slice keeps ResourceTagMappingList as [] when no resources
	// match, including after tag filtering.
	mappings := make([]*rgt.ResourceTagMapping, 0, size)
	next := ""
	for ; lister < len(a.listers); lister++ {
		if size == 0 {
			// Resume at the next eligible owner. A full EC2-only page
			// must not issue a token for an SSM page it cannot use.
			if !a.listers[lister].MatchesTypes(typeFilters) {
				continue
			}
			next = encodePageToken(lister, "")
			break
		}
		resources, listerNext, err := a.listers[lister].ListTagged(ctx, accountID, typeFilters, ListPage{Token: inner, Limit: size})
		if err != nil {
			return nil, err
		}
		size -= len(resources)
		for _, r := range resources {
			mappings = append(mappings, &rgt.ResourceTagMapping{
				ResourceARN: aws.String(r.ARN),
				Tags:        tagMapToRGT(r.Tags),
			})
		}
		inner = ""
		if listerNext != "" {
			next = encodePageToken(lister, listerNext)
			break
		}
	}

	out := &rgt.GetResourcesOutput{ResourceTagMappingList: filterByTags(mappings, input.TagFilters)}
	out.PaginationToken = aws.String(next) // AWS expects empty string, not nil, on last page
	return out, nil
}

// getResourcesByARN returns the listed resources that arns names, in lister
// order and in one response, since AWS refuses paging with ResourceARNList.
// It stops listing once every named ARN is found.
func (a *Aggregator) getResourcesByARN(ctx context.Context, accountID string, arns map[string]bool) (any, error) {
	// AWS also returns [] when the caller names a never-tagged SSM parameter by ARN.
	mappings := make([]*rgt.ResourceTagMapping, 0, len(arns))
	for _, l := range a.listers {
		token := ""
		for len(mappings) < len(arns) {
			resources, next, err := l.ListTagged(ctx, accountID, nil, ListPage{Token: token, Limit: maxResourcesPerPage})
			if err != nil {
				return nil, err
			}
			for _, r := range resources {
				if arns[r.ARN] {
					mappings = append(mappings, &rgt.ResourceTagMapping{
						ResourceARN: aws.String(r.ARN),
						Tags:        tagMapToRGT(r.Tags),
					})
				}
			}
			if next == "" {
				break
			}
			token = next
		}
	}
	return &rgt.GetResourcesOutput{ResourceTagMappingList: mappings, PaginationToken: aws.String("")}, nil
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

// parsePage checks ResourcesPerPage and decodes the token into the lister to
// resume and that lister's token.
func (a *Aggregator) parsePage(token *string, perPage *int64) (size, lister int, inner string, err error) {
	size = defaultResourcesPerPage
	if perPage != nil {
		if *perPage < minResourcesPerPage || *perPage > maxResourcesPerPage {
			return 0, 0, "", awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter,
				"ResourcesPerPage must be between %d and %d", minResourcesPerPage, maxResourcesPerPage)
		}
		size = int(*perPage)
	}
	if aws.StringValue(token) == "" {
		return size, 0, "", nil
	}
	invalid := awserrors.Errorf(awserrors.ErrorTaggingInvalidParameter, "PaginationToken is not valid")
	key, err := paging.DecodeToken("GetResources", *token)
	if err != nil {
		return 0, 0, "", invalid
	}
	index, inner, _ := strings.Cut(key, ":")
	lister, err = strconv.Atoi(index)
	if err != nil || lister < 0 || lister >= len(a.listers) {
		return 0, 0, "", invalid
	}
	return size, lister, inner, nil
}

func encodePageToken(lister int, inner string) string {
	return paging.EncodeToken("GetResources", strconv.Itoa(lister)+":"+inner)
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
