package accountlifecycle

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ClusterNodes is the configured node set a teardown reaches. The two ID lists
// are different processes: a daemon on every node, a gateway only on nodes
// that run awsgw. They are named fields so one cannot be passed for the other.
type ClusterNodes struct {
	Expected   int
	DaemonIDs  []string
	GatewayIDs []string
}

// NewClusterEngine wires every reaper against a live cluster.
//
// The CLI and the admin API both build their engine here rather than each
// assembling its own list: a reaper registered on one surface and not the other
// would leave resources behind depending on how the teardown was started.
// The key-pair, placement-group and launch-template kinds have no reaper: the
// EC2-owned cleanup removes them.
func NewClusterEngine(
	ctx context.Context,
	nc *nats.Conn,
	nodes ClusterNodes,
	svc IAMBackend,
	buckets BucketStore,
	cleaner PlatformCleaner,
	options ...ClusterOption,
) (*Engine, error) {
	// Refused rather than skipped. A teardown missing its bucket reaper still
	// reports every stage drained and still deletes the account record, leaving
	// the tenant's objects behind with nothing able to attribute them to anyone.
	if buckets == nil {
		return nil, fmt.Errorf("teardown needs an object store to reap buckets with")
	}

	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("get JetStream context: %w", err)
	}

	parameters, err := ssm.OpenReaper(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("open SSM parameter store: %w", err)
	}

	names, err := iamdomain.NewAccountNameIndex(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("open account name index: %w", err)
	}

	// Absent when the cluster never enabled quotas, which is not a reason to
	// refuse a teardown: there is simply no counter to remove.
	usage, err := kvstore.GetOrCreateBucket(ctx, js, quota.KVBucketAccountUsage, 1)
	if err != nil {
		slog.WarnContext(ctx, "Teardown: quota usage bucket unavailable, its counter will not be removed", "err", err)
		usage = nil
	}

	// Managed services first: their teardown stops the tasks and releases the
	// ENIs riding on instances the EC2 reaper is about to terminate, and their
	// compute does not always belong to the tenant, so the instance reaper
	// cannot see it. Model endpoints are platform-owned and have no reaper.
	reapers := ECSReapers(nc)
	reapers = append(reapers, EKSReapers(nc)...)
	reapers = append(reapers, RDSReapers(nc)...)

	// Before EC2, and the order matters within each stage because the sort that
	// groups reapers by stage is stable. An endpoint service holds its gateway
	// load balancer, and load balancers and NAT gateways hold
	// the subnets, security groups and addresses EC2's reapers delete, and a
	// live spot request launches a replacement for anything already terminated.
	reapers = append(reapers, EndpointServiceReapers(nc)...)
	reapers = append(reapers, ELBv2Reapers(nc)...)
	reapers = append(reapers, EC2ExtraReapers(nc)...)
	reapers = append(reapers, TransitGatewayReapers(nc)...)
	reapers = append(reapers, EC2Reapers(nc, nodes.Expected, nodes.DaemonIDs)...)

	reapers = append(reapers, S3Reapers(buckets)...)
	reapers = append(reapers, ACMReapers(nc)...)
	reapers = append(reapers, SSMReapers(parameters)...)
	reapers = append(reapers, IAMReapers(svc)...)

	// Before the account counters and reservations: the seal must still be
	// able to find the account IAM holds as TERMINATING, which the account
	// record reaper does not remove.
	reapers = append(reapers, EC2AccountSettingsReapers(nc, nodes.DaemonIDs)...)
	// Independent of the EC2 seal: either failing keeps the account TERMINATING.
	reapers = append(reapers, QuotaOverrideSealReapers(nc, nodes.GatewayIDs)...)
	reapers = append(reapers, AccountReapers(svc, names, usage)...)

	// The record's participants that declare themselves run before every
	// legacy stage. One that is not bound yet adds no phase and no refusal.
	participants, err := ComposeParticipants(nc, recordDeclarations(ClassificationRecord()))
	if err != nil {
		return nil, fmt.Errorf("compose the record's participants: %w", err)
	}

	engine := NewEngine(NewIAMAccounts(svc), reapers...)
	engine.Participants = participants
	engine.ec2Inventory = newEC2PlatformInventoryClient(nc)
	// May be nil: a dry run needs no cleanup, and Teardown and Exercise refuse
	// to start without it.
	engine.Cleanup = cleaner
	for _, option := range options {
		option(engine)
	}
	return engine, nil
}

// ClusterOption binds an optional capability to the engine NewClusterEngine builds.
type ClusterOption func(*Engine)

// WithComputeCleanup binds the EC2 compute and storage cleanup. Teardown
// refuses to start without both, so an engine built without them can still
// answer a dry run but never deletes an account.
func WithComputeCleanup(compute ComputeStage, storage StorageStage) ClusterOption {
	return func(e *Engine) {
		e.Compute, e.Storage = compute, storage
	}
}
