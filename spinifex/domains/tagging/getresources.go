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

	size, lister, inner, err := a.parsePage(input.PaginationToken, input.ResourcesPerPage)
	if err != nil {
		return nil, err
	}
	typeFilters := lowerStringSlice(input.ResourceTypeFilters)

	var mappings []*rgt.ResourceTagMapping
	next := ""
	for ; lister < len(a.listers) && size > 0; lister++ {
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
		if size <= 0 && lister+1 < len(a.listers) {
			next = encodePageToken(lister+1, "")
		}
	}

	out := &rgt.GetResourcesOutput{ResourceTagMappingList: filterByTags(mappings, input.TagFilters)}
	out.PaginationToken = aws.String(next) // AWS expects empty string, not nil, on last page
	return out, nil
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
	key, err := paging.DecodeToken(*token)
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
	return paging.EncodeToken(strconv.Itoa(lister) + ":" + inner)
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
