package awsapi

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

// AWS's page size when MaxItems is omitted, and the largest MaxItems it accepts.
const (
	defaultMaxItems = 100
	maxMaxItems     = 1000
)

// newPager validates Marker and MaxItems for operation scope before the service
// runs, so a bad value fails the call whatever the listed entity's state. Pages
// are cut in the gateway, after the service has filtered.
func newPager(scope string, marker *string, maxItems *int64) (paging.Request, error) {
	limit := defaultMaxItems
	if maxItems != nil {
		n := *maxItems
		if n < 1 {
			return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationError,
				"1 validation error detected: Value '%d' at 'maxItems' failed to satisfy constraint: Member must have value greater than or equal to 1", n)
		}
		if n > maxMaxItems {
			return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationError,
				"1 validation error detected: Value '%d' at 'maxItems' failed to satisfy constraint: Member must have value less than or equal to %d", n, maxMaxItems)
		}
		limit = int(n)
	}
	if marker != nil && *marker == "" {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationError, "Invalid Marker.")
	}
	req, err := paging.NewRequest(scope, limit, aws.StringValue(marker))
	if err != nil {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationError, "Invalid Marker.")
	}
	return req, nil
}

// pageByKey cuts the page req selects from items sorted by key, with the marker for
// the next page, nil when this page is the last.
func pageByKey[T any](req paging.Request, items []T, key func(T) string) ([]T, *string) {
	out, next := paging.Page(items, key, req)
	if next == "" {
		return out, nil
	}
	return out, aws.String(next)
}

// paginateFunc pages a list whose order is not ascending by key. Like
// paging.Page it resumes at the first key not before the marker's, so deleting
// the item a marker names skips nothing.
func paginateFunc[T any](scope string, req paging.Request, items []T, key func(T) string, cmp func(a, b string) int) ([]T, *string) {
	slices.SortStableFunc(items, func(a, b T) int { return cmp(key(a), key(b)) })
	start := 0
	if req.From != "" {
		start, _ = slices.BinarySearchFunc(items, req.From, func(item T, from string) int { return cmp(key(item), from) })
	}
	rest := items[start:]
	if len(rest) <= req.Limit {
		return rest, nil
	}
	return rest[:req.Limit], aws.String(paging.EncodeToken(scope, key(rest[req.Limit])))
}

// Sort keys. A managed policy's name is unique only within its account, so the
// ARN breaks the tie between a customer policy and an AWS one of the same name.
func userKey(u *iam.User) string                       { return aws.StringValue(u.UserName) }
func roleKey(r *iam.Role) string                       { return aws.StringValue(r.RoleName) }
func groupKey(g *iam.Group) string                     { return aws.StringValue(g.GroupName) }
func tagKey(t *iam.Tag) string                         { return aws.StringValue(t.Key) }
func accessKeyKey(k *iam.AccessKeyMetadata) string     { return aws.StringValue(k.AccessKeyId) }
func instanceProfileKey(p *iam.InstanceProfile) string { return aws.StringValue(p.InstanceProfileName) }
func policyKey(p *iam.Policy) string {
	return aws.StringValue(p.PolicyName) + "\x00" + aws.StringValue(p.Arn)
}
func attachedPolicyKey(p *iam.AttachedPolicy) string {
	return aws.StringValue(p.PolicyName) + "\x00" + aws.StringValue(p.PolicyArn)
}

func policyVersionKey(v *iam.PolicyVersion) string { return aws.StringValue(v.VersionId) }

// newestVersionFirst orders version IDs (v1, v2, ...) by descending number, the
// order ListPolicyVersions returns them in.
func newestVersionFirst(a, b string) int {
	return cmp.Compare(versionNumber(b), versionNumber(a))
}

func versionNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "v"))
	return n
}
