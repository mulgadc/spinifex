// Package tagging owns the read-only Resource Groups Tagging aggregation
// capability, composed into AWSGW. Each resource owner keeps its canonical
// tags; this package reads them only through the TaggedLister it declares.
package tagging

import "context"

// TaggedLister returns one page of an owner's resources for GetResources
// aggregation. typeFilters is the lower-cased ResourceTypeFilters set, each
// entry a full "service:type" or a bare service; an empty set admits every
// type served. It returns at most page.Limit resources and the token that
// resumes after them, empty when none remain. A short page may carry a token.
type TaggedLister interface {
	// MatchesTypes reports whether this owner can contribute to the request
	// without reading its store. An empty filter admits every owner.
	MatchesTypes(typeFilters map[string]bool) bool
	ListTagged(ctx context.Context, accountID string, typeFilters map[string]bool, page ListPage) ([]TaggedResource, string, error)
}

// ListPage is where one lister call resumes and how many resources it returns.
type ListPage struct {
	Token string
	Limit int
}

// TaggedResource is one listed resource; Tags may be empty for an untagged
// resource. Tags is read-only: a lister must not mutate a map it has returned.
type TaggedResource struct {
	ARN  string
	Tags map[string]string
}
