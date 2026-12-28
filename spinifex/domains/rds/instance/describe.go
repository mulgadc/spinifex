package instance

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// The prefix AWS gives a DB instance's immutable resource ID.
const dbiResourceIDPrefix = "db"

// DefaultDBInstanceLimit is the DBInstances maximum observed in ap-southeast-2.
// DescribeAccountAttributes uses it when account quotas are disabled or exempt.
const DefaultDBInstanceLimit = 40

// CountDBInstances follows every page so usage and create admission agree
// even when an account has more than the default 100 instances per page.
func (s *NATSService) CountDBInstances(ctx context.Context, accountID string) (int, error) {
	var input rds.DescribeDBInstancesInput
	seen := make(map[string]bool)
	count := 0
	for {
		page, err := s.DescribeDBInstances(ctx, &input, accountID)
		if err != nil {
			return 0, err
		}
		count += len(page.DBInstances)
		marker := aws.StringValue(page.Marker)
		if marker == "" {
			return count, nil
		}
		if seen[marker] {
			return 0, awserrors.Errorf(awserrors.ErrorInternalError, "DescribeDBInstances repeated a pagination marker")
		}
		seen[marker] = true
		input.Marker = page.Marker
	}
}

// DescribeDBInstances errors on named DB instances that do not exist, matching AWS: a client polling a
// create would otherwise read an empty list as "gone" rather than "not ready".
func (s *Service) DescribeDBInstances(ctx context.Context, input *rds.DescribeDBInstancesInput, accountID string) (*rds.DescribeDBInstancesOutput, error) {
	if input == nil {
		input = &rds.DescribeDBInstancesInput{}
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}

	matches, err := dbInstanceFilterMatcher(input.Filters)
	if err != nil {
		return nil, err
	}
	// A named item skips the page cut, not the paging checks.
	if _, err := pageRequest("DescribeDBInstances", input.MaxRecords, input.Marker); err != nil {
		return nil, err
	}
	if id := aws.StringValue(input.DBInstanceIdentifier); id != "" {
		rec, _, err := s.getDBInstance(ctx, kv, id)
		if err != nil {
			return nil, err
		}
		// A named instance the filters exclude is reported as absent rather than
		// returned anyway, so the two halves of one request cannot disagree.
		if matches != nil && !matches(rec) {
			return nil, awserrors.Errorf(awserrors.ErrorDBInstanceNotFound, "DBInstance %s not found.", id)
		}
		return &rds.DescribeDBInstancesOutput{DBInstances: []*rds.DBInstance{s.projectDBInstance(rec)}}, nil
	}

	ids, err := ListDBInstanceIDs(ctx, kv)
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)

	instances := make([]*rds.DBInstance, 0, len(ids))
	for _, id := range ids {
		var rec DBInstanceRecord
		found, err := getJSON(ctx, kv, DBInstanceKey(id), &rec)
		if err != nil {
			return nil, err
		}
		// A record deleted between the key listing and this read is simply gone,
		// which is the same answer a describe one tick later would give.
		if !found {
			continue
		}
		if matches != nil && !matches(&rec) {
			continue
		}
		instances = append(instances, s.projectDBInstance(&rec))
	}
	instances, next, err := Page("DescribeDBInstances", instances, dbInstancePageKey, input.MaxRecords, input.Marker)
	if err != nil {
		return nil, err
	}
	return &rds.DescribeDBInstancesOutput{DBInstances: instances, Marker: next}, nil
}

// Ignoring a filter is not a safe default here: the Terraform provider keys its
// state off DbiResourceId and reads an instance back by filtering on it, so an
// unapplied filter answers with every instance in the account, which the
// provider rejects as an ambiguous match.
//
// Returns nil when there is nothing to filter on, so the common path allocates
// no closure.
func dbInstanceFilterMatcher(entries []*rds.Filter) (func(*DBInstanceRecord) bool, error) {
	filters, err := ReadFilters(entries, filterDBClusterID, filterDBInstanceID, filterDbiResourceID, filterDomain, filterEngine)
	if err != nil || len(filters) == 0 {
		return nil, err
	}
	for _, filter := range filters {
		if filter.Name != filterDomain {
			continue
		}
		for _, value := range filter.Values {
			if !validDomainID(value) {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
					"The parameter Filter: domain is not a valid Domain identifier. Domain identifier must begin with d- prefix, must contain only ASCII characters, and must not be empty")
			}
		}
	}
	// No instance belongs to a cluster or joins a directory domain, so those two
	// filters match nothing.
	return func(rec *DBInstanceRecord) bool {
		return matchesFilters(filters, func(name string) (string, bool) {
			switch name {
			case filterDbiResourceID:
				return rec.DbiResourceID, true
			case filterDBInstanceID:
				return rec.DBInstanceIdentifier, true
			case filterEngine:
				return rec.Engine, true
			}
			return "", false
		})
	}, nil
}

func validDomainID(value string) bool {
	if !strings.HasPrefix(value, "d-") {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Returns the record plus its revision, for callers that follow with a CAS.
func (s *Service) getDBInstance(ctx context.Context, kv *kvstore.Bucket, id string) (*DBInstanceRecord, uint64, error) {
	var rec DBInstanceRecord
	rev, found, err := getJSONRevision(ctx, kv, DBInstanceKey(id), &rec)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		return nil, 0, awserrors.Errorf(awserrors.ErrorDBInstanceNotFound, "DBInstance %s not found.", id)
	}
	return &rec, rev, nil
}

// The customer-facing view. Only fields this phase actually backs are set —
// an unset field is honestly absent rather than a fabricated default.
func (s *Service) projectDBInstance(rec *DBInstanceRecord) *rds.DBInstance {
	if rec == nil {
		return nil
	}
	out := &rds.DBInstance{
		DBInstanceIdentifier: aws.String(rec.DBInstanceIdentifier),
		DBInstanceArn:        aws.String(FormatARN(ResourceKindDBInstance, s.region, rec.AccountID, rec.DBInstanceIdentifier)),
		DBInstanceStatus:     aws.String(string(rec.Status)),
		Engine:               aws.String(rec.Engine),
		EngineVersion:        aws.String(rec.EngineVersion),
		DBInstanceClass:      aws.String(rec.DBInstanceClass),
		AllocatedStorage:     aws.Int64(rec.AllocatedStorage),
		StorageType:          aws.String(rec.StorageType),
		StorageEncrypted:     aws.Bool(rec.StorageEncrypted),
		MasterUsername:       aws.String(rec.MasterUsername),
		DbInstancePort:       aws.Int64(rec.Port),
		MultiAZ:              aws.Bool(false),
		PubliclyAccessible:   aws.Bool(false),
		DeletionProtection:   aws.Bool(rec.DeletionProtection),
		// Accepted inert settings are echoed so a client reads back what it set
		// instead of planning a change no modify can deliver.
		AutoMinorVersionUpgrade:    aws.Bool(rec.AutoMinorVersionUpgrade),
		CopyTagsToSnapshot:         aws.Bool(rec.CopyTagsToSnapshot),
		MonitoringInterval:         aws.Int64(rec.MonitoringInterval),
		PerformanceInsightsEnabled: aws.Bool(rec.EnablePerformanceInsights),
		InstanceCreateTime:         aws.Time(rec.CreatedAt),
		// The Terraform provider reads tags from the describe as well as from
		// ListTagsForResource, so the two have to agree.
		TagList: tagsToAWS(rec.Tags),
	}
	if rec.DBName != "" {
		out.DBName = aws.String(rec.DBName)
	}
	// Absent only on a record predating the field, where an empty handle would be
	// worse than none: a client keying its state off it would store the empty
	// string and never find the instance again.
	if rec.DbiResourceID != "" {
		out.DbiResourceId = aws.String(rec.DbiResourceID)
	}
	// The Terraform provider reads db_subnet_group_name off the describe, so an
	// instance placed from a named group has to report it: an empty read-back is a
	// perpetual diff on an attribute ModifyDBInstance then refuses to change.
	if rec.VpcID != "" || rec.DBSubnetGroupName != "" {
		out.DBSubnetGroup = &rds.DBSubnetGroup{}
		if rec.VpcID != "" {
			out.DBSubnetGroup.VpcId = aws.String(rec.VpcID)
		}
		if rec.DBSubnetGroupName != "" {
			out.DBSubnetGroup.DBSubnetGroupName = aws.String(rec.DBSubnetGroupName)
			out.DBSubnetGroup.SubnetGroupStatus = aws.String(subnetGroupStatusComplete)
		}
	}
	for _, groupID := range rec.VpcSecurityGroupIDs {
		out.VpcSecurityGroups = append(out.VpcSecurityGroups, &rds.VpcSecurityGroupMembership{
			VpcSecurityGroupId: aws.String(groupID),
			Status:             aws.String("active"),
		})
	}
	// Always reported, zero included: the Terraform provider reads all three back,
	// and an absent backup_retention_period on an instance with backups disabled is
	// a perpetual diff rather than an honest omission.
	out.BackupRetentionPeriod = aws.Int64(rec.BackupRetentionPeriod)
	out.PreferredBackupWindow = aws.String(s.reportedBackupWindow(rec))
	out.PreferredMaintenanceWindow = aws.String(s.reportedMaintenanceWindow(rec))
	// AWS has no dedicated failure-reason field on a DB instance, so the reason a
	// failed instance carries is reported the one place a human-readable status
	// message fits. Absent while the instance is healthy, as AWS leaves it.
	if rec.FailureReason != "" {
		out.StatusInfos = append(out.StatusInfos, &rds.DBInstanceStatusInfo{
			StatusType: aws.String("instance"),
			Status:     aws.String(string(rec.Status)),
			Normal:     aws.Bool(false),
			Message:    aws.String(rec.FailureReason),
		})
	}
	// Reported separately because the status machine owns the field above and
	// clears it on every transition, which would drop the one message naming an
	// instance that has to be recreated. Only the abnormal states: a payload
	// still pending on a serving engine, and one that can no longer be applied.
	if state := resolveBootstrapState(rec); state == BootstrapStateUnrecoverable ||
		(state == BootstrapStatePending && rec.Status == StatusAvailable) {
		info := &rds.DBInstanceStatusInfo{
			StatusType: aws.String("bootstrap"),
			Status:     aws.String(state),
			Normal:     aws.Bool(false),
		}
		if rec.Bootstrap.FailureReason != "" {
			info.Message = aws.String(rec.Bootstrap.FailureReason)
		}
		out.StatusInfos = append(out.StatusInfos, info)
	}
	out.PendingModifiedValues = projectPendingModifiedValues(rec.PendingModifiedValues)
	out.DBParameterGroups = projectParameterGroup(rec)
	// Absent until the ENI exists: an Endpoint with no address would have a
	// client dial an empty host rather than wait for the instance to come up.
	if rec.EndpointAddress != "" {
		out.Endpoint = &rds.Endpoint{
			Address: aws.String(rec.EndpointAddress),
			Port:    aws.Int64(rec.Port),
		}
	}
	return out
}

// What a modify asked for and has not yet delivered. Nil when nothing is
// outstanding, so a client polling a deferred change sees the field appear and
// disappear rather than an empty element it has to interpret.
//
// A pending filesystem grow is deliberately absent: the volume is already at the
// new size, so the customer's AllocatedStorage is the new one and reporting it
// as still pending would show Terraform drift on a change that has landed. A
// pending parameter group is absent too — AWS reports that on the parameter
// group's own apply status, not here.
func projectPendingModifiedValues(pending *PendingModifiedValues) *rds.PendingModifiedValues {
	if pending.empty() || (pending.AllocatedStorage == nil && pending.DBInstanceClass == "") {
		return nil
	}
	out := &rds.PendingModifiedValues{}
	if pending.AllocatedStorage != nil {
		out.AllocatedStorage = aws.Int64(*pending.AllocatedStorage)
	}
	if pending.DBInstanceClass != "" {
		out.DBInstanceClass = aws.String(pending.DBInstanceClass)
	}
	return out
}

// AWS reports a parameter group's state on the membership rather than in
// PendingModifiedValues, and the Terraform provider reads it there: applying
// while a modify is draining, pending-reboot while static settings await the
// restart that adopts them.
//
// A recorded failure outranks a still-outstanding request, whether the engine
// refused the set live or rolled back on it at boot: otherwise a failed apply
// inside a draining modify reports applying on every retry, and the group goes
// on disagreeing with the engine with nothing visible in the API.
func projectParameterGroup(rec *DBInstanceRecord) []*rds.DBParameterGroupStatus {
	if rec.DBParameterGroupName == "" {
		return nil
	}
	status := "in-sync"
	switch {
	case rec.ParametersRolledBack || rec.ParameterApplyFailed:
		status = "failed-to-apply"
	case rec.PendingModifiedValues != nil && rec.PendingModifiedValues.DBParameterGroupName != "":
		status = "applying"
	case len(rec.PendingRebootParameters) > 0:
		status = "pending-reboot"
	}
	return []*rds.DBParameterGroupStatus{{
		DBParameterGroupName: aws.String(rec.DBParameterGroupName),
		ParameterApplyStatus: aws.String(status),
	}}
}
