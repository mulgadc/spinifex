package rdsv1

import (
	"fmt"
	"strings"
)

// ARNKindDBInstance is the resource-type segment of a DB instance ARN.
const ARNKindDBInstance = "db"

// FormatARN builds arn:aws:rds:{region}:{account}:{kind}:{identifier}. It is the
// one place the shape is written.
func FormatARN(kind, region, accountID, identifier string) string {
	return fmt.Sprintf("arn:aws:rds:%s:%s:%s:%s", region, accountID, kind, identifier)
}

// arn:aws:rds:{region}:{accountID}:{kind}:{identifier}
const arnSegmentCount = 7

// ParseDBInstanceARN returns the identifier of a DB instance ARN, and refuses an
// ARN of another region, another account or another resource type.
func ParseDBInstanceARN(arn, region, accountID string) (string, error) {
	parts := strings.SplitN(arn, ":", arnSegmentCount)
	switch {
	case len(parts) != arnSegmentCount:
		return "", arnError(arn, "expected the form arn:aws:rds:{region}:{account}:db:{name}")
	case parts[0] != "arn" || parts[1] != "aws" || parts[2] != "rds":
		return "", arnError(arn, "only arn:aws:rds resources are addressable here")
	case parts[3] != region:
		return "", arnError(arn, fmt.Sprintf("region %q does not match this endpoint's region %q", parts[3], region))
	case parts[4] != accountID:
		return "", arnError(arn, "the resource belongs to another account")
	case parts[5] != ARNKindDBInstance:
		return "", arnError(arn, fmt.Sprintf("%q is not a DB instance; Aurora clusters are not supported", parts[5]))
	}
	identifier := parts[6]
	if identifier == "" || strings.ContainsAny(identifier, "/:") {
		return "", arnError(arn, "the resource name is empty or malformed")
	}
	return identifier, nil
}

func arnError(arn, why string) error {
	return fmt.Errorf("%q is not a valid RDS DB instance ARN: %s", arn, why)
}
