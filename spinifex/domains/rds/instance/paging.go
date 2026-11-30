package instance

import (
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
)

// AWS's page size when a Describe call names none, and the range it accepts.
const (
	defaultMaxRecords = 100
	minMaxRecords     = 20
)

// Joins the fields of a compound page key. It sorts below every printable byte,
// so a key compares field by field exactly as the fields do.
const pageKeySeparator = "\x00"

// Page returns one page of the items operation scope lists, sorted by key, and the
// Marker for the next page. A resume starts at the first key not below the Marker's,
// so that item's deletion skips nothing. A Marker another operation issued is refused.
func Page[T any](scope string, items []T, key func(T) string, maxRecords *int64, marker *string) ([]T, *string, error) {
	req, err := pageRequest(scope, maxRecords, marker)
	if err != nil {
		return nil, nil, err
	}
	page, next := paging.EC2Page(items, key, req)
	return page, next, nil
}

// pageRequest refuses a MaxRecords outside 20-100 and a Marker operation scope did not issue.
func pageRequest(scope string, maxRecords *int64, marker *string) (paging.Request, error) {
	limit := defaultMaxRecords
	if maxRecords != nil {
		requested := *maxRecords
		if requested < minMaxRecords || requested > defaultMaxRecords {
			return paging.Request{}, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"Invalid value for MaxRecords: %d. Valid values are between %d and %d.", requested, minMaxRecords, defaultMaxRecords)
		}
		limit = int(requested)
	}
	req, err := paging.NewRequest(scope, limit, aws.StringValue(marker))
	if err != nil {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"Marker %q was not issued by this service", aws.StringValue(marker))
	}
	return req, nil
}
}

func pageKey(fields ...string) string {
	return strings.Join(fields, pageKeySeparator)
}

// The key each paged listing is already sorted by.
func parameterPageKey(p *rds.Parameter) string { return aws.StringValue(p.ParameterName) }

func dbInstancePageKey(i *rds.DBInstance) string { return aws.StringValue(i.DBInstanceIdentifier) }

func dbSnapshotPageKey(s *rds.DBSnapshot) string { return aws.StringValue(s.DBSnapshotIdentifier) }

func automatedBackupPageKey(b *rds.DBInstanceAutomatedBackup) string {
	return aws.StringValue(b.DBInstanceIdentifier)
}

func subnetGroupPageKey(g *rds.DBSubnetGroup) string { return aws.StringValue(g.DBSubnetGroupName) }

func parameterGroupPageKey(g *rds.DBParameterGroup) string {
	return aws.StringValue(g.DBParameterGroupName)
}

// EngineVersionPageKey returns the engine-plus-version key a DescribeDBEngineVersions listing is
// sorted and paged by.
func EngineVersionPageKey(v *rds.DBEngineVersion) string {
	return pageKey(aws.StringValue(v.Engine), aws.StringValue(v.EngineVersion))
}

// OrderableOptionPageKey returns the engine, version and instance class key a
// DescribeOrderableDBInstanceOptions listing is sorted and paged by.
func OrderableOptionPageKey(o *rds.OrderableDBInstanceOption) string {
	return pageKey(aws.StringValue(o.Engine), aws.StringValue(o.EngineVersion), aws.StringValue(o.DBInstanceClass))
}
