package instance

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func identity(s string) string { return s }

func pageNames(n int) []string {
	names := make([]string, 0, n)
	for i := range n {
		names = append(names, fmt.Sprintf("item-%03d", i))
	}
	return names
}

// Follows every Marker to the end, returning the pages as served.
func walkPages(t *testing.T, items []string, maxRecords int64) [][]string {
	t.Helper()
	var pages [][]string
	var marker *string
	for {
		page, next, err := Page("DescribeDBInstances", items, identity, aws.Int64(maxRecords), marker)
		require.NoError(t, err)
		pages = append(pages, page)
		if next == nil {
			return pages
		}
		marker = next
	}
}

func TestPage_WalksEveryItemOnceInOrder(t *testing.T) {
	t.Parallel()
	items := pageNames(53)
	pages := walkPages(t, items, 20)

	require.Len(t, pages, 3)
	assert.Len(t, pages[0], 20)
	assert.Len(t, pages[1], 20)
	assert.Len(t, pages[2], 13)
	assert.Equal(t, items, slices.Concat(pages...))
}

// The Marker is a paging token naming the next item, and the last page carries none.
func TestPage_MarkerNamesTheNextItem(t *testing.T) {
	t.Parallel()
	items := pageNames(25)
	_, next, err := Page("DescribeDBInstances", items, identity, aws.Int64(20), nil)
	require.NoError(t, err)
	assert.Equal(t, paging.EncodeToken("DescribeDBInstances", "item-020"), aws.StringValue(next))

	last, next, err := Page("DescribeDBInstances", items, identity, aws.Int64(20), next)
	require.NoError(t, err)
	assert.Equal(t, items[20:], last)
	assert.Nil(t, next)
}

func TestPage_RefusesAMarkerFromAnotherOperation(t *testing.T) {
	t.Parallel()
	_, next, err := Page("DescribeDBSnapshots", pageNames(25), identity, aws.Int64(20), nil)
	require.NoError(t, err)
	require.NotNil(t, next)

	_, _, err = Page("DescribeDBInstances", pageNames(25), identity, aws.Int64(20), next)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
}

func TestPage_ResumesPastAnItemDeletedBetweenPages(t *testing.T) {
	t.Parallel()
	items := pageNames(60)
	_, marker, err := Page("DescribeDBInstances", items, identity, aws.Int64(20), nil)
	require.NoError(t, err)

	remaining := slices.Delete(slices.Clone(items), 20, 21)
	page, _, err := Page("DescribeDBInstances", remaining, identity, aws.Int64(20), marker)
	require.NoError(t, err)
	assert.Equal(t, items[21:41], page)
}

func TestPage_DefaultsAnOmittedMaxRecordsTo100(t *testing.T) {
	t.Parallel()
	page, next, err := Page("DescribeDBInstances", pageNames(defaultMaxRecords+5), identity, nil, nil)
	require.NoError(t, err)
	assert.Len(t, page, defaultMaxRecords)
	assert.NotNil(t, next)
}

func TestPage_AcceptsMaxRecordsOnlyFrom20To100(t *testing.T) {
	t.Parallel()
	items := pageNames(defaultMaxRecords + 5)
	for _, accepted := range []int64{20, 100} {
		page, _, err := Page("DescribeDBInstances", items, identity, aws.Int64(accepted), nil)
		require.NoError(t, err)
		assert.Len(t, page, int(accepted))
	}
	for _, refused := range []int64{19, 101, 0} {
		_, _, err := Page("DescribeDBInstances", items, identity, aws.Int64(refused), nil)
		require.Error(t, err, "MaxRecords %d", refused)
		assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
	}
}

func TestPage_RejectsAMarkerItDidNotIssue(t *testing.T) {
	t.Parallel()
	forged := base64.StdEncoding.EncodeToString([]byte("item-003"))
	for _, marker := range []string{"not base64!", forged} {
		_, _, err := Page("DescribeDBInstances", pageNames(5), identity, nil, aws.String(marker))
		require.Error(t, err, "Marker %q", marker)
		assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
	}
}

// The compound keys the catalog listings page by must sort as the listings do,
// which a separator above '-' or '.' would break for engine names sharing a prefix.
func TestPageKey_SortsFieldByField(t *testing.T) {
	t.Parallel()
	keys := []string{
		OrderableOptionPageKey(&rds.OrderableDBInstanceOption{Engine: aws.String("aurora"), DBInstanceClass: aws.String("db.t3.micro")}),
		OrderableOptionPageKey(&rds.OrderableDBInstanceOption{Engine: aws.String("aurora-mysql"), DBInstanceClass: aws.String("db.m5.large")}),
	}
	assert.True(t, slices.IsSorted(keys))
}

// A Describe naming one item returns before the page cut, and still refuses bad paging input.
func TestDescribeByName_RefusesMaxRecordsOutOfRange(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	ctx, low := t.Context(), aws.Int64(5)
	calls := map[string]func() error{
		"DescribeDBInstances": func() error {
			_, err := svc.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String("db-1"), MaxRecords: low}, testAccountID)
			return err
		},
		"DescribeDBSnapshots": func() error {
			_, err := svc.DescribeDBSnapshots(ctx, &rds.DescribeDBSnapshotsInput{DBSnapshotIdentifier: aws.String("snap-1"), MaxRecords: low}, testAccountID)
			return err
		},
		"DescribeDBSubnetGroups": func() error {
			_, err := svc.DescribeDBSubnetGroups(ctx, &rds.DescribeDBSubnetGroupsInput{DBSubnetGroupName: aws.String("sg-1"), MaxRecords: low}, testAccountID)
			return err
		},
		"DescribeDBParameterGroups": func() error {
			_, err := svc.DescribeDBParameterGroups(ctx, &rds.DescribeDBParameterGroupsInput{DBParameterGroupName: aws.String("pg-1"), MaxRecords: low}, testAccountID)
			return err
		},
	}
	for action, call := range calls {
		err := call()
		require.Error(t, err, action)
		assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue, action)
	}
}
