package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"math"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/nats-io/nats.go"
)

const (
	notApplicable          = "not-applicable"
	reachabilityDetailName = "reachability"
)

// AWS words these as it does for DescribeInstances, which accepts any value from 5 up.
var describeInstanceStatusPaging = paging.EC2{
	MaxResults: math.MaxInt64,
	TooSmall:   "Value ( %d ) for parameter maxResults is invalid. Expecting a value greater than 5.",
	WithIDs:    "The parameter instancesSet cannot be used with the parameter maxResults",
}

// DescribeInstanceStatus fans out to every node and, with IncludeAllInstances,
// also augments from the stopped-instance KV bucket. The aggregator propagates
// the first deterministic 4xx only when no data was collected, matching
// DescribeInstances.
func DescribeInstanceStatus(ctx context.Context, input *ec2.DescribeInstanceStatusInput, natsConn *nats.Conn, expectedNodes int, accountID, az string, synthesis StatusSynthesis, opts ...DescribeOption) (*ec2.DescribeInstanceStatusOutput, error) {
	if input == nil {
		input = &ec2.DescribeInstanceStatusInput{}
	}
	page, err := describeInstanceStatusPaging.Parse("DescribeInstanceStatus", input.MaxResults, input.NextToken, len(input.InstanceIds))
	if err != nil {
		return nil, err
	}
	cfg := describeConfig{fanoutTimeout: defaultDescribeFanoutTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	jsonData, err := json.Marshal(input)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeInstanceStatus: Failed to marshal input", "err", err)
		return nil, fmt.Errorf("failed to marshal input: %w", err)
	}

	frames, sum, err := natsmsg.Gather(ctx, natsConn, "ec2.DescribeInstanceStatus", jsonData,
		natsmsg.GatherOpts{Timeout: cfg.fanoutTimeout, ExpectedResponders: expectedNodes, AccountID: accountID})
	if err != nil {
		return nil, err
	}

	var allStatuses []*ec2.InstanceStatus
	for _, frame := range frames {
		var nodeOutput ec2.DescribeInstanceStatusOutput
		if json.Unmarshal(frame.Data, &nodeOutput) == nil {
			allStatuses = append(allStatuses, nodeOutput.InstanceStatuses...)
		}
	}

	if aws.BoolValue(input.IncludeAllInstances) {
		if stopped := queryStoppedInstancesForStatus(ctx, natsConn, input, accountID, az); len(stopped) > 0 {
			allStatuses = append(allStatuses, stopped...)
		}
	}

	// A frame an answering node returned must win: it carries that host's own
	// health, which no cached record can reconstruct. The covered set is what
	// guarantees that; appending last is defence in depth, since dedupStatuses
	// is first-writer-wins and would keep the live frame regardless.
	responders := fanoutResponders{SuccessResponders: sum.SuccessResponders, Unidentified: sum.Unidentified}
	if synth := synthesis.synthesize(ctx, input, accountID, coveredInstanceIDs(allStatuses), responders); len(synth) > 0 {
		allStatuses = append(allStatuses, synth...)
	}

	finalStatuses := dedupStatuses(allStatuses)

	if sum.FirstClient4xx != "" && len(finalStatuses) == 0 {
		return nil, sum.Client4xxError()
	}

	slog.InfoContext(ctx, "DescribeInstanceStatus: Aggregated response", "total_statuses", len(finalStatuses))
	statuses, next := paging.EC2Page(finalStatuses, func(s *ec2.InstanceStatus) string { return *s.InstanceId }, page)
	return &ec2.DescribeInstanceStatusOutput{InstanceStatuses: statuses, NextToken: next}, nil
}

// queryStoppedInstancesForStatus projects input to DescribeInstancesInput for the stopped-KV handler.
// IncludeAllInstances and status-specific filters are stripped (the handler rejects them);
// those filters are re-applied gateway-side on the returned statuses.
func queryStoppedInstancesForStatus(ctx context.Context, natsConn *nats.Conn, input *ec2.DescribeInstanceStatusInput, accountID, az string) []*ec2.InstanceStatus {
	projected := &ec2.DescribeInstancesInput{
		InstanceIds: input.InstanceIds,
		Filters:     stoppedCompatibleFilters(input.Filters),
	}
	jsonData, err := json.Marshal(projected)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeInstanceStatus: failed to marshal stopped query", "err", err)
		return nil
	}
	reservations, _ := queryInstanceBucket(ctx, natsConn, "ec2.DescribeStoppedInstances", jsonData, accountID)
	var statuses []*ec2.InstanceStatus
	for _, res := range reservations {
		if res == nil {
			continue
		}
		for _, inst := range res.Instances {
			if inst == nil || inst.InstanceId == nil {
				continue
			}
			statuses = append(statuses, buildInstanceStatusFromInstance(inst, az))
		}
	}
	return filterStoppedStatuses(statuses, input.Filters, az)
}

// stoppedCompatibleFilters strips filters the stopped-instance handler would
// reject (its valid-filter map differs from DescribeInstanceStatus's).
func stoppedCompatibleFilters(filters []*ec2.Filter) []*ec2.Filter {
	if len(filters) == 0 {
		return nil
	}
	out := make([]*ec2.Filter, 0, len(filters))
	for _, f := range filters {
		if f == nil || f.Name == nil {
			continue
		}
		switch *f.Name {
		case "availability-zone", "instance-state-code":
			continue
		}
		out = append(out, f)
	}
	return out
}

// filterStoppedStatuses applies DescribeInstanceStatus-specific filters that
// could not be forwarded to the stopped handler.
func filterStoppedStatuses(in []*ec2.InstanceStatus, filters []*ec2.Filter, az string) []*ec2.InstanceStatus {
	if len(in) == 0 || len(filters) == 0 {
		return in
	}
	out := in[:0]
	for _, s := range in {
		keep := true
		for _, f := range filters {
			if f == nil || f.Name == nil {
				continue
			}
			switch *f.Name {
			case "availability-zone":
				if !filterValueMatches(f.Values, az) {
					keep = false
				}
			case "instance-state-code":
				code := ""
				if s.InstanceState != nil && s.InstanceState.Code != nil {
					code = strconv.FormatInt(*s.InstanceState.Code, 10)
				}
				if !filterValueMatches(f.Values, code) {
					keep = false
				}
			}
			if !keep {
				break
			}
		}
		if keep {
			out = append(out, s)
		}
	}
	return out
}

func filterValueMatches(values []*string, field string) bool {
	return slices.ContainsFunc(values, func(v *string) bool {
		return v != nil && *v == field
	})
}

func buildInstanceStatusFromInstance(inst *ec2.Instance, az string) *ec2.InstanceStatus {
	state := &ec2.InstanceState{Name: aws.String(ec2.InstanceStateNameStopped)}
	if inst.State != nil {
		if inst.State.Name != nil {
			state.Name = inst.State.Name
		}
		state.Code = inst.State.Code
	}

	return &ec2.InstanceStatus{
		AvailabilityZone: aws.String(az),
		InstanceId:       inst.InstanceId,
		InstanceState:    state,
		InstanceStatus:   &ec2.InstanceStatusSummary{Status: aws.String(notApplicable)},
		SystemStatus:     &ec2.InstanceStatusSummary{Status: aws.String(notApplicable)},
	}
}

// First-writer-wins by InstanceId, so a running fan-out entry naturally beats a
// stale stopped-KV entry during stop/start race windows.
func dedupStatuses(in []*ec2.InstanceStatus) []*ec2.InstanceStatus {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]*ec2.InstanceStatus, 0, len(in))
	for _, s := range in {
		if s == nil || s.InstanceId == nil {
			continue
		}
		id := *s.InstanceId
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, s)
	}
	return out
}
