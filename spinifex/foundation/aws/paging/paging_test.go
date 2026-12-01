package paging_test

import (
	"encoding/base64"
	"fmt"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func identity(s string) string { return s }

func TestPage_WalksEveryItemOnceInKeyOrder(t *testing.T) {
	items := []string{"d", "a", "e", "c", "b"}
	var seen []string
	next := ""
	for range len(items) {
		req, err := paging.NewRequest("ListThings", 2, next)
		require.NoError(t, err)
		var page []string
		page, next = paging.Page(items, identity, req)
		seen = append(seen, page...)
		if next == "" {
			break
		}
	}
	assert.Equal(t, []string{"a", "b", "c", "d", "e"}, seen)
}

func TestPage_ResumesPastADeletedItem(t *testing.T) {
	req, err := paging.NewRequest("ListThings", 2, "")
	require.NoError(t, err)
	_, next := paging.Page([]string{"a", "b", "c", "d"}, identity, req)
	req, err = paging.NewRequest("ListThings", 2, next)
	require.NoError(t, err)
	require.Equal(t, "c", req.From)

	page, _ := paging.Page([]string{"a", "b", "d"}, identity, req)
	assert.Equal(t, []string{"d"}, page)
}

func TestPage_NoLimitReturnsEverythingWithoutToken(t *testing.T) {
	page, next := paging.Page([]string{"b", "a"}, identity, paging.Request{})
	assert.Equal(t, []string{"a", "b"}, page)
	assert.Empty(t, next)

	page, next = paging.Page([]string{"a", "b"}, identity, paging.Request{Limit: 2})
	assert.Len(t, page, 2)
	assert.Empty(t, next, "an exactly full last page carries no token")
}

func TestDecodeToken_RejectsTokensItDidNotIssue(t *testing.T) {
	for _, token := range []string{
		"garbage!",
		base64.RawURLEncoding.EncodeToString([]byte("subnet-123")),
		paging.EncodeToken("ListThings", ""),
	} {
		_, err := paging.DecodeToken("ListThings", token)
		assert.ErrorIs(t, err, paging.ErrInvalidToken, token)
	}
}

func TestDecodeToken_RefusesATokenFromAnotherOperation(t *testing.T) {
	req, err := paging.NewRequest("ListThings", 1, "")
	require.NoError(t, err)
	_, next := paging.Page([]string{"a", "b"}, identity, req)

	key, err := paging.DecodeToken("ListThings", next)
	require.NoError(t, err)
	assert.Equal(t, "b", key)

	_, err = paging.DecodeToken("ListOtherThings", next)
	require.ErrorIs(t, err, paging.ErrInvalidToken)
	_, err = paging.NewRequest("ListOtherThings", 1, next)
	require.ErrorIs(t, err, paging.ErrInvalidToken)
	_, err = paging.DecodeToken("ListThing", next)
	assert.ErrorIs(t, err, paging.ErrInvalidToken, "a scope that is a prefix of another is still another")
}

func TestDecodeToken_RefusesAVersionOneToken(t *testing.T) {
	v1 := base64.RawURLEncoding.EncodeToString([]byte("spx-page-v1:ListThings:b"))
	_, err := paging.DecodeToken("ListThings", v1)
	assert.ErrorIs(t, err, paging.ErrInvalidToken)
}

func TestEC2Parse(t *testing.T) {
	p := paging.EC2{
		MaxResults: 1000,
		TooLarge:   "too large %d",
		TooSmall:   "too small %d",
		WithIDs:    "ids and max",
	}

	req, err := p.Parse("DescribeSubnets", aws.Int64(1000), aws.String(paging.EncodeToken("DescribeSubnets", "subnet-b")), 0)
	require.NoError(t, err)
	assert.Equal(t, 1000, req.Limit)
	assert.Equal(t, "subnet-b", req.From)

	req, err = p.Parse("DescribeSubnets", nil, nil, 2)
	require.NoError(t, err, "IDs without MaxResults are fine")
	assert.Zero(t, req.Limit)
	assert.Empty(t, req.From)

	foreign := paging.EncodeToken("DescribeVpcs", "subnet-b")
	_, err = p.Parse("DescribeSubnets", nil, aws.String(foreign), 0)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue,
		"Value ( "+foreign+" ) for parameter NextToken is invalid. The token is invalid.")

	_, err = p.Parse("DescribeSubnets", aws.Int64(5), nil, 0)
	require.NoError(t, err)

	_, err = p.Parse("DescribeSubnets", aws.Int64(1001), nil, 0)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "too large 1001")
	for _, n := range []int64{4, 0, -1} {
		_, err = p.Parse("DescribeSubnets", aws.Int64(n), nil, 0)
		testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, fmt.Sprintf("too small %d", n))
	}

	_, err = p.Parse("DescribeSubnets", aws.Int64(2000), nil, 1)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "too large 2000")
	_, err = p.Parse("DescribeSubnets", aws.Int64(5), nil, 1)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, "ids and max")

	_, err = p.Parse("DescribeSubnets", nil, aws.String("garbage"), 0)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue,
		"Value ( garbage ) for parameter NextToken is invalid. The token is invalid.")

	p.PaginationTokenError = true
	_, err = p.Parse("DescribeSubnets", nil, aws.String("garbage"), 0)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidPaginationToken, "Next token 'garbage' is invalid")
}

func TestEC2Parse_ClampCapsALargerMaxResults(t *testing.T) {
	p := paging.EC2{MaxResults: 500, Clamp: true, TooSmall: "too small %d"}

	req, err := p.Parse("DescribeThings", aws.Int64(1000), nil, 0)
	require.NoError(t, err)
	assert.Equal(t, 500, req.Limit)

	_, err = p.Parse("DescribeSubnets", aws.Int64(4), nil, 0)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "too small 4")
}
