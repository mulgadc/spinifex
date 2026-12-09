package placementgroup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/migrate"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Ensure PlacementGroupServiceImpl implements PlacementGroupService.
var _ PlacementGroupService = (*PlacementGroupServiceImpl)(nil)

const (
	KVBucketPlacementGroups        = "spinifex-placement-groups"
	KVBucketPlacementGroupsVersion = 1
)

// PlacementGroupRecord represents a stored placement group.
type PlacementGroupRecord struct {
	GroupId   string `json:"group_id"`
	GroupName string `json:"group_name"`
	Strategy  string `json:"strategy"`
	State     string `json:"state"`
	// SpreadLevel is always "host" for bare-metal Spinifex clusters.
	SpreadLevel string `json:"spread_level"`
	AccountID   string `json:"account_id"`
	// NodeInstances tracks which node hosts which instances in this group.
	// Key = node name, Value = list of instance IDs on that node.
	NodeInstances map[string][]string `json:"node_instances"`
	Tags          map[string]string   `json:"tags,omitempty"`
}

// PlacementGroupServiceImpl implements placement group operations with NATS JetStream persistence.
type PlacementGroupServiceImpl struct {
	config   *config.Config
	natsConn *nats.Conn
	kv       jetstream.KeyValue
	region   string

	// Optional: nil leaves the central tag index untouched by delete.
	centralTags CentralTagStore
}

// CentralTagStore clears a deleted group's entry from the central EC2 tag
// index. Implemented by domains/ec2/tags.TagsServiceImpl.
type CentralTagStore interface {
	DeleteAllTags(ctx context.Context, accountID, resourceID string) error
}

// SetCentralTagStore injects the central tag index that delete clears.
func (s *PlacementGroupServiceImpl) SetCentralTagStore(st CentralTagStore) {
	s.centralTags = st
}

// clearRecordTags drops a deleted group's tag-index entry. It runs only after
// the record delete committed; a failure is logged, as the group is gone and a
// retried delete would find nothing, and the entry is left as tag residue.
func (s *PlacementGroupServiceImpl) clearRecordTags(ctx context.Context, accountID, groupID string) {
	if s.centralTags == nil || groupID == "" {
		return
	}
	if err := s.centralTags.DeleteAllTags(ctx, accountID, groupID); err != nil {
		slog.ErrorContext(ctx, "central tag store clear failed", "groupId", groupID, "err", err)
	}
}

// NewPlacementGroupServiceImplWithNATS creates a placement group service with NATS JetStream.
func NewPlacementGroupServiceImplWithNATS(ctx context.Context, cfg *config.Config, natsConn *nats.Conn) (*PlacementGroupServiceImpl, error) {
	js, err := jetstream.New(natsConn)
	if err != nil {
		return nil, fmt.Errorf("failed to get JetStream context: %w", err)
	}

	kv, err := kvstore.GetOrCreateBucket(ctx, js, KVBucketPlacementGroups, 10)
	if err != nil {
		return nil, fmt.Errorf("failed to create KV bucket %s: %w", KVBucketPlacementGroups, err)
	}
	if err := migrate.DefaultRegistry.RunKV(ctx, KVBucketPlacementGroups, kv, KVBucketPlacementGroupsVersion); err != nil {
		return nil, fmt.Errorf("migrate %s: %w", KVBucketPlacementGroups, err)
	}

	region := config.DefaultAWSRegion
	if cfg != nil && cfg.Region != "" {
		region = cfg.Region
	}

	slog.Info("Placement group service initialized with JetStream KV", "bucket", KVBucketPlacementGroups)

	return &PlacementGroupServiceImpl{
		config:   cfg,
		natsConn: natsConn,
		kv:       kv,
		region:   region,
	}, nil
}

// CreatePlacementGroup creates a new placement group.
func (s *PlacementGroupServiceImpl) CreatePlacementGroup(ctx context.Context, input *ec2.CreatePlacementGroupInput, accountID string) (*ec2.CreatePlacementGroupOutput, error) {
	if input.GroupName == nil || *input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// AWS treats Strategy as optional, defaulting to cluster.
	strategy := aws.StringValue(input.Strategy)
	if strategy == "" {
		strategy = ec2.PlacementStrategyCluster
	}

	// Only spread and cluster are supported. A partition count AWS would
	// reject gets AWS's range error rather than the unsupported-strategy one.
	if strategy == ec2.PlacementStrategyPartition {
		if n := aws.Int64Value(input.PartitionCount); input.PartitionCount != nil && (n < 1 || n > 7) {
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"Invalid value '%d' for partition-count, the value must be between 1 and 7.", n)
		}
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"The partition placement strategy is not supported; use cluster or spread.")
	}
	if strategy != ec2.PlacementStrategySpread && strategy != ec2.PlacementStrategyCluster {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "The placement strategy is invalid.")
	}

	groupName := *input.GroupName
	key := kvstore.AccountKey(accountID, groupName)
	groupID := awsidentifiers.GenerateResourceID("pg")

	record := PlacementGroupRecord{
		GroupId:       groupID,
		GroupName:     groupName,
		Strategy:      strategy,
		State:         ec2.PlacementGroupStateAvailable,
		SpreadLevel:   ec2.SpreadLevelHost,
		AccountID:     accountID,
		NodeInstances: make(map[string][]string),
		Tags:          awstags.Extract(input.TagSpecifications, "placement-group"),
	}

	data, err := json.Marshal(record)
	if err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// Atomic create-if-not-exists to prevent TOCTOU race on duplicate names
	if _, err := s.kv.Create(ctx, key, data); err != nil {
		// Create fails if key already exists
		return nil, awserrors.Errorf(awserrors.ErrorInvalidPlacementGroupDuplicate, "The placement group '%s' already exists.", groupName)
	}

	slog.InfoContext(ctx, "CreatePlacementGroup completed", "groupId", groupID, "groupName", groupName, "strategy", strategy, "accountID", accountID)

	return &ec2.CreatePlacementGroupOutput{
		PlacementGroup: s.recordToEC2(&record),
	}, nil
}

// DeletePlacementGroup deletes a placement group that holds no instances.
func (s *PlacementGroupServiceImpl) DeletePlacementGroup(ctx context.Context, input *ec2.DeletePlacementGroupInput, accountID string) (*ec2.DeletePlacementGroupOutput, error) {
	if input.GroupName == nil || *input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	groupName := *input.GroupName
	if _, err := s.deleteGroup(ctx, accountID, kvstore.AccountKey(accountID, groupName)); err != nil {
		if errors.Is(err, errPGAbsent) {
			// Lower case, unlike DescribePlacementGroups' message for the same code.
			return nil, awserrors.Errorf(awserrors.ErrorInvalidPlacementGroupUnknown, "The placement group '%s' is unknown.", groupName)
		}
		return nil, mapCASError(ctx, "DeletePlacementGroup", groupName, accountID, err)
	}

	slog.InfoContext(ctx, "DeletePlacementGroup completed", "groupName", groupName, "accountID", accountID)

	return &ec2.DeletePlacementGroupOutput{}, nil
}

// deleteGroup removes the record at key only while it names no instance, at
// the revision that check read, so a reservation committed in between sends
// the delete back to re-check. Its tag-index entry is cleared afterwards.
// The returned count is the members seen by the last check.
func (s *PlacementGroupServiceImpl) deleteGroup(ctx context.Context, accountID, key string) (int, error) {
	members := 0
	record, err := kvstore.DeleteIf(ctx, s.kv, key, casConfig(), func(record *PlacementGroupRecord) error {
		members = memberCount(record.NodeInstances)
		if members > 0 {
			return errPGInUse
		}
		return nil
	})
	if err != nil {
		return members, err
	}
	s.clearRecordTags(ctx, accountID, record.GroupId)
	return 0, nil
}

var describePlacementGroupsValidFilters = map[string]bool{
	"group-id":     true,
	"strategy":     true,
	"state":        true,
	"spread-level": true,
	"group-name":   true,
	"tag-key":      true,
	"tag-value":    true,
}

// DescribePlacementGroups lists placement groups with optional awsfilters.
func (s *PlacementGroupServiceImpl) DescribePlacementGroups(ctx context.Context, input *ec2.DescribePlacementGroupsInput, accountID string) (*ec2.DescribePlacementGroupsOutput, error) {
	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describePlacementGroupsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribePlacementGroups: invalid filter", "err", err)
		return nil, err
	}

	// Build filter maps for GroupNames/GroupIds parameters
	nameSet := awsidentifiers.Set(input.GroupNames)
	idSet := awsidentifiers.Set(input.GroupIds)

	prefix := accountID + "."
	keys, err := s.kv.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	var groups []*ec2.PlacementGroup
	for _, k := range keys {
		if k == kvstore.VersionKey {
			continue
		}
		if !strings.HasPrefix(k, prefix) {
			continue
		}

		entry, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to get placement group record", "key", k, "error", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}

		var record PlacementGroupRecord
		if err := json.Unmarshal(entry.Value(), &record); err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal placement group record", "key", k, "error", err)
			continue
		}

		// Apply name filter (from GroupNames parameter)
		if len(nameSet) > 0 && !nameSet[record.GroupName] {
			continue
		}
		// Apply ID filter (from GroupIds parameter)
		if len(idSet) > 0 && !idSet[record.GroupId] {
			continue
		}
		if !pgMatchesFilters(&record, parsedFilters) {
			continue
		}

		groups = append(groups, s.recordToEC2(&record))
	}

	// If specific names were requested but not found, return error
	if len(nameSet) > 0 {
		found := make(map[string]bool)
		for _, g := range groups {
			if g.GroupName != nil {
				found[*g.GroupName] = true
			}
		}
		for _, name := range input.GroupNames {
			if name != nil && !found[*name] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidPlacementGroupUnknown, "The Placement Group '%s' is unknown.", *name)
			}
		}
	}
	if len(idSet) > 0 {
		found := make(map[string]bool)
		for _, g := range groups {
			found[aws.StringValue(g.GroupId)] = true
		}
		for _, id := range input.GroupIds {
			if id != nil && !found[*id] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidPlacementGroupUnknown, "The Placement Group '%s' is unknown.", *id)
			}
		}
	}

	slog.InfoContext(ctx, "DescribePlacementGroups completed", "count", len(groups), "accountID", accountID)

	return &ec2.DescribePlacementGroupsOutput{
		PlacementGroups: groups,
	}, nil
}

// pgMatchesFilters checks whether a placement group record matches all parsed awsfilters.
func pgMatchesFilters(record *PlacementGroupRecord, filters map[string][]string) bool {
	for name, values := range filters {
		if awsfilters.IsTagFilter(name) {
			continue
		}
		switch name {
		case "group-id":
			if !awsfilters.MatchesAny(values, record.GroupId) {
				return false
			}
		case "strategy":
			if !awsfilters.MatchesAny(values, record.Strategy) {
				return false
			}
		case "state":
			if !awsfilters.MatchesAny(values, record.State) {
				return false
			}
		case "spread-level":
			if !awsfilters.MatchesAny(values, record.SpreadLevel) {
				return false
			}
		case "group-name":
			if !awsfilters.MatchesAny(values, record.GroupName) {
				return false
			}
		default:
			return false
		}
	}
	return awsfilters.MatchesTags(filters, record.Tags)
}

const maxCASRetries = 5

// errPGAbsent and errPGContended mark the two kvstore outcomes that map to
// specific AWS errors rather than a generic internal failure, and neither
// escapes this file. errPGInUse is the AWS error itself.
var (
	errPGAbsent    = errors.New("placementgroup: record absent")
	errPGContended = errors.New("placementgroup: CAS retries exhausted")
	errPGInUse     = errors.New(awserrors.ErrorInvalidPlacementGroupInUse)
)

// mapCASError turns a kvstore failure into the AWS error the caller returns.
// A non-kvstore error came from mutate and is already an AWS code.
func mapCASError(ctx context.Context, op, groupName, accountID string, err error) error {
	switch {
	case errors.Is(err, errPGAbsent):
		return errors.New(awserrors.ErrorInvalidPlacementGroupUnknown)
	case errors.Is(err, errPGContended):
		slog.ErrorContext(ctx, "Placement group CAS retries exhausted under contention",
			"op", op, "groupName", groupName, "accountID", accountID)
	case errors.Is(err, kvstore.ErrRead):
		slog.ErrorContext(ctx, "Failed to read placement group from KV",
			"op", op, "groupName", groupName, "accountID", accountID, "err", err)
	case errors.Is(err, kvstore.ErrDecode):
		slog.ErrorContext(ctx, "Corrupt placement group record in KV",
			"op", op, "groupName", groupName, "accountID", accountID, "err", err)
	case errors.Is(err, kvstore.ErrEncode):
		slog.ErrorContext(ctx, "Failed to marshal placement group record",
			"op", op, "groupName", groupName, "accountID", accountID, "err", err)
	case errors.Is(err, kvstore.ErrWrite):
		slog.ErrorContext(ctx, "Failed to write placement group to KV",
			"op", op, "groupName", groupName, "accountID", accountID, "err", err)
	default:
		return err
	}
	return errors.New(awserrors.ErrorServerInternal)
}

// casConfig is the shared CAS policy for every placement group mutation.
func casConfig() kvstore.CASConfig {
	return kvstore.CASConfig{
		Attempts:  maxCASRetries,
		NotFound:  errPGAbsent,
		Exhausted: func(string, int) error { return errPGContended },
	}
}

// ReserveSpreadNodes atomically reserves node slots for a spread placement group launch.
// Filters occupied nodes, selects up to MaxCount, writes placeholders via CAS with retries.
func (s *PlacementGroupServiceImpl) ReserveSpreadNodes(ctx context.Context, input *ReserveSpreadNodesInput, accountID string) (*ReserveSpreadNodesOutput, error) {
	if input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	var selected []string
	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			if record.State != ec2.PlacementGroupStateAvailable {
				return false, errors.New(awserrors.ErrorInvalidPlacementGroupUnknown)
			}
			if record.Strategy != ec2.PlacementStrategySpread {
				return false, errors.New(awserrors.ErrorInvalidParameterValue)
			}

			// Eligible means it has capacity and hosts nothing from this group yet.
			var available []string
			for _, node := range input.EligibleNodes {
				if _, occupied := record.NodeInstances[node]; !occupied {
					available = append(available, node)
				}
			}
			if len(available) < input.MinCount {
				return false, errors.New(awserrors.ErrorInsufficientInstanceCapacity)
			}

			// An empty instance list reserves the node without claiming a launch.
			selected = available[:min(input.MaxCount, len(available))]
			for _, node := range selected {
				record.NodeInstances[node] = []string{}
			}
			return true, nil
		})

	if err != nil {
		return nil, mapCASError(ctx, "ReserveSpreadNodes", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "ReserveSpreadNodes completed", "groupName", input.GroupName, "nodes", selected, "accountID", accountID)
	return &ReserveSpreadNodesOutput{ReservedNodes: selected}, nil
}

// FinalizeSpreadInstances replaces placeholder entries with actual instance IDs.
// Uses CAS with retries following the IPAM pattern.
func (s *PlacementGroupServiceImpl) FinalizeSpreadInstances(ctx context.Context, input *FinalizeSpreadInstancesInput, accountID string) (*FinalizeSpreadInstancesOutput, error) {
	if input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			maps.Copy(record.NodeInstances, input.NodeInstances)
			return true, nil
		})
	if err != nil {
		return nil, mapCASError(ctx, "FinalizeSpreadInstances", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "FinalizeSpreadInstances completed", "groupName", input.GroupName, "accountID", accountID)
	return &FinalizeSpreadInstancesOutput{}, nil
}

// ReleaseSpreadNodes removes placeholder entries for nodes that failed to launch.
// Uses CAS with retries following the IPAM pattern.
func (s *PlacementGroupServiceImpl) ReleaseSpreadNodes(ctx context.Context, input *ReleaseSpreadNodesInput, accountID string) (*ReleaseSpreadNodesOutput, error) {
	if input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	releaseSet := make(map[string]bool, len(input.Nodes))
	for _, n := range input.Nodes {
		releaseSet[n] = true
	}

	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			changed := false
			for node := range releaseSet {
				// Only placeholders are releasable. A node holding instance IDs is in use and must not be droppped.
				if ids, ok := record.NodeInstances[node]; ok && len(ids) == 0 {
					delete(record.NodeInstances, node)
					changed = true
				}
			}
			return changed, nil
		})
	if err != nil {
		return nil, mapCASError(ctx, "ReleaseSpreadNodes", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "ReleaseSpreadNodes completed", "groupName", input.GroupName, "nodes", input.Nodes, "accountID", accountID)
	return &ReleaseSpreadNodesOutput{}, nil
}

// RemoveInstance removes a specific instance from a placement group's NodeInstances.
// If the node's instance list becomes empty after removal, the node key is deleted.
// Uses CAS with retries following the IPAM pattern.
func (s *PlacementGroupServiceImpl) RemoveInstance(ctx context.Context, input *RemoveInstanceInput, accountID string) (*RemoveInstanceOutput, error) {
	if input.GroupName == "" || input.InstanceID == "" || input.NodeName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			instances, exists := record.NodeInstances[input.NodeName]
			if !exists {
				return false, nil // node not tracked, nothing to remove
			}

			filtered := make([]string, 0, len(instances))
			for _, id := range instances {
				if id != input.InstanceID {
					filtered = append(filtered, id)
				}
			}
			// A node with no instances left stops occupying a spread slot.
			if len(filtered) == 0 {
				delete(record.NodeInstances, input.NodeName)
			} else {
				record.NodeInstances[input.NodeName] = filtered
			}
			return true, nil
		})
	if errors.Is(err, errPGAbsent) {
		// Group already deleted, so there is nothing left to remove.
		slog.DebugContext(ctx, "RemoveInstance: group not found, treating as success", "groupName", input.GroupName)
		return &RemoveInstanceOutput{}, nil
	}
	if err != nil {
		return nil, mapCASError(ctx, "RemoveInstance", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "RemoveInstance completed", "groupName", input.GroupName, "instanceId", input.InstanceID, "node", input.NodeName, "accountID", accountID)
	return &RemoveInstanceOutput{}, nil
}

// MoveInstance moves an instance in the group record from FromNode to ToNode in
// one CAS, so the record names the node the instance now runs on. A deleted
// group is success: there is nothing left to move.
func (s *PlacementGroupServiceImpl) MoveInstance(ctx context.Context, input *MoveInstanceInput, accountID string) error {
	if input.GroupName == "" || input.InstanceID == "" || input.FromNode == "" || input.ToNode == "" {
		return errors.New(awserrors.ErrorMissingParameter)
	}

	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			from := record.NodeInstances[input.FromNode]
			remaining := slices.DeleteFunc(slices.Clone(from), func(id string) bool { return id == input.InstanceID })
			if len(remaining) == len(from) {
				return false, nil // already removed, e.g. terminated, so it must not come back
			}
			if len(remaining) == 0 {
				delete(record.NodeInstances, input.FromNode)
			} else {
				record.NodeInstances[input.FromNode] = remaining
			}
			record.NodeInstances[input.ToNode] = append(record.NodeInstances[input.ToNode], input.InstanceID)
			return true, nil
		})
	if errors.Is(err, errPGAbsent) {
		return nil
	}
	if err != nil {
		return mapCASError(ctx, "MoveInstance", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "MoveInstance completed", "groupName", input.GroupName, "instanceId", input.InstanceID,
		"from", input.FromNode, "to", input.ToNode, "accountID", accountID)
	return nil
}

// ReserveClusterNode determines the target node for a cluster placement group launch.
// If the group already has instances, it returns the existing node (cluster = all on one node).
// If empty, it picks the first eligible node (highest capacity) and writes a placeholder via CAS.
func (s *PlacementGroupServiceImpl) ReserveClusterNode(ctx context.Context, input *ReserveClusterNodeInput, accountID string) (*ReserveClusterNodeOutput, error) {
	if input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	var targetNode string
	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			if record.State != ec2.PlacementGroupStateAvailable {
				return false, errors.New(awserrors.ErrorInvalidPlacementGroupUnknown)
			}
			if record.Strategy != ec2.PlacementStrategyCluster {
				return false, errors.New(awserrors.ErrorInvalidParameterValue)
			}

			// A cluster group keeps every instance on one node, so an existing node is the answer and nothing needs writing.
			for node := range record.NodeInstances {
				targetNode = node
				return false, nil
			}

			if len(input.EligibleNodes) == 0 {
				return false, errors.New(awserrors.ErrorInsufficientInstanceCapacity)
			}
			targetNode = input.EligibleNodes[0] // sorted desc by capacity by the caller
			record.NodeInstances[targetNode] = []string{}
			return true, nil
		})
	if err != nil {
		return nil, mapCASError(ctx, "ReserveClusterNode", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "ReserveClusterNode completed", "groupName", input.GroupName, "targetNode", targetNode, "accountID", accountID)
	return &ReserveClusterNodeOutput{TargetNode: targetNode}, nil
}

// FinalizeClusterInstances appends launched instance IDs to the cluster placement group record.
// Uses CAS with retries following the IPAM pattern.
func (s *PlacementGroupServiceImpl) FinalizeClusterInstances(ctx context.Context, input *FinalizeClusterInstancesInput, accountID string) (*FinalizeClusterInstancesOutput, error) {
	if input.GroupName == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	_, err := kvstore.Update(ctx, s.kv, kvstore.AccountKey(accountID, input.GroupName), casConfig(),
		func(record *PlacementGroupRecord) (bool, error) {
			// Append rather than replace: a cluster group can have several launches in flight at once.
			for node, ids := range input.NodeInstances {
				record.NodeInstances[node] = append(record.NodeInstances[node], ids...)
			}
			return true, nil
		})
	if err != nil {
		return nil, mapCASError(ctx, "FinalizeClusterInstances", input.GroupName, accountID, err)
	}

	slog.InfoContext(ctx, "FinalizeClusterInstances completed", "groupName", input.GroupName, "accountID", accountID)
	return &FinalizeClusterInstancesOutput{}, nil
}

// recordToEC2 converts an internal record to the AWS SDK PlacementGroup type.
func (s *PlacementGroupServiceImpl) recordToEC2(record *PlacementGroupRecord) *ec2.PlacementGroup {
	pg := &ec2.PlacementGroup{
		GroupArn:  aws.String(arn.FormatEC2(arn.EC2PlacementGroup, s.region, record.AccountID, record.GroupName)),
		GroupId:   aws.String(record.GroupId),
		GroupName: aws.String(record.GroupName),
		Strategy:  aws.String(record.Strategy),
		State:     aws.String(record.State),
		Tags:      awstags.MapToEC2(record.Tags),
	}
	if record.Strategy == ec2.PlacementStrategySpread {
		pg.SpreadLevel = aws.String(record.SpreadLevel)
	}
	return pg
}
