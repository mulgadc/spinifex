package function

import (
	"context"
	"errors"
	"strconv"
)

// MaxAliasPage is the largest MaxItems a ListAliases request may give.
const MaxAliasPage = 10000

// ListAliasesRequest asks for the aliases after Marker in name order. A
// non-empty FunctionVersion keeps only the aliases that name it.
type ListAliasesRequest struct {
	Region          string `json:"region"`
	FunctionName    string `json:"functionName"`
	FunctionVersion string `json:"functionVersion,omitempty"`
	Marker          string `json:"marker,omitempty"`
	MaxItems        int    `json:"maxItems"`
}

// ListAliasesResponse is one page. NextMarker is the last name returned
// when more matching names remain.
type ListAliasesResponse struct {
	Aliases    []Alias `json:"aliases"`
	NextMarker string  `json:"nextMarker,omitempty"`
}

// ListAliases returns one page of the aliases of the function that
// FunctionName binds. A marker is a plain name, as on AWS.
func (s *MetaService) ListAliases(ctx context.Context, req *ListAliasesRequest, accountID string) (*ListAliasesResponse, error) {
	if !regionRE.MatchString(req.Region) {
		return nil, badRegion()
	}
	if !ValidName(req.FunctionName) || accountID == "" || req.MaxItems < 1 || req.MaxItems > MaxAliasPage ||
		(req.FunctionVersion != "" && !ValidAliasVersion(req.FunctionVersion)) {
		return nil, incompleteAlias()
	}
	kv, hkv, err := s.aliasStores(ctx, accountID)
	if err != nil {
		return nil, err
	}
	rec, err := boundRecord(ctx, kv, accountID, req.Region, req.FunctionName)
	if errors.Is(err, ErrNotFound) {
		return nil, functionNotFound(accountID, req.Region, req.FunctionName)
	}
	if err != nil {
		return nil, err
	}
	set, _, err := readAliases(ctx, hkv, rec)
	if err != nil {
		return nil, err
	}
	filter := req.FunctionVersion
	if n, err := strconv.ParseUint(filter, 10, 64); err == nil {
		filter = strconv.FormatUint(n, 10)
	}
	out := &ListAliasesResponse{Aliases: []Alias{}}
	for _, a := range set.Aliases {
		if a.Name <= req.Marker || (filter != "" && a.Target != filter) {
			continue
		}
		if len(out.Aliases) == req.MaxItems {
			out.NextMarker = out.Aliases[len(out.Aliases)-1].Name
			break
		}
		out.Aliases = append(out.Aliases, a)
	}
	return out, nil
}
