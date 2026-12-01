package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/service/ecr"
	ecrdomain "github.com/mulgadc/spinifex/spinifex/domains/ecr"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

// describeRepositoriesRequest is the camelCase AWS JSON 1.1 input shape. The
// SDK input struct carries locationName tags rather than JSON tags, so the
// subset Spinifex honours is decoded explicitly.
type describeRepositoriesRequest struct {
	RegistryID      string   `json:"registryId"`
	RepositoryNames []string `json:"repositoryNames"`
	MaxResults      *int64   `json:"maxResults"`
	NextToken       *string  `json:"nextToken"`
}

// DescribeRepositories lists repositories visible in the caller's account.
// A registryId for a different account is denied until registry-policy v2
// implements the cross-account policy model. An unnamed request is paged by
// repository name.
//
// The caller supplies the advertised endpoint profile because it is deployment
// composition, rather than ECR resource state.
func DescribeRepositories(ctx context.Context, store RepositoryStore, endpoint RepositoryEndpoint, accountID string, body []byte) (*ecr.DescribeRepositoriesOutput, error) {
	if store == nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var req describeRepositoriesRequest
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, MalformedBodyError()
		}
	}
	if req.RegistryID != "" && req.RegistryID != accountID {
		return nil, errors.New(awserrors.ErrorAccessDenied)
	}

	switch {
	case req.RepositoryNames != nil && len(req.RepositoryNames) == 0:
		return nil, ConstraintError("RepositoryNameList", "Must not be empty")
	case len(req.RepositoryNames) > maxRepositoryNameList:
		return nil, ConstraintError("RepositoryNameList", fmt.Sprintf("Must have length less than or equal to %d", maxRepositoryNameList))
	}

	page, err := parsePage("DescribeRepositories", req.MaxResults, req.NextToken, "repositoryNames", len(req.RepositoryNames))
	if err != nil {
		return nil, err
	}

	names := req.RepositoryNames
	var next *string
	if len(names) == 0 {
		names, err = store.ListRepos(ctx, accountID)
		if err != nil {
			slog.ErrorContext(ctx, "ECR DescribeRepositories: list repositories failed", "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		names, next = paging.EC2Page(names, func(name string) string { return name }, page)
	}

	repositories := make([]*ecr.Repository, 0, len(names))
	for _, name := range names {
		meta, err := store.GetRepo(ctx, accountID, name)
		if err != nil {
			if errors.Is(err, ecrdomain.ErrNotFound) {
				return nil, RepositoryNotFoundError(accountID, name)
			}
			slog.ErrorContext(ctx, "ECR DescribeRepositories: get repository failed", "repository", name, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		repositories = append(repositories, endpoint.RepositoryFromMeta(accountID, name, meta))
	}

	return &ecr.DescribeRepositoriesOutput{Repositories: repositories, NextToken: next}, nil
}
