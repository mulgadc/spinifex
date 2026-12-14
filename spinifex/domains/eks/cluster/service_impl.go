package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	eksv1 "github.com/mulgadc/spinifex/contracts/eks/v1"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/eks"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/bluebottle/pkg/auth"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/domains/eks/access"
	"github.com/mulgadc/spinifex/spinifex/domains/eks/addon"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/idempotency"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// SubnetVPCResolver resolves a subnet to its VPC ID and CIDR.
type SubnetVPCResolver interface {
	GetSubnetVPC(ctx context.Context, accountID, subnetID string) (vpcID string, err error)
	GetVPCCIDR(ctx context.Context, accountID, vpcID string) (cidr string, err error)
	GetSubnetAZ(ctx context.Context, accountID, subnetID string) (az string, err error)
}

// EKSServiceDeps wires the external collaborators EKSServiceImpl needs.
type EKSServiceDeps struct {
	Config         *config.Config
	NATSConn       *nats.Conn
	MasterKey      []byte
	GatewayBaseURL string
	Region         string
	HolderID       string

	// Leases is the per-cluster lease group, from NewClusterLeases.
	Leases *kvsync.LeaseGroup

	// InternalSuffix is the AWS-parity internal DNS suffix (e.g. spinifex.internal)
	// used to compose the worker's ECR registry host.
	InternalSuffix string

	// HostArchitecture is this node's ("arm64" or "x86_64"). It picks the
	// default node group type and a new cluster's control-plane architecture.
	HostArchitecture string

	// VPCResolver is true when guests have the VPC DNS shim at 169.254.169.253;
	// workers then resolve through it, otherwise through public resolvers.
	VPCResolver bool

	// RegistryHosts returns every gateway's ECR registry host:port as it appears
	// in a repositoryUri, local node first. Nil means only the parity name.
	RegistryHosts func() []string

	// Gateway broker config for the K3s server VM (SigV4 HTTPS to AWSGW).
	// SystemGatewayURL is the mgmt-reachable endpoint; GatewayCACert signs its TLS cert.
	SystemGatewayURL string
	SystemAccessKey  string
	SystemSecretKey  string
	GatewayCACert    string

	// SystemPredastoreURL is the mgmt-bridge-reachable predastore endpoint baked
	// into the CP VM's etcd-snapshot.env (SystemAccessKey/SystemSecretKey double
	// as the predastore SigV4 creds — same system credential used for the gateway).
	SystemPredastoreURL string

	// SnapshotStore lists/reads etcd snapshots from the eks-backups-system bucket
	// for restore-snapshot's latest-snapshot resolution. Nil disables that lookup
	// (callers must pass --snapshot explicitly).
	SnapshotStore objectstore.ObjectStore

	VPCSG     sgProvisioner
	VPCK3s    k3sVPCProvisioner
	VPCSubnet SubnetVPCResolver
	NLB       nlbProvisioner
	Instance  k3sInstanceLauncher
	Image     k3sAMIResolver
	EIP       eipProvisioner
	IGW       igwProvisioner
	Worker    WorkerLauncher

	// Volume lets purgeClusterInfra find EBS volumes the in-cluster CSI driver
	// provisioned for this cluster's PVCs, which the CP/nodegroup teardown never
	// touches. Nil disables the reclaim step.
	Volume csiVolumeReclaimer

	// LaunchTemplates resolves a nodegroup's launch template version so a worker
	// launches with the template's metadata options. Nil rejects a nodegroup
	// launch that names a template.
	LaunchTemplates launchTemplateVersionReader

	// IAM backs a nodegroup's node role with an instance profile so workers expose
	// the role over IMDS for the ECR credential provider. Nil disables the wiring
	// (workers launch without a profile and cannot pull from the internal ECR).
	// Tests set this directly; production prefers IAMProvider.
	IAM instanceProfileEnsurer

	// IAMProvider lazily resolves the IAM ensurer at cluster-launch time so it
	// cannot race the NATS KV backend at daemon startup. Preferred over IAM when
	// set; its concrete service satisfies instanceProfileEnsurer.
	IAMProvider func() iamdomain.SystemInstanceRoleEnsurer

	// VPCMgr / NATGW / RouteTable compose the managed control-plane VPC ("Set B")
	// from the real EC2 VPC-family APIs under the system account. The daemon
	// adapts its concrete VPC / NAT-gateway / route-table services onto these.
	VPCMgr     vpcProvisioner
	NATGW      natGatewayProvisioner
	RouteTable routeTableProvisioner

	// PlacementGroup reserves distinct hosts for HA control-plane spread;
	// Scheduler answers the capacity + placement fan-out the spread path needs.
	// The daemon wires the NATS implementations.
	PlacementGroup controlPlanePlacer
	Scheduler      HostScheduler

	// AddonInstaller delivers managed-addon manifests; nil defaults to the KV staging installer.
	AddonInstaller addon.Installer

	// CPControl lets the reconciler recover a wedged control-plane VM: describe
	// its state and restart it. Nil disables auto-restart (health is still
	// reflected). The daemon wires a NATS-backed impl whose DescribeInstances
	// fans out across every host and whose RecoverInstance restarts the CP on
	// its owning node whatever its state.
	CPControl cpInstanceController
}

// cpInstanceController is the narrow EC2 instance surface the EKS reconciler uses
// to recover a wedged control-plane VM. The daemon wires a NATS-backed impl:
// DescribeInstances fans out across all hosts so a CP on any node is observed;
// RecoverInstance restarts the CP on its owning node whatever its state — a live
// error/running owner in place via ec2.cmd.<id>, or a stopped instance rehydrated
// from the shared KV via ec2.start.
type cpInstanceController interface {
	DescribeInstances(input *ec2.DescribeInstancesInput, accountID string) (*ec2.DescribeInstancesOutput, error)
	RecoverInstance(instanceID, accountID string) error
	// StopInstance gracefully powers off a running CP so the restart path boots it
	// clean and the boot-time recovery agent applies a pending directive (the etcd
	// reset path).
	StopInstance(instanceID, accountID string) error
}

// cpControlAdapter binds a cpInstanceController + accountID to the reconciler's
// CPInstanceControl surface (whose InstanceState/StartInstance take no accountID
// — one reconciler serves one account).
type cpControlAdapter struct {
	ctl       cpInstanceController
	accountID string
}

var _ CPInstanceControl = cpControlAdapter{}

// InstanceState returns the CP instance's EC2 lifecycle state name, or an error
// if the instance is not visible to the account.
func (a cpControlAdapter) InstanceState(_ context.Context, instanceID string) (string, error) {
	out, err := a.ctl.DescribeInstances(&ec2.DescribeInstancesInput{
		InstanceIds: []*string{aws.String(instanceID)},
	}, a.accountID)
	if err != nil {
		return "", err
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			if aws.StringValue(inst.InstanceId) == instanceID && inst.State != nil {
				return aws.StringValue(inst.State.Name), nil
			}
		}
	}
	return "", fmt.Errorf("eks: control-plane instance %s not found", instanceID)
}

// StartInstance restarts a wedged CP via the instance service, which routes to
// the CP's owning node — recovering a live error/running owner in place or a
// stopped instance from the shared KV — and re-mounts the same root volume.
func (a cpControlAdapter) StartInstance(_ context.Context, instanceID string) error {
	return a.ctl.RecoverInstance(instanceID, a.accountID)
}

// StopInstance gracefully powers off a running CP (QMP system_powerdown) so the
// in-place restart path boots it clean and the on-VM recovery agent applies its
// pending directive — the etcd reset path. A graceful stop unmounts cleanly, so the
// next boot is not fsck-corrupted the way a hard reboot would leave it.
func (a cpControlAdapter) StopInstance(_ context.Context, instanceID string) error {
	return a.ctl.StopInstance(instanceID, a.accountID)
}

// WorkerLauncher is the narrow EC2 surface for launching nodegroup worker instances.
// Workers use the customer-owned RunInstances path (no ManagedBy tag, no mgmt NIC).
type WorkerLauncher interface {
	RunWorkerInstance(ctx context.Context, input *ec2.RunInstancesInput, accountID string) (*ec2.Reservation, error)
	// RunWorkerInstanceOnNode launches the worker on a specific host for nodegroup
	// host spread. An empty nodeID launches on the local node like RunWorkerInstance.
	RunWorkerInstanceOnNode(ctx context.Context, nodeID string, input *ec2.RunInstancesInput, accountID string) (*ec2.Reservation, error)
	TerminateWorkerInstances(ctx context.Context, instanceIDs []string, accountID string) error
	// LiveWorkerInstances returns the given workers not yet proven terminated or
	// absent. An undecidable answer is an error, never an empty list.
	LiveWorkerInstances(ctx context.Context, instanceIDs []string, accountID string) ([]string, error)
}

// iamEnsurer resolves the IAM ensurer, preferring the test-injected deps.IAM,
// then the lazy IAMProvider (built at launch time to dodge the daemon-startup
// NATS-KV race). Returns nil when neither yields a service, so callers fall back
// to static creds / skip the profile.
func (s *EKSServiceImpl) iamEnsurer() instanceProfileEnsurer {
	if s.deps.IAM != nil {
		return s.deps.IAM
	}
	if s.deps.IAMProvider != nil {
		if e := s.deps.IAMProvider(); e != nil {
			// The concrete service has the wider surface; the shared interface
			// stays narrow so other callers are not forced to grow it.
			if ep, ok := e.(instanceProfileEnsurer); ok {
				return ep
			}
		}
	}
	return nil
}

// instanceProfileEnsurer is the narrow IAM surface EKS needs to find-or-create the
// instance profile that fronts a nodegroup's node role. Real EKS creates this
// profile implicitly for a node role; Spinifex does the same at worker launch.
type instanceProfileEnsurer interface {
	GetInstanceProfile(accountID string, input *iam.GetInstanceProfileInput) (*iam.GetInstanceProfileOutput, error)
	CreateInstanceProfile(accountID string, input *iam.CreateInstanceProfileInput) (*iam.CreateInstanceProfileOutput, error)
	AddRoleToInstanceProfile(accountID string, input *iam.AddRoleToInstanceProfileInput) (*iam.AddRoleToInstanceProfileOutput, error)
	RemoveRoleFromInstanceProfile(accountID string, input *iam.RemoveRoleFromInstanceProfileInput) (*iam.RemoveRoleFromInstanceProfileOutput, error)
	DeleteInstanceProfile(accountID string, input *iam.DeleteInstanceProfileInput) (*iam.DeleteInstanceProfileOutput, error)

	// Role find-or-create surface for the system-managed control-plane role.
	// Unlike worker node roles (customer-supplied), the k3s server role is
	// created by Spinifex with the IMDS-scoped gateway permissions it needs.
	GetRole(accountID string, input *iam.GetRoleInput) (*iam.GetRoleOutput, error)
	CreateRole(accountID string, input *iam.CreateRoleInput) (*iam.CreateRoleOutput, error)
	PutRolePolicy(accountID string, input *iam.PutRolePolicyInput) (*iam.PutRolePolicyOutput, error)
}

// eipProvisioner is the narrow EIP surface for allocating a CP VM egress IP.
type eipProvisioner interface {
	AllocateAddress(ctx context.Context, input *ec2.AllocateAddressInput, accountID string) (*ec2.AllocateAddressOutput, error)
	ReleaseAddress(ctx context.Context, input *ec2.ReleaseAddressInput, accountID string) (*ec2.ReleaseAddressOutput, error)
}

// csiVolumeReclaimer is the narrow EC2 volume surface purgeClusterInfra needs
// to find EBS volumes the in-cluster CSI driver provisioned for this cluster's
// PVCs. Nil disables the reclaim step (CSI-provisioned volumes go unreported,
// matching today's behavior).
type csiVolumeReclaimer interface {
	DescribeVolumes(ctx context.Context, input *ec2.DescribeVolumesInput, accountID string) (*ec2.DescribeVolumesOutput, error)
}

// EKSServiceImpl is the daemon-side EKSService implementation.
type EKSServiceImpl struct {
	deps     EKSServiceDeps
	leases   *kvsync.LeaseGroup
	registry *ReconcilerRegistry
	owner    *access.Owner

	mu       sync.Mutex
	bgCtx    context.Context
	bgCancel context.CancelFunc

	// launchWG tracks in-flight async create launches for test determinism (WaitLaunches).
	launchWG sync.WaitGroup
	// launchStepHook, when set by a test, runs at named points in the launch.
	launchStepHook func(step string)
	// launchHeartbeatEvery is how often a running launch refreshes its record's
	// LaunchHeartbeat; launchStaleAfter is how old a heartbeat may be before the
	// teardown stops waiting for the launch. Tests inject small values.
	launchHeartbeatEvery time.Duration
	launchStaleAfter     time.Duration

	// teardownRunning holds the clusters this process is tearing down, the
	// in-process gate the teardown lease cannot provide; teardownWG tracks them.
	teardownMu      sync.Mutex
	teardownRunning map[string]struct{}
	teardownWG      sync.WaitGroup
	// noDeleteKick, set by tests, leaves a nodegroup delete to the reaper sweep.
	noDeleteKick bool
	// workersEndWait and workersEndPoll bound how long one delete pass waits for
	// ended workers to be proven gone; zero means the defaults.
	workersEndWait time.Duration
	workersEndPoll time.Duration
	// passTimeoutOverride, when set by a test, replaces teardownPassTimeout.
	passTimeoutOverride time.Duration
	// teardownKV, when set by a test, replaces the converger's account bucket.
	teardownKV func(ctx context.Context, accountID string) (jetstream.KeyValue, error)

	// bootstraps cancels the bootstrap subscribers this process runs, by cluster.
	bootstrapMu sync.Mutex
	bootstraps  map[string]*bootstrapRun

	// baseDomain is the northstar default_domain; "" disables endpoint DNS naming
	// (the cluster then publishes its bare IP:port endpoint as before).
	baseDomain string

	// nodegroupReadyTimeout / nodegroupReadyPoll bound how long launchNodegroupInfra
	// waits for its workers to register Ready before marking the nodegroup
	// CREATE_FAILED. Tests inject small values.
	nodegroupReadyTimeout time.Duration
	nodegroupReadyPoll    time.Duration

	// workerLaunchRetryTimeout / workerLaunchRetryBackoff bound how long
	// launchNodegroupInfra retries a shortfall (a worker RunInstances call that
	// failed, e.g. a transient QMP timeout or host capacity pressure) before
	// giving up and marking the nodegroup CREATE_FAILED. Tests inject small values.
	workerLaunchRetryTimeout time.Duration
	workerLaunchRetryBackoff time.Duration
	// workerLaunchMaxAttempts, when positive, also caps the shortfall retries by
	// attempt count so tests stay deterministic; zero leaves only the deadline.
	workerLaunchMaxAttempts int

	// spawnScanRetryBackoff paces the boot-time reconciler re-scan when JetStream
	// enumeration is still catching up. Tests inject a small value.
	spawnScanRetryBackoff time.Duration

	// clusterTokenOnce lazily binds clusterTokenStore to this instance's
	// NATSConn on first CreateCluster ClientRequestToken use.
	clusterTokenOnce  sync.Once
	clusterTokenStore *ClusterTokenStore
	clusterTokenErr   error
}

var _ EKSService = (*EKSServiceImpl)(nil)

// WaitLaunches blocks until all async create launches finish. Intended for tests.
func (s *EKSServiceImpl) WaitLaunches() { s.launchWG.Wait() }

const defaultK8sVersion = "1.32"

// A running launch heartbeats every 20 s; one silent for 90 s is taken as
// crashed, so the teardown waits for a live launch and not for a dead one.
const (
	defaultLaunchHeartbeatEvery = 20 * time.Second
	defaultLaunchStaleAfter     = 90 * time.Second
)

// NewEKSServiceImpl initialises EKSServiceImpl, wiring the lease group and reconciler registry.
func NewEKSServiceImpl(deps EKSServiceDeps) (*EKSServiceImpl, error) {
	if err := addon.ValidateCatalog(); err != nil {
		return nil, fmt.Errorf("eks: validate add-on catalog: %w", err)
	}
	if deps.NATSConn == nil {
		return nil, errors.New("eks: NewEKSServiceImpl nil NATSConn")
	}
	if deps.Leases == nil {
		return nil, errors.New("eks: NewEKSServiceImpl nil Leases")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &EKSServiceImpl{
		deps:                     deps,
		leases:                   deps.Leases,
		registry:                 NewReconcilerRegistry(),
		owner:                    access.New(deps.Region),
		bgCtx:                    ctx,
		bgCancel:                 cancel,
		baseDomain:               dns.ResolveBaseDomain(deps.Config),
		nodegroupReadyTimeout:    defaultNodegroupReadyTimeout,
		nodegroupReadyPoll:       defaultNodegroupReadyPoll,
		workerLaunchRetryTimeout: defaultWorkerLaunchRetryTimeout,
		workerLaunchRetryBackoff: defaultWorkerLaunchRetryBackoff,
		spawnScanRetryBackoff:    defaultSpawnScanRetryBackoff,
		launchHeartbeatEvery:     defaultLaunchHeartbeatEvery,
		launchStaleAfter:         defaultLaunchStaleAfter,
	}, nil
}

// Shutdown stops the per-cluster reconciler goroutines and cancels every
// background bootstrap goroutine. Safe to call multiple times.
func (s *EKSServiceImpl) Shutdown() {
	s.mu.Lock()
	cancel := s.bgCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.registry.StopAll()
}

// SpawnRegisteredReconcilers resumes reconciler goroutines for all CREATING/ACTIVE
// clusters on daemon boot. JetStream bucket/key enumeration is eventually
// consistent, so the scan is retried until the observed cluster count stops
// growing across two passes (Spawn is idempotent, so re-runs only pick up
// stragglers a lagging enumeration first missed), capped to return promptly on a
// genuinely empty daemon.
func (s *EKSServiceImpl) SpawnRegisteredReconcilers() error {
	if !s.depsReadyForOrchestration() {
		slog.Debug("SpawnRegisteredReconcilers: deps not ready, skipping")
		return nil
	}
	js, err := jetstream.New(s.deps.NATSConn)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	prev := -1
	var scanErr error
	for attempt := range spawnScanMaxAttempts {
		observed, err := s.spawnRegisteredReconcilersScan(s.bgCtx, js)
		switch {
		// A failed enumeration is not a settled one. Reading an unreachable
		// JetStream as "no clusters" would leave every cluster without its
		// reconciler until the next daemon restart, so the pass is retried and the
		// last failure surfaces to the caller.
		case err != nil:
			slog.Warn("SpawnRegisteredReconcilers: scan failed", "attempt", attempt, "err", err)
		case observed <= prev:
			return nil
		default:
			prev = observed
		}
		scanErr = err
		if attempt < spawnScanMaxAttempts-1 {
			time.Sleep(s.spawnScanRetryBackoff)
		}
	}
	return scanErr
}

// spawnRegisteredReconcilersScan runs one enumeration pass and resumes reconcilers
// for every CREATING/ACTIVE cluster it can see, returning the count observed so the
// caller can detect when a lagging JetStream enumeration has settled. An
// incomplete enumeration is reported rather than counted, so a truncated pass is
// never mistaken for a settled one.
func (s *EKSServiceImpl) spawnRegisteredReconcilersScan(ctx context.Context, js jetstream.JetStream) (int, error) {
	names, err := accountBucketNames(ctx, s.deps.NATSConn)
	if err != nil {
		return 0, fmt.Errorf("enumerate account buckets: %w", err)
	}
	observed := 0
	for _, name := range names {
		accountID := strings.TrimPrefix(name, KVBucketEKSAccountPrefix)
		acctKV, err := js.KeyValue(ctx, name)
		if err != nil {
			slog.Warn("SpawnRegisteredReconcilers: open bucket failed", "bucket", name, "err", err)
			continue
		}
		clusters, err := listClusterNames(ctx, acctKV)
		if err != nil {
			slog.Warn("SpawnRegisteredReconcilers: list clusters failed", "bucket", name, "err", err)
			continue
		}
		for _, cluster := range clusters {
			meta, err := GetClusterMeta(ctx, acctKV, cluster)
			if err != nil {
				continue
			}
			if meta.Status != ClusterStatusCreating && meta.Status != ClusterStatusActive {
				continue
			}
			observed++
			// Reclaim any nodegroup workers stranded by the restart: a launch that
			// was in flight when the prior process died left a CREATING (or
			// partially-launched CREATE_FAILED) record whose workers nothing else
			// will ever terminate.
			s.reclaimOrphanedNodegroups(ctx, accountID, acctKV, cluster)
			// Re-subscribe to missing artifacts; K3s publishes each one-shot message once.
			if meta.Status == ClusterStatusCreating {
				if pending := BootstrapPendingKinds(ctx, acctKV, cluster, meta); len(pending) > 0 {
					slog.Info("SpawnRegisteredReconcilers: resuming bootstrap",
						"cluster", cluster, "pending", pending)
					s.spawnBootstrap(accountID, cluster, acctKV, pending)
				}
			}
			s.spawnReconciler(accountID, cluster, meta)
		}
	}
	return observed, nil
}

func (s *EKSServiceImpl) depsReadyForOrchestration() bool {
	return len(s.missingOrchestrationDeps()) == 0
}

// requireOrchestrationDeps returns ServiceUnavailable with missing deps logged when orchestration is not wired.
func (s *EKSServiceImpl) requireOrchestrationDeps(op string) error {
	missing := s.missingOrchestrationDeps()
	if len(missing) == 0 {
		return nil
	}
	slog.Error("EKS orchestration deps not ready", "op", op, "missing", missing)
	return errors.New(awserrors.ErrorServiceUnavailable)
}

// missingOrchestrationDeps returns names of unset orchestration deps.
func (s *EKSServiceImpl) missingOrchestrationDeps() []string {
	var missing []string
	if s.deps.VPCSG == nil {
		missing = append(missing, "VPCSG")
	}
	if s.deps.VPCK3s == nil {
		missing = append(missing, "VPCK3s")
	}
	if s.deps.VPCSubnet == nil {
		missing = append(missing, "VPCSubnet")
	}
	if s.deps.NLB == nil {
		missing = append(missing, "NLB")
	}
	if s.deps.Instance == nil {
		missing = append(missing, "Instance")
	}
	if s.deps.Image == nil {
		missing = append(missing, "Image")
	}
	if s.deps.EIP == nil {
		missing = append(missing, "EIP")
	}
	if s.deps.Worker == nil {
		missing = append(missing, "Worker")
	}
	if s.deps.PlacementGroup == nil {
		missing = append(missing, "PlacementGroup")
	}
	if s.deps.Scheduler == nil {
		missing = append(missing, "Scheduler")
	}
	if len(s.deps.MasterKey) == 0 {
		missing = append(missing, "MasterKey")
	}
	// IAM is built from MasterKey but can stay nil when its KV backend was not
	// ready at boot. Gate on the resolved ensurer (deps.IAM or the lazy
	// IAMProvider) so a node without it rejects nodegroup orchestration instead
	// of launching workers with no instance profile (no IMDS role, so the
	// load-balancer controller cannot create an ALB).
	if s.iamEnsurer() == nil {
		missing = append(missing, "IAM")
	}
	if s.deps.GatewayBaseURL == "" {
		missing = append(missing, "GatewayBaseURL")
	}
	if s.deps.Region == "" {
		missing = append(missing, "Region")
	}
	if s.deps.HolderID == "" {
		missing = append(missing, "HolderID")
	}
	return missing
}

// --- Cluster ---

// logCreateErr logs a CreateCluster step failure at ERROR and returns it wrapped with the stage name.
func logCreateErr(name, accountID, stage string, err error) error {
	slog.Error("CreateCluster: "+stage+" failed", "cluster", name, "accountID", accountID, "err", err)
	return fmt.Errorf("%s: %w", stage, err)
}

func (s *EKSServiceImpl) CreateCluster(ctx context.Context, input *eks.CreateClusterInput, accountID, callerPrincipalARN string) (*eks.CreateClusterOutput, error) {
	if err := s.requireOrchestrationDeps("CreateCluster"); err != nil {
		return nil, err
	}
	if err := validateCreateClusterInput(input, accountID); err != nil {
		return nil, err
	}
	name := aws.StringValue(input.Name)
	subnetIDs := aws.StringValueSlice(input.ResourcesVpcConfig.SubnetIds)

	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return nil, logCreateErr(name, accountID, "account bucket", err)
	}

	// ClientRequestToken idempotency, mirroring the EC2 RunInstances ClientToken
	// pattern: same token + identical params replays the in-progress/created
	// cluster; same token + different params is IdempotentParameterMismatch. A
	// distinct token reusing the same cluster name still hits claimClusterName's
	// atomic claim below and gets ResourceInUse — this only short-circuits true
	// duplicates, so it must resolve before that claim ever runs.
	token := aws.StringValue(input.ClientRequestToken)
	var tokenStore *ClusterTokenStore
	var tokenHash string
	if token != "" {
		tokenStore, err = s.getClusterTokenStore(ctx)
		if err != nil {
			return nil, logCreateErr(name, accountID, "client token store", err)
		}
		tokenHash = clusterTokenParamHash(input)
		replayName, owned, cerr := tokenStore.Claim(ctx, accountID, token, tokenHash)
		if cerr != nil {
			if errors.Is(cerr, idempotency.ErrParamMismatch) {
				return nil, errors.New(awserrors.ErrorIdempotentParameterMismatch)
			}
			return nil, logCreateErr(name, accountID, "client token claim", cerr)
		}
		if !owned {
			// A finalized record always carries the name; without one there is
			// nothing to replay and re-creating would defeat the token.
			if replayName == nil {
				return nil, logCreateErr(name, accountID, "client token replay",
					errors.New("token record carries no cluster name"))
			}
			replayMeta, gerr := GetClusterMeta(ctx, acctKV, *replayName)
			if gerr != nil {
				return nil, logCreateErr(name, accountID, "client token replay", gerr)
			}
			return &eks.CreateClusterOutput{Cluster: clusterMetaToAWS(replayMeta)}, nil
		}
	}

	vpcID, err := s.deps.VPCSubnet.GetSubnetVPC(ctx, accountID, subnetIDs[0])
	if err != nil {
		if tokenStore != nil {
			tokenStore.Abort(ctx, accountID, token)
		}
		// Subnet resolve failure is a client fault (bad/foreign subnet).
		slog.ErrorContext(ctx, "CreateCluster: resolve subnet VPC failed",
			"cluster", name, "accountID", accountID, "subnet", subnetIDs[0], "err", err)
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	region := s.deps.Region
	clusterARN := resourcearn.FormatEKSCluster(region, accountID, name)

	publicAccess, privateAccess := endpointAccess(input.ResourcesVpcConfig)
	publicCidrs := publicAccessCidrs(input.ResourcesVpcConfig, publicAccess)
	bootstrapAdmin := bootstrapCreatorAdmin(input)

	meta := &ClusterMeta{
		Name:    name,
		Arn:     clusterARN,
		Status:  ClusterStatusCreating,
		Version: deref(input.Version, defaultK8sVersion),
		RoleArn: aws.StringValue(input.RoleArn),
		ResourcesVpcConfig: &ClusterVpcConfig{
			SubnetIds: subnetIDs,
			// Caller-supplied additional SGs only; never the platform's own
			// primary SGs (those project separately as clusterSecurityGroupId).
			SecurityGroupIds:      aws.StringValueSlice(input.ResourcesVpcConfig.SecurityGroupIds),
			VpcId:                 vpcID,
			EndpointPublicAccess:  publicAccess,
			EndpointPrivateAccess: privateAccess,
			PublicAccessCidrs:     publicCidrs,
		},
		KubernetesNetworkConfig:                 clusterNetworkConfigFromInput(input.KubernetesNetworkConfig),
		BootstrapClusterCreatorAdminPermissions: &bootstrapAdmin,
		AuthenticationMode:                      requestedAuthenticationMode(input),
		UpgradePolicy:                           clusterUpgradePolicyFromInput(input.UpgradePolicy),
		Logging:                                 clusterLoggingFromInput(input.Logging),
		Tags:                                    aws.StringValueMap(input.Tags),
		CreatedAt:                               time.Now().UTC(),
		LaunchOwner:                             s.launchOwnerID(),
		LaunchHeartbeat:                         time.Now().UTC(),
	}
	// Claim the cluster name before any launching; duplicate/retry handlers lose the claim.
	if err := s.claimClusterName(ctx, accountID, acctKV, meta); err != nil {
		if tokenStore != nil {
			tokenStore.Abort(ctx, accountID, token)
		}
		return nil, err
	}

	// Respond CREATING immediately; run the slow launch on a background goroutine.
	// The goroutine owns meta from here on — do not touch it after this point.
	out := &eks.CreateClusterOutput{Cluster: clusterMetaToAWS(meta)}
	if tokenStore != nil {
		if ferr := tokenStore.Finalize(ctx, accountID, token, tokenHash, name); ferr != nil {
			// The create itself succeeded; a finalize failure only weakens future
			// dedup for this token, so it must not fail the request.
			slog.WarnContext(ctx, "CreateCluster: failed to finalize client-request-token record",
				"cluster", name, "err", ferr)
		}
	}
	// The launch outlives the request, so it runs on its own background context
	// rather than the caller's, which is cancelled once this reply is written.
	launchCtx := context.Background()
	s.launchWG.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				s.failClusterLaunch(launchCtx, acctKV, name, accountID, meta, "launch panic", fmt.Errorf("%v", r))
			}
		}()
		s.launchClusterInfra(launchCtx, clusterLaunchCtx{
			accountID:          accountID,
			callerPrincipalARN: callerPrincipalARN,
			name:               name,
			region:             region,
			subnetIDs:          subnetIDs,
			vpcID:              vpcID,
			publicAccess:       publicAccess,
			privateAccess:      privateAccess,
			publicCidrs:        publicCidrs,
			input:              input,
			meta:               meta,
			acctKV:             acctKV,
		})
	})
	return out, nil
}

// dedupSubnetsByAZ resolves each subnet's AZ and keeps the first subnet per AZ,
// preserving input order. AWS ALB rejects two subnets in the same AZ, so the
// alb IngressClassParams must carry at most one per AZ; the ALBSingleSubnet gate
// then relaxes the minimum to one. A resolve error drops that subnet (and logs),
// leaving an empty result that falls back to LBC tag auto-discovery.
func dedupSubnetsByAZ(ctx context.Context, resolver SubnetVPCResolver, accountID string, subnetIDs []string) []string {
	if resolver == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(subnetIDs))
	out := make([]string, 0, len(subnetIDs))
	for _, id := range subnetIDs {
		az, err := resolver.GetSubnetAZ(ctx, accountID, id)
		if err != nil || az == "" {
			slog.Warn("dedupSubnetsByAZ: skip subnet, AZ unresolved", "subnet", id, "err", err)
			continue
		}
		if _, ok := seen[az]; ok {
			continue
		}
		seen[az] = struct{}{}
		out = append(out, id)
	}
	return out
}

// clusterLaunchCtx carries the inputs the asynchronous control-plane launch
// needs, captured at the end of CreateCluster's fast (claim) phase.
type clusterLaunchCtx struct {
	accountID          string
	callerPrincipalARN string
	name               string
	region             string
	subnetIDs          []string
	vpcID              string
	publicAccess       bool
	privateAccess      bool
	publicCidrs        []string
	input              *eks.CreateClusterInput
	meta               *ClusterMeta
	acctKV             jetstream.KeyValue
}

// failClusterLaunch records an asynchronous control-plane launch failure: it
// marks the cluster FAILED (with reason, so DescribeCluster surfaces the cause
// and the 267.3 reclaim path can recreate cleanly) and logs the stage. The
// launch runs after the CREATING response was already sent, so a failure can
// only surface as status, never as the CreateCluster return value.
func (s *EKSServiceImpl) failClusterLaunch(ctx context.Context, kv jetstream.KeyValue, name, accountID string, meta *ClusterMeta, stage string, err error) {
	if s.launchSuperseded(ctx, kv, name, accountID, meta, err) {
		return
	}
	_ = logCreateErr(name, accountID, stage, err)
	// Release any billable infra already provisioned this launch (LB VM + its
	// associated EIP, egress EIP, NLB, CP VMs, OIDC) so a failed create never
	// strands resources. Cluster names are unique, so the same-name reclaim that
	// would otherwise purge a FAILED attempt never fires — without this, the
	// internet-facing LB VM's EIP leaks permanently. Operate on the in-memory
	// meta: a failure in PutClusterMeta itself leaves the freshest refs only
	// here, not in the KV record. Best-effort; the FAILED status is recorded
	// regardless; the meta is kept for DescribeCluster and the reclaim.
	if meta != nil {
		if perr := s.purgeClusterInfra(ctx, accountID, name, meta, kv); perr != nil {
			slog.WarnContext(ctx, "failClusterLaunch: infra purge incomplete", "cluster", name, "stage", stage, "err", perr)
		}
	}
	if mErr := MarkClusterFailed(ctx, kv, name, stage+": "+err.Error()); mErr != nil && !errors.Is(mErr, ErrClusterNotFound) {
		slog.WarnContext(ctx, "launchClusterInfra: MarkClusterFailed failed", "cluster", name, "err", mErr)
	}
}

// launchSuperseded stops a launch that no longer owns its record, and makes
// sure what it built is still owned by something. A DELETING record has the
// launch's refs and the teardown owns them. A removed record is recreated as
// DELETING with those refs, so the teardown and its reaper own them too. A
// record that now belongs to a newer cluster gets nothing: the launch releases
// only the instances it launched itself, by ID, never anything found by name.
func (s *EKSServiceImpl) launchSuperseded(ctx context.Context, kv jetstream.KeyValue, name, accountID string, meta *ClusterMeta, err error) bool {
	if meta == nil {
		return false
	}
	if !errors.Is(err, errLaunchSuperseded) {
		err = persistLaunchMeta(ctx, kv, meta)
		if !errors.Is(err, errLaunchSuperseded) {
			return false
		}
	}
	slog.InfoContext(ctx, "launchClusterInfra: stopping, the cluster no longer owns its record",
		"cluster", name, "accountID", accountID, "reason", err)
	switch {
	case errors.Is(err, ErrClusterNotFound):
		if s.adoptLaunchForTeardown(ctx, kv, accountID, meta) {
			return true
		}
		s.releaseLaunchInstances(ctx, kv, accountID, meta)
	case errors.Is(err, errLaunchNewGeneration):
		s.releaseLaunchInstances(ctx, kv, accountID, meta)
	}
	return true
}

// launchOwnerID names this process as a launch owner in the record.
func (s *EKSServiceImpl) launchOwnerID() string {
	if s.deps.HolderID != "" {
		return s.deps.HolderID
	}
	return "local"
}

// heartbeatLaunch refreshes the record's LaunchHeartbeat while the launch runs,
// so the teardown of a cluster deleted mid-launch waits for the launch to hand
// its refs over. A record that is DELETING, gone or a newer cluster's cancels
// the launch, which then stops at its next step. The returned func stops it.
func (s *EKSServiceImpl) heartbeatLaunch(ctx context.Context, cancel context.CancelFunc, kv jetstream.KeyValue, meta *ClusterMeta) func() {
	name, owner, createdAt, arn := meta.Name, meta.LaunchOwner, meta.CreatedAt, meta.Arn
	every := s.launchHeartbeatEvery
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if every <= 0 {
			<-done
			return
		}
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			stop := false
			err := casUpdateMeta(ctx, kv, name, func(m *ClusterMeta) bool {
				stop = false
				if !m.CreatedAt.Equal(createdAt) || m.Arn != arn || m.LaunchOwner != owner || m.Status != ClusterStatusCreating {
					stop = true
					return false
				}
				m.LaunchHeartbeat = time.Now().UTC()
				return true
			})
			if stop || errors.Is(err, ErrClusterNotFound) {
				cancel()
				return
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

// endLaunch clears the record's launch owner when the launch returns, by
// whatever path. A record that is DELETING by then was waiting for this
// launch, so its teardown is started now rather than at the next sweep.
func (s *EKSServiceImpl) endLaunch(kv jetstream.KeyValue, accountID string, meta *ClusterMeta) {
	ctx := context.WithoutCancel(s.bgCtx)
	deleting := false
	err := casUpdateMeta(ctx, kv, meta.Name, func(m *ClusterMeta) bool {
		deleting = m.Status == ClusterStatusDeleting
		if !sameGeneration(m, meta) {
			deleting = false
			return false
		}
		return clearLaunchOwner(m)
	})
	if err != nil && !errors.Is(err, ErrClusterNotFound) {
		slog.WarnContext(ctx, "launchClusterInfra: clear launch owner", "cluster", meta.Name, "err", err)
	}
	if deleting {
		s.startTeardown(accountID, meta.Name)
	}
}

// adoptLaunchForTeardown recreates a removed record as DELETING with the
// launch's refs and hands it to the teardown. It reports false if the name was
// claimed again first.
func (s *EKSServiceImpl) adoptLaunchForTeardown(ctx context.Context, kv jetstream.KeyValue, accountID string, meta *ClusterMeta) bool {
	rec := *meta
	rec.Status = ClusterStatusDeleting
	rec.StatusReason = ""
	rec.DeletingSince = time.Now().UTC()
	rec.DeleteReapAttempts = 0
	rec.LastDeleteReapAttempt = time.Time{}
	rec.DeleteReapExhausted = false
	rec.LastDeleteReapError = ""
	rec.DeleteFailedStep = ""
	rec.LaunchOwner = ""
	data, err := json.Marshal(&rec)
	if err != nil {
		return false
	}
	if _, err := kv.Create(ctx, ClusterMetaKey(meta.Name), data); err != nil {
		if !errors.Is(err, jetstream.ErrKeyExists) {
			slog.WarnContext(ctx, "launchClusterInfra: record the overtaken launch for teardown", "cluster", meta.Name, "err", err)
		}
		return false
	}
	s.startTeardown(accountID, meta.Name)
	return true
}

// releaseLaunchInstances terminates the control-plane instances this launch
// started that the record now under its name does not own. Instances are the
// only refs unique to one launch; name-keyed resources (load balancer, CP VPC,
// security groups) belong to whoever holds the name and are left to it.
func (s *EKSServiceImpl) releaseLaunchInstances(ctx context.Context, kv jetstream.KeyValue, accountID string, meta *ClusterMeta) {
	current, _ := GetClusterMeta(ctx, kv, meta.Name)
	infraAcct := accountID
	if meta.ManagedCPVPC != nil {
		infraAcct = awsidentifiers.GlobalAccountID
	}
	for _, cp := range controlPlaneTeardownNodes(meta) {
		if current != nil && current.IsControlPlaneMember(cp.InstanceID) {
			continue
		}
		if err := TerminateK3sServerVM(ctx, s.deps.VPCK3s, s.deps.Instance, infraAcct, cp.InstanceID, cp.ENIID); err != nil {
			slog.WarnContext(ctx, "launchClusterInfra: release overtaken control-plane instance", "cluster", meta.Name,
				"instanceId", cp.InstanceID, "err", err)
		}
	}
}

// launchClusterInfra is CreateCluster's slow phase (SGs, NLB, OIDC, CP VMs, egress, bootstrap).
// Runs on a background goroutine; every failure marks the cluster FAILED.
func (s *EKSServiceImpl) launchClusterInfra(ctx context.Context, lc clusterLaunchCtx) {
	accountID := lc.accountID
	callerPrincipalARN := lc.callerPrincipalARN
	name := lc.name
	region := lc.region
	publicAccess := lc.publicAccess
	privateAccess := lc.privateAccess
	publicCidrs := lc.publicCidrs
	input := lc.input
	meta := lc.meta
	acctKV := lc.acctKV

	ctx, cancel := context.WithCancel(ctx)
	stopHeartbeat := s.heartbeatLaunch(ctx, cancel, acctKV, meta)
	defer s.endLaunch(acctKV, accountID, meta)
	defer stopHeartbeat()

	// Build the managed control-plane VPC ("Set B") under the system account: the
	// AWS-managed-account analogue the customer never provisions. The
	// internet-facing NLB lives in its public subnet and the control-plane VM(s)
	// in its private subnet, so the NLB→CP hop is in-VPC (unaffected by the
	// private-subnet egress drop) and the private CP egresses via the NAT gateway
	// (DNS + docker.io image pulls). Composed from the real EC2 VPC-family APIs,
	// so the per-subnet egress policies are wired by the topology subscribers.
	sysAcct := awsidentifiers.GlobalAccountID
	cpRefs, err := EnsureClusterCPVPC(ctx, s.cpVPCDeps(), sysAcct, name, region, cpVPCPrivateSubnetCount)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure managed CP VPC", err)
		return
	}
	meta.ManagedCPVPC = managedCPVPCFromRefs(cpRefs)
	// Persist the CP VPC refs before any further fallible step so teardown can
	// reclaim the VPC/subnets/IGW/NAT GW even if the launch fails after here.
	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist managed CP VPC", err)
		return
	}

	cpSG, _, err := EnsureClusterSGs(ctx, s.deps.VPCSG, sysAcct, name, cpRefs.VpcID)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure cluster SGs", err)
		return
	}

	// The NLB's backing LB VM forwards the published endpoint to the apiserver
	// from inside the CP VPC, so the control-plane SG must admit that hop (CP VPC
	// CIDR) or the NLB target stays unhealthy and the endpoint never serves.
	if err := EnsureControlPlaneIngress(ctx, s.deps.VPCSG, sysAcct, cpSG, cpRefs.VpcCIDR); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure control-plane ingress", err)
		return
	}
	// HA control planes run servers 2..N as join servers whose embedded etcd must
	// peer with the quorum; without these self-referencing CP-SG rules a join
	// registers but its etcd never replicates, so the node never reports Ready.
	if err := EnsureControlPlaneHAIngress(ctx, s.deps.VPCSG, sysAcct, cpSG); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure control-plane HA ingress", err)
		return
	}

	// The customer-facing cluster security group lives in the caller's own VPC,
	// not the system-managed CP VPC above, so the tenant's own
	// DescribeSecurityGroups resolves it. Workers and the private-endpoint ENI
	// carry it. Idempotent with the nodegroup launch, which finds it by tag.
	custClusterSG, err := EnsureClusterSG(ctx, s.deps.VPCSG, accountID, name, lc.vpcID)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure customer-vpc cluster SG", err)
		return
	}
	meta.ResourcesVpcConfig.ClusterSecurityGroupId = custClusterSG
	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist cluster security group id", err)
		return
	}

	// Private endpoint: when private access is on, give the cluster NLB a
	// customer-VPC (Set A) front-end so in-VPC workers + kubectl reach the control
	// plane without the public hairpin / NAT GW egress. Provision the customer-
	// account ENI (admitted by a customer-VPC SG on :443) before the NLB + CP VMs so
	// its IP is a known cert SAN, then thread it onto the LB VM as a cross-account
	// extra NIC. Persist its refs immediately so teardown reclaims them on any later
	// failure. nginx(L4) on the LB VM binds all addresses, so it answers the Set A
	// NIC and proxies to the CP target group with no data-plane change.
	var crossAccountENIs []systeminstance.ExtraENIInput
	if privateAccess {
		pe, perr := EnsurePrivateEndpointENI(ctx, s.deps.VPCK3s, s.deps.VPCSG, s.deps.VPCSubnet, accountID, name, lc.subnetIDs[0], lc.vpcID, custClusterSG)
		if perr != nil {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure private endpoint ENI", perr)
			return
		}
		meta.PrivateEndpointENIID = pe.ENIID
		meta.PrivateEndpointIP = pe.ENIIP
		if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist private endpoint refs", err)
			return
		}
		crossAccountENIs = []systeminstance.ExtraENIInput{{
			ENIID:     pe.ENIID,
			ENIMac:    pe.ENIMac,
			ENIIP:     pe.ENIIP,
			SubnetID:  lc.subnetIDs[0],
			AccountID: accountID,
		}}
	}

	// The cluster NLB lives in the CP VPC public subnet. publicAccess selects the
	// scheme (internet-facing external-pool IP vs internal VPC IP); the CP VPC IGW
	// (attached by EnsureClusterCPVPC) makes an internet-facing front-end IP
	// answerable on the wire.
	nlb, err := EnsureClusterNLB(ctx, s.deps.NLB, sysAcct, accountID, name, []string{cpRefs.PublicSubnetID}, publicAccess, publicCidrs, crossAccountENIs)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "ensure cluster NLB", err)
		return
	}
	// Endpoint resolution: resolve the reachable front-end IP. With public
	// access on (public-only or public+private) that is the NLB's public front-end
	// IP. A private-only cluster uses its Set A private endpoint instead — the
	// internal NLB's Set B IP is unreachable from the customer VPC.
	if publicAccess {
		meta.EndpointIP = nlb.FrontendIP
	} else {
		meta.EndpointIP = meta.PrivateEndpointIP
	}
	// With northstar configured, publish an account-qualified DNS endpoint
	// ({cluster}.{accountID}.{region}.eks.{baseDomain}) that resolves to EndpointIP
	// and is SANed on the apiserver cert (below), so TLS validates. Without northstar
	// the bare IP endpoint is published as before. Workers still join by IP
	// (clusterJoinEndpoint), so cluster bring-up never waits on DNS propagation —
	// only external SDK/kubectl clients use the name.
	meta.EndpointDNSName = ""
	if s.baseDomain != "" {
		meta.EndpointDNSName = dns.EKSName(name, accountID, region, s.baseDomain)
	}
	endpointHost := meta.EndpointIP
	if meta.EndpointDNSName != "" {
		endpointHost = meta.EndpointDNSName
	}
	meta.Endpoint = "https://" + net.JoinHostPort(endpointHost, strconv.FormatInt(clusterNLBListenPort, 10))
	meta.NLBArn = nlb.LoadBalancerArn
	meta.NLBTargetGroupArn = nlb.TargetGroupArn
	meta.KonnTargetGroupArn = nlb.KonnTargetGroupArn

	// Persist the endpoint before publishing it so reconcile never observes a DNS
	// record whose creating cluster lacks its desired endpoint metadata.
	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist endpoint metadata", err)
		return
	}

	oidcIssuer, err := ClusterOIDCIssuer(s.deps.GatewayBaseURL, region, accountID, name)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "build OIDC issuer", err)
		return
	}
	meta.OIDCIssuer = oidcIssuer

	if s.launchStepHook != nil {
		s.launchStepHook("oidc-keypair")
	}
	privPEM, _, err := GenerateClusterOIDCKeypairFor(ctx, acctKV, meta, s.deps.MasterKey)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "generate OIDC keypair", err)
		return
	}
	pubPEM, err := PublicKeyPEMFromPrivate(privPEM)
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "derive OIDC public key", err)
		return
	}

	joinToken, err := GenerateK3sClusterToken()
	if err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "generate k3s cluster token", err)
		return
	}

	// Dedup the customer's ELB-eligible subnets to one per AZ for the alb
	// IngressClassParams. LBC's tag auto-discovery never honors ALBSingleSubnet, so
	// a single-AZ cluster collapses to 1<2 subnets and fails; the explicit-subnet
	// path (driven by these IDs) is the only one that threads the gate. Best-effort:
	// an unresolved AZ falls back to auto-discovery rather than risk a dup-AZ error.
	elbSubnets := dedupSubnetsByAZ(ctx, s.deps.VPCSubnet, accountID, lc.subnetIDs)

	serverIn := K3sServerInput{
		AccountID:           sysAcct,
		ClusterAccountID:    accountID,
		ClusterName:         name,
		Region:              region,
		SubnetID:            cpRefs.PrivateSubnetIDs[0],
		VpcID:               meta.ResourcesVpcConfig.VpcId,
		ELBSubnetIDs:        elbSubnets,
		ControlPlaneSGID:    cpSG,
		NLBDNS:              nlb.DNSName,
		EndpointIP:          nlb.FrontendIP,
		EndpointDNS:         meta.EndpointDNSName,
		PrivateEndpointIP:   meta.PrivateEndpointIP,
		OIDCIssuer:          oidcIssuer,
		OIDCPrivateKeyPEM:   privPEM,
		OIDCPublicKeyPEM:    pubPEM,
		GatewayURL:          s.deps.SystemGatewayURL,
		AddonGatewayURL:     s.deps.GatewayBaseURL,
		GatewayCACert:       s.deps.GatewayCACert,
		JoinToken:           joinToken,
		PredastoreEndpoint:  s.deps.SystemPredastoreURL,
		PredastoreAccessKey: s.deps.SystemAccessKey,
		PredastoreSecretKey: s.deps.SystemSecretKey,
		Architecture:        controlPlaneArchitecture(K3sServerInput{Architecture: s.deps.HostArchitecture}),
	}

	// Prefer IMDS instance-role creds: attach a system instance profile so the
	// CP VM authenticates with scoped, rotating credentials and no static secret
	// rides in user-data. Falls back to baked system keys when IAM is unwired.
	if profileARN := s.ensureCPInstanceProfile(sysAcct); profileARN != "" {
		serverIn.IamInstanceProfileArn = profileARN
	} else {
		serverIn.AccessKey = s.deps.SystemAccessKey
		serverIn.SecretKey = s.deps.SystemSecretKey
	}

	cpNodes, spreadGroup, err := s.placeControlPlane(ctx, sysAcct, name, serverIn)
	if err != nil {
		if errors.Is(err, ErrEKSServerAMINotFound) {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "eks-server AMI not found", err)
			return
		}
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "launch K3s VM", err)
		return
	}
	// Mirror the primary ([0]) into the scalar fields the reconciler and teardown
	// read today. All CP nodes are NLB target-registered (failover).
	primary := cpNodes[0]
	meta.ControlPlaneNodes = cpNodes
	meta.ControlPlaneSpreadGroup = spreadGroup
	meta.ControlPlaneInstanceID = primary.InstanceID
	meta.ControlPlaneENIID = primary.ENIID
	meta.ControlPlaneENIIP = primary.ENIIP
	meta.ControlPlaneMgmtIP = primary.MgmtIP

	// Persist the launch template so the reconciler can replay it to provision a
	// replacement CP member that joins the surviving quorum (member-count
	// reconcile). Per-node fields and rotating creds are cleared — the reconciler
	// sets the join target/host and re-derives creds at provision time.
	tmpl := serverIn
	tmpl.TargetNodeID = ""
	tmpl.ServerURL = ""
	tmpl.KonnServerCount = 0
	tmpl.AccessKey = ""
	tmpl.SecretKey = ""
	tmpl.IamInstanceProfileArn = ""
	tmpl.PredastoreAccessKey = ""
	tmpl.PredastoreSecretKey = ""
	meta.ControlPlaneTemplate = &tmpl

	// Persist the CP VM + ENI + spread-group refs now, before any further fallible
	// step. The VMs are live the moment placeControlPlane returns; without this a
	// failure between here and the next PutClusterMeta leaves them launched but
	// unrecorded, so neither DeleteCluster nor the FAILED-cluster reclaim could
	// reach them and the sys.medium VMs leak.
	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist control-plane ids", err)
		return
	}

	// The control-plane VM pulls container images over the CP VPC's NAT gateway:
	// it lives in the private subnet whose route table sends 0.0.0.0/0 → NAT GW,
	// so no per-instance egress wiring is needed (the prior hidden-pool /32 SNAT
	// bandaid is gone — the topology now expresses egress).
	cpENIIPs := make([]string, 0, len(cpNodes))
	for _, n := range cpNodes {
		cpENIIPs = append(cpENIIPs, n.ENIIP)
	}
	if err := RegisterClusterTargets(ctx, s.deps.NLB, sysAcct, nlb.TargetGroupArn, cpENIIPs, k3sAPIServerPort); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "register NLB targets", err)
		return
	}
	// Register the same CP ENIs on the konnectivity TG (:8132): worker agents dial
	// the NLB private endpoint and the NLB fans them to every apiserver's konn-server.
	if err := RegisterClusterTargets(ctx, s.deps.NLB, sysAcct, nlb.KonnTargetGroupArn, cpENIIPs, konnectivityAgentPort); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "register konnectivity NLB targets", err)
		return
	}

	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "persist final meta", err)
		return
	}

	// Seed creator system:masters AccessEntry so the token webhook can authenticate the creator immediately.
	if s.launchStepHook != nil {
		s.launchStepHook("seed-creator-admin")
	}
	if bootstrapCreatorAdmin(input) && callerPrincipalARN != "" {
		if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "confirm cluster before seeding access entry", err)
			return
		}
		if err := s.owner.SeedCreatorAdmin(ctx, acctKV, accountID, name, callerPrincipalARN); err != nil {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "seed cluster-creator admin access entry", err)
			return
		}
		// The entry is a child of the record: if a delete removed the record
		// while it was being written, it must not outlive it.
		if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
			s.failClusterLaunch(ctx, acctKV, name, accountID, meta, "confirm cluster after seeding access entry", err)
			return
		}
	} else if bootstrapCreatorAdmin(input) {
		slog.WarnContext(ctx, "CreateCluster: bootstrapClusterCreatorAdminPermissions set but caller principal ARN unknown; skipping creator-admin AccessEntry",
			"cluster", name, "accountID", accountID)
	}

	s.spawnBootstrap(accountID, name, acctKV, nil)
	s.spawnReconciler(accountID, name, meta)
}

// bootstrapCreatorAdmin reports whether the cluster-creator-admin AccessEntry
// should be minted. AWS defaults this to true when unspecified.
func bootstrapCreatorAdmin(input *eks.CreateClusterInput) bool {
	if input.AccessConfig == nil || input.AccessConfig.BootstrapClusterCreatorAdminPermissions == nil {
		return true
	}
	return *input.AccessConfig.BootstrapClusterCreatorAdminPermissions
}

// requestedAuthenticationMode resolves accessConfig.authenticationMode from an
// already-validated CreateCluster request, defaulting to API when omitted.
// validateCreateClusterInput has rejected anything but "", API, and API_AND_CONFIG_MAP.
func requestedAuthenticationMode(input *eks.CreateClusterInput) string {
	if input.AccessConfig == nil {
		return eks.AuthenticationModeApi
	}
	return deref(input.AccessConfig.AuthenticationMode, eks.AuthenticationModeApi)
}

func (s *EKSServiceImpl) DescribeCluster(ctx context.Context, input *eks.DescribeClusterInput, accountID string) (*eks.DescribeClusterOutput, error) {
	name := aws.StringValue(input.Name)
	if name == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.openAccountBucket(ctx, accountID)
	if errors.Is(err, ErrClusterNotFound) {
		return nil, clusterNotFound(name)
	}
	if err != nil {
		return nil, err
	}
	meta, err := GetClusterMeta(ctx, acctKV, name)
	if err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			return nil, clusterNotFound(name)
		}
		return nil, err
	}
	return &eks.DescribeClusterOutput{Cluster: clusterMetaToAWS(meta)}, nil
}

func (s *EKSServiceImpl) ListClusters(ctx context.Context, input *eks.ListClustersInput, accountID string) (*eks.ListClustersOutput, error) {
	acctKV, err := s.openAccountBucket(ctx, accountID)
	if errors.Is(err, ErrClusterNotFound) {
		if _, _, err := pageEKSList("eks:ListClusters", []string(nil), func(n string) string { return n }, input.MaxResults, input.NextToken); err != nil {
			return nil, err
		}
		return &eks.ListClustersOutput{Clusters: []*string{}}, nil
	}
	if err != nil {
		return nil, eksReadUnavailableOr(err, "account bucket")
	}
	names, err := listClusterNames(ctx, acctKV)
	if err != nil {
		return nil, eksReadUnavailableOr(err, "list cluster names")
	}
	page, next, err := pageEKSList("eks:ListClusters", names, func(n string) string { return n }, input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	return &eks.ListClustersOutput{Clusters: aws.StringSlice(page), NextToken: next}, nil
}

func (s *EKSServiceImpl) DeleteCluster(ctx context.Context, input *eks.DeleteClusterInput, accountID string) (*eks.DeleteClusterOutput, error) {
	if err := s.requireOrchestrationDeps("DeleteCluster"); err != nil {
		return nil, err
	}
	name := aws.StringValue(input.Name)
	if name == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return nil, err
	}

	meta, err := GetClusterMeta(ctx, acctKV, name)
	if err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			return nil, clusterNotFound(name)
		}
		return nil, err
	}

	// A recorded delete is answered from the record: the teardown it started is
	// still converging, so a retry starts nothing.
	if meta.Status == ClusterStatusDeleting {
		return &eks.DeleteClusterOutput{Cluster: clusterMetaToAWS(meta)}, nil
	}

	// AWS refuses while managed node groups remain: deleting the control plane
	// under them would orphan their running workers.
	groups, err := ListNodegroupRecords(ctx, acctKV, name)
	if err != nil {
		return nil, fmt.Errorf("list node groups: %w", err)
	}
	if len(groups) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorEKSResourceInUse, "Cluster has nodegroups attached")
	}

	recorded, transitioned, err := MarkClusterDeleting(ctx, acctKV, name)
	if err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			return nil, clusterNotFound(name)
		}
		return nil, fmt.Errorf("record DELETING: %w", err)
	}
	if transitioned && !s.startTeardown(accountID, name) {
		slog.InfoContext(ctx, "DeleteCluster: teardown left to the deleting reaper", "cluster", name)
	}
	return &eks.DeleteClusterOutput{Cluster: clusterMetaToAWS(recorded)}, nil
}

// claimClusterName atomically claims the cluster meta key before any launch work.
// A prior FAILED attempt is reclaimed via CAS (FAILED→CREATING); live clusters reject with ResourceInUse.
func (s *EKSServiceImpl) claimClusterName(ctx context.Context, accountID string, acctKV jetstream.KeyValue, meta *ClusterMeta) error {
	name := meta.Name
	data, err := json.Marshal(meta)
	if err != nil {
		return logCreateErr(name, accountID, "marshal initial meta", err)
	}

	if _, cerr := acctKV.Create(ctx, ClusterMetaKey(name), data); cerr == nil {
		// Keys an earlier cluster of this name left under its prefix (a late
		// bootstrap or launch write) must not be inherited by this one.
		if derr := DeleteClusterChildren(ctx, acctKV, name); derr != nil {
			slog.WarnContext(ctx, "CreateCluster: clear stale child records", "cluster", name, "err", derr)
		}
		return nil
	} else if !errors.Is(cerr, jetstream.ErrKeyExists) {
		return logCreateErr(name, accountID, "claim cluster name", cerr)
	}

	// Key already present: reclaim a FAILED attempt via CAS; old refs survive for
	// teardown. The purge below is a teardown, so it runs under the same gate
	// and lease as one, and a cluster whose teardown is running is in use.
	if existing, gerr := GetClusterMeta(ctx, acctKV, name); gerr == nil && existing.Status == ClusterStatusFailed {
		release, _, held := s.holdTeardown(accountID, name, false)
		if !held {
			return errors.New(awserrors.ErrorEKSResourceInUse)
		}
		defer release(false)
	}
	var oldRefs *ClusterMeta
	reclaimed := false
	if err := casUpdateMeta(ctx, acctKV, name, func(m *ClusterMeta) bool {
		// casUpdateMeta re-runs this closure on every CAS-conflict retry, so reset
		// the outputs each pass: a retry that now observes CREATING (a concurrent
		// reclaimer won) must leave reclaimed=false, or we double-own the cluster.
		reclaimed = false
		oldRefs = nil
		if m.Status != ClusterStatusFailed {
			return false
		}
		snapshot := *m
		oldRefs = &snapshot
		m.Status = ClusterStatusCreating
		m.CreatedAt = meta.CreatedAt
		m.Arn = meta.Arn
		m.LaunchOwner = meta.LaunchOwner
		m.LaunchHeartbeat = time.Now().UTC()
		reclaimed = true
		return true
	}); err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			// The FAILED record was swept underneath us (a concurrent reclaim or
			// delete). Treat as in-use; the caller may retry.
			return errors.New(awserrors.ErrorEKSResourceInUse)
		}
		return logCreateErr(name, accountID, "reclaim failed cluster", err)
	}
	if !reclaimed {
		slog.InfoContext(ctx, "CreateCluster: cluster already exists",
			"name", name, "accountID", accountID)
		return errors.New(awserrors.ErrorEKSResourceInUse)
	}

	slog.InfoContext(ctx, "CreateCluster: reclaiming FAILED cluster before recreate",
		"name", name, "accountID", accountID)
	// Purge the failed attempt's infra but KEEP the meta claim: the CREATING
	// record is our lock for the rest of this create.
	if perr := s.purgeClusterInfra(ctx, accountID, name, oldRefs, acctKV); perr != nil {
		s.markFailed(ctx, acctKV, name)
		return logCreateErr(name, accountID, "reclaim failed cluster", perr)
	}
	// Infra gone: overwrite with the fresh CREATING meta (clears the old refs).
	if err := persistLaunchMeta(ctx, acctKV, meta); err != nil {
		if errors.Is(err, errLaunchSuperseded) {
			return errors.New(awserrors.ErrorEKSResourceInUse)
		}
		s.markFailed(ctx, acctKV, name)
		return logCreateErr(name, accountID, "persist reclaimed meta", err)
	}
	return nil
}

// purgeClusterInfra tears down a cluster's live AWS resources without touching
// its record, for the create paths that release a failed launch's infra.
func (s *EKSServiceImpl) purgeClusterInfra(ctx context.Context, accountID, name string, meta *ClusterMeta, acctKV jetstream.KeyValue) error {
	_, err := s.teardownClusterInfra(ctx, accountID, name, meta, acctKV, nil)
	return err
}

// Tenant-facing names for teardown steps. DescribeCluster reports which step a
// stuck delete is retrying by these, never by the error, which carries
// system-account resource IDs.
const (
	stepOIDCKey         = "erasing the OIDC signing key"
	stepEndpointLB      = "deleting the endpoint load balancer"
	stepPrivateENI      = "deleting the private endpoint network interface"
	stepControlPlane    = "terminating control-plane instances"
	stepEgressAddress   = "releasing the egress address"
	stepClusterLBs      = "deleting load balancers created in the cluster"
	stepSecurityGroups  = "deleting cluster security groups"
	stepCPNetwork       = "deleting the control-plane network"
	stepInternetGateway = "deleting the cluster internet gateway"
	stepRecord          = "removing the cluster record"
	stepNodegroups      = "waiting for the cluster's node groups to be deleted"
	stepLaunch          = "waiting for the cluster's creation to stop"
)

// teardownClusterInfra removes every dependant the meta records and returns
// the joined error with the tenant-facing names of the steps that failed.
// Zeroize (no recoverable key material), NLB, VM, EIP, SG, IGW and CP-VPC
// failures are all blocking, so the caller keeps the record that owns their
// IDs. checkpoint, when set, runs between steps and stops the teardown early.
func (s *EKSServiceImpl) teardownClusterInfra(ctx context.Context, accountID, name string, meta *ClusterMeta, acctKV jetstream.KeyValue, checkpoint func() error) ([]string, error) {
	s.registry.Stop(accountID, name)
	s.stopBootstrap(accountID, name)
	if checkpoint == nil {
		checkpoint = func() error { return nil }
	}

	// infraAcct owns the NLB, CP VMs, and CP VPC. Clusters built with the managed
	// CP VPC ("Set B") hold them under the system account; legacy clusters
	// (ManagedCPVPC nil) under the customer account, matching how they launched.
	infraAcct := accountID
	if meta.ManagedCPVPC != nil {
		infraAcct = awsidentifiers.GlobalAccountID
	}

	var teardownErrs []error
	var failedSteps []string
	fail := func(step string, err error) {
		teardownErrs = append(teardownErrs, err)
		if !slices.Contains(failedSteps, step) {
			failedSteps = append(failedSteps, step)
		}
	}

	if err := ZeroizeClusterOIDCKey(ctx, acctKV, name); err != nil {
		fail(stepOIDCKey, fmt.Errorf("zeroize OIDC key: %w", err))
	}

	if err := checkpoint(); err != nil {
		return failedSteps, err
	}
	if meta.NLBArn != "" {
		// Deregister is best-effort: DeleteClusterNLB tears down the whole NLB
		// + target group, so a stale target registration cannot leak past it.
		if meta.NLBTargetGroupArn != "" && meta.ControlPlaneENIIP != "" {
			if err := DeregisterClusterTarget(ctx, s.deps.NLB, infraAcct, meta.NLBTargetGroupArn, meta.ControlPlaneENIIP, k3sAPIServerPort); err != nil {
				slog.WarnContext(ctx, "purgeClusterInfra: deregister NLB target failed", "cluster", name, "err", err)
			}
		}
		recorded := ClusterNLB{LoadBalancerArn: meta.NLBArn, TargetGroupArn: meta.NLBTargetGroupArn, KonnTargetGroupArn: meta.KonnTargetGroupArn}
		if err := DeleteClusterNLB(ctx, s.deps.NLB, infraAcct, recorded); err != nil {
			fail(stepEndpointLB, fmt.Errorf("delete NLB: %w", err))
		}
	}

	// Private endpoint: the Set A ENI lives in the customer VPC under the
	// customer account and was attached to the cluster NLB's LB VM (terminated by
	// DeleteClusterNLB above). It is an extra NIC, not the LB VM's primary ENI, so
	// the instance-terminate cascade never reclaims it — detach (store-clear) the
	// stale attachment first, then delete before its SG. Detach is best-effort: a
	// missing/already-detached ENI is fine; the delete is the authoritative gate.
	if meta.PrivateEndpointENIID != "" {
		if err := detachAndDeleteServerENI(ctx, s.deps.VPCK3s, accountID, meta.PrivateEndpointENIID); err != nil {
			fail(stepPrivateENI, fmt.Errorf("delete private-endpoint ENI: %w", err))
		}
	}

	if err := checkpoint(); err != nil {
		return failedSteps, err
	}
	for _, cp := range controlPlaneTeardownNodes(meta) {
		if err := checkpoint(); err != nil {
			return failedSteps, err
		}
		if err := TerminateK3sServerVM(ctx, s.deps.VPCK3s, s.deps.Instance,
			infraAcct, cp.InstanceID, cp.ENIID); err != nil {
			fail(stepControlPlane, fmt.Errorf("terminate K3s VM %s: %w", cp.InstanceID, err))
			// The VM may still be running or is not ours to end, so its egress,
			// ENIs and network must stay for the retry.
			if errors.Is(err, systeminstance.ErrSystemInstanceOwnershipUnknown) ||
				errors.Is(err, systeminstance.ErrSystemInstanceNotSystem) {
				return failedSteps, errors.Join(teardownErrs...)
			}
		}
	}

	if err := checkpoint(); err != nil {
		return failedSteps, err
	}
	// Egress: drop the OVN reroute+snat (fire-and-forget event, prune-safe) and
	// release the hidden pool address. ReleaseAddress is blocking — the EIP is
	// billable and its allocation ID lives in the meta we are about to erase, so
	// a release failure must not let the KV sweep orphan it.
	if meta.EgressEIPPublicIP != "" || meta.EgressEIPAllocationID != "" {
		if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.VpcId != "" && meta.ControlPlaneENIIP != "" {
			subnetID := ""
			if len(meta.ResourcesVpcConfig.SubnetIds) > 0 {
				subnetID = meta.ResourcesVpcConfig.SubnetIds[0]
			}
			projection.New(s.deps.NATSConn).RemoveSystemEgress(networkv1.SystemEgressEvent{
				VpcId:      meta.ResourcesVpcConfig.VpcId,
				SubnetId:   subnetID,
				InstanceIp: meta.ControlPlaneENIIP,
				ExternalIp: meta.EgressEIPPublicIP,
			})
		}
		if meta.EgressEIPAllocationID != "" {
			if _, err := s.deps.EIP.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{
				AllocationId: aws.String(meta.EgressEIPAllocationID),
			}, accountID); err != nil {
				switch {
				case awserrors.IsErrorCode(err, awserrors.ErrorInvalidAllocationIDNotFound),
					awserrors.IsErrorCode(err, awserrors.ErrorInvalidAddressIDNotFound),
					awserrors.IsErrorCode(err, awserrors.ErrorInvalidAddressNotFound):
					// A prior retry (or the egress-delete cascade) already released
					// the allocation. Idempotent success — must NOT block the SG +
					// KV sweep, or the cluster wedges in DELETING permanently.
					slog.DebugContext(ctx, "purgeClusterInfra: egress EIP already released",
						"cluster", name, "allocationId", meta.EgressEIPAllocationID)
				default:
					fail(stepEgressAddress, fmt.Errorf("release egress EIP: %w", err))
				}
			}
		}
	}

	// Private endpoint: reclaim the customer-VPC SG now its ENI is gone.
	// Best-effort — its only billable dependant (the ENI) is already deleted.
	if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.VpcId != "" {
		if err := DeletePrivateEndpointSG(ctx, s.deps.VPCSG, accountID, name, meta.ResourcesVpcConfig.VpcId); err != nil {
			slog.WarnContext(ctx, "purgeClusterInfra: delete private-endpoint SG failed", "cluster", name, "err", err)
		}
	}

	if err := checkpoint(); err != nil {
		return failedSteps, err
	}
	// Reap LBC-orphaned ALBs (k8s-toc-*) in the customer VPC before the SG sweep:
	// the in-cluster AWS LoadBalancer Controller runs under the customer account and
	// spinifex never tracks its ALBs, so nothing else deletes them and they pin the
	// VPC (and their k8s-traffic-toc-* SGs) undeletable. Must precede DeleteClusterSGs
	// so the ALB no longer references the SG it reaps.
	if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.VpcId != "" {
		if err := ReapLBCLoadBalancers(ctx, s.deps.NLB, accountID, name, meta.ResourcesVpcConfig.VpcId); err != nil {
			fail(stepClusterLBs, fmt.Errorf("reap LBC ALBs: %w", err))
		}
	}

	if err := checkpoint(); err != nil {
		return failedSteps, err
	}
	// SG / IGW / CP-VPC cleanup runs even when an earlier step failed: the cluster
	// SGs sit in the customer VPC, so skipping them would pin the VPC. Failures are
	// joined into teardownErrs (not swallowed) so the meta survives for a retry.
	if meta.ManagedCPVPC != nil && meta.ManagedCPVPC.VpcId != "" {
		// New topology: SGs + IGW + subnets + route tables + NAT GW + VPC all live
		// in the managed CP VPC under the system account. DeleteClusterCPVPC removes
		// the IGW + VPC after the SGs, so SG cleanup must precede it.
		cpSGErr := DeleteClusterSGs(ctx, s.deps.VPCSG, infraAcct, name, meta.ManagedCPVPC.VpcId, "")
		if cpSGErr != nil {
			fail(stepSecurityGroups, fmt.Errorf("delete cluster SGs: %w", cpSGErr))
		}
		// launchNodegroupInfra also creates the cluster SGs in the customer VPC for
		// worker<->control-plane networking; reclaim them here too, or they orphan
		// (cross-referencing each other) and pin the customer VPC on destroy.
		if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.VpcId != "" {
			if err := DeleteClusterSGs(ctx, s.deps.VPCSG, accountID, name, meta.ResourcesVpcConfig.VpcId, meta.ResourcesVpcConfig.ClusterSecurityGroupId); err != nil {
				fail(stepSecurityGroups, fmt.Errorf("delete customer-VPC cluster SGs: %w", err))
			}
		}
		cpVPCErr := DeleteClusterCPVPC(ctx, s.cpVPCDeps(), infraAcct, name, meta.ManagedCPVPC)
		if cpVPCErr != nil {
			fail(stepCPNetwork, fmt.Errorf("delete managed CP VPC: %w", cpVPCErr))
		}
		if cpSGErr == nil && cpVPCErr == nil {
			// The CP VPC (including when already gone — tolerated as success)
			// and its own SGs are both confirmed torn down. Clear the internal
			// cp-vpc state record right now, independent of whatever else in
			// this run still fails below: otherwise a re-drive keeps retrying
			// SG/VPC API calls against a stale VpcId forever, turning a single
			// DependencyViolation into a permanent DELETING loop.
			meta.ManagedCPVPC = nil
			if perr := ClearClusterManagedCPVPC(ctx, acctKV, name); perr != nil && !errors.Is(perr, ErrClusterNotFound) {
				fail(stepCPNetwork, fmt.Errorf("clear managed CP VPC state: %w", perr))
			}
		}
	} else if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.VpcId != "" {
		// Legacy topology: CP lived in the customer VPC; reclaim its SGs + the
		// cluster-owned IGW (ownership-scoped — a reused customer IGW is left
		// intact). IGW delete must precede any VPC delete to avoid DependencyViolation.
		if err := DeleteClusterSGs(ctx, s.deps.VPCSG, accountID, name, meta.ResourcesVpcConfig.VpcId, meta.ResourcesVpcConfig.ClusterSecurityGroupId); err != nil {
			fail(stepSecurityGroups, fmt.Errorf("delete cluster SGs: %w", err))
		}
		if s.deps.IGW != nil {
			if err := DeleteClusterIGW(ctx, s.deps.IGW, accountID, meta.ResourcesVpcConfig.VpcId, name); err != nil {
				fail(stepInternetGateway, fmt.Errorf("delete cluster IGW: %w", err))
			}
		}
	}

	// Release + delete the HA spread placement group (no-op for single-CP
	// clusters). Best-effort: the VMs are already gone, so a leaked internal
	// group strands nothing.
	s.teardownSpreadGroup(ctx, meta)

	// Surface (never delete) any CSI-provisioned EBS volume this teardown left
	// behind. Read-only and non-blocking: a scan failure must not wedge an
	// otherwise-complete deletion in DELETING.
	if reclaimed, rerr := s.reclaimCSIVolumes(ctx, accountID, name); rerr != nil {
		slog.WarnContext(ctx, "purgeClusterInfra: CSI volume reclaim scan failed", "cluster", name, "err", rerr)
	} else if reclaimed > 0 {
		slog.WarnContext(ctx, "purgeClusterInfra: CSI-provisioned volumes require operator reclaim", "cluster", name, "count", reclaimed)
	}

	// Any blocking-teardown failure (billable infra or a VPC-pinning SG) keeps the
	// meta, and the IDs that own the stranded resources, for the next pass.
	if len(teardownErrs) > 0 {
		return failedSteps, errors.Join(teardownErrs...)
	}
	return nil, nil
}

// --- Nodegroup ---

func (s *EKSServiceImpl) CreateNodegroup(ctx context.Context, input *eks.CreateNodegroupInput, accountID string) (*eks.CreateNodegroupOutput, error) {
	if err := s.requireOrchestrationDeps("CreateNodegroup"); err != nil {
		return nil, err
	}
	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return s.createNodegroup(ctx, acctKV, input, accountID)
}

func (s *EKSServiceImpl) DescribeNodegroup(ctx context.Context, input *eks.DescribeNodegroupInput, accountID string) (*eks.DescribeNodegroupOutput, error) {
	if input == nil || aws.StringValue(input.ClusterName) == "" || aws.StringValue(input.NodegroupName) == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.openAccountBucket(ctx, accountID)
	if errors.Is(err, ErrClusterNotFound) {
		return nil, clusterNotFound(aws.StringValue(input.ClusterName))
	}
	if err != nil {
		return nil, err
	}
	return s.describeNodegroup(ctx, acctKV, input)
}

func (s *EKSServiceImpl) ListNodegroups(ctx context.Context, input *eks.ListNodegroupsInput, accountID string) (*eks.ListNodegroupsOutput, error) {
	if input == nil || aws.StringValue(input.ClusterName) == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.openAccountBucket(ctx, accountID)
	if errors.Is(err, ErrClusterNotFound) {
		return nil, clusterNotFound(aws.StringValue(input.ClusterName))
	}
	if err != nil {
		return nil, err
	}
	return s.listNodegroups(ctx, acctKV, input)
}

func (s *EKSServiceImpl) UpdateNodegroupConfig(ctx context.Context, input *eks.UpdateNodegroupConfigInput, accountID string) (*eks.UpdateNodegroupConfigOutput, error) {
	if err := s.requireOrchestrationDeps("UpdateNodegroupConfig"); err != nil {
		return nil, err
	}
	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return s.updateNodegroupConfig(ctx, acctKV, input, accountID)
}

func (s *EKSServiceImpl) DeleteNodegroup(ctx context.Context, input *eks.DeleteNodegroupInput, accountID string) (*eks.DeleteNodegroupOutput, error) {
	if err := s.requireOrchestrationDeps("DeleteNodegroup"); err != nil {
		return nil, err
	}
	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return s.deleteNodegroup(ctx, acctKV, input, accountID)
}

// --- AccessEntry + AccessPolicy ---

// acctKVForCluster opens the per-account bucket and verifies the cluster exists.
func (s *EKSServiceImpl) acctKVForCluster(ctx context.Context, accountID, cluster string) (jetstream.KeyValue, error) {
	if cluster == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.openAccountBucket(ctx, accountID)
	if errors.Is(err, ErrClusterNotFound) {
		return nil, clusterNotFound(cluster)
	}
	if err != nil {
		return nil, err
	}
	if _, err := GetClusterMeta(ctx, acctKV, cluster); err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			return nil, clusterNotFound(cluster)
		}
		return nil, err
	}
	return acctKV, nil
}

// acctKVForNewDependant is acctKVForCluster for a call that adds a dependant
// to the cluster. A recorded delete admits no new dependant (ADR-0003:S2): the
// teardown would sweep it with the record, so it is refused with ResourceInUse.
func (s *EKSServiceImpl) acctKVForNewDependant(ctx context.Context, accountID, cluster string) (jetstream.KeyValue, error) {
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	meta, err := GetClusterMeta(ctx, acctKV, cluster)
	if err != nil {
		if errors.Is(err, ErrClusterNotFound) {
			return nil, clusterNotFound(cluster)
		}
		return nil, err
	}
	if meta.Status == ClusterStatusDeleting {
		return nil, awserrors.Errorf(awserrors.ErrorEKSResourceInUse, "Cluster %s is being deleted", cluster)
	}
	return acctKV, nil
}

func (s *EKSServiceImpl) CreateAccessEntry(ctx context.Context, input *eks.CreateAccessEntryInput, accountID string) (*eks.CreateAccessEntryOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	if principalARN == "" {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	entryType := aws.StringValue(input.Type)
	if entryType == "" {
		entryType = access.EntryTypeStandard
	}
	if entryType != access.EntryTypeStandard {
		// Non-standard types (EC2_LINUX etc.) are not yet implemented.
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	acctKV, err := s.acctKVForNewDependant(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	rec, err := s.owner.Create(ctx, acctKV, accountID, access.Spec{
		Cluster:      cluster,
		PrincipalARN: principalARN,
		Username:     aws.StringValue(input.Username),
		Groups:       aws.StringValueSlice(input.KubernetesGroups),
		Type:         entryType,
		Tags:         aws.StringValueMap(input.Tags),
	})
	if err != nil {
		if errors.Is(err, access.ErrExists) {
			return nil, errors.New(awserrors.ErrorEKSResourceInUse)
		}
		return nil, err
	}
	return &eks.CreateAccessEntryOutput{AccessEntry: accessEntryRecordToAWS(rec)}, nil
}

func (s *EKSServiceImpl) DescribeAccessEntry(ctx context.Context, input *eks.DescribeAccessEntryInput, accountID string) (*eks.DescribeAccessEntryOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	rec, err := s.owner.Get(ctx, acctKV, cluster, principalARN)
	if err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	return &eks.DescribeAccessEntryOutput{AccessEntry: accessEntryRecordToAWS(rec)}, nil
}

func (s *EKSServiceImpl) ListAccessEntries(ctx context.Context, input *eks.ListAccessEntriesInput, accountID string) (*eks.ListAccessEntriesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	recs, err := s.owner.List(ctx, acctKV, cluster, aws.StringValue(input.AssociatedPolicyArn))
	if err != nil {
		return nil, err
	}
	arns := make([]string, 0, len(recs))
	for _, rec := range recs {
		arns = append(arns, rec.PrincipalARN)
	}
	page, next, err := pageEKSList("ListAccessEntries", arns, func(a string) string { return a }, input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	return &eks.ListAccessEntriesOutput{AccessEntries: aws.StringSlice(page), NextToken: next}, nil
}

func (s *EKSServiceImpl) UpdateAccessEntry(ctx context.Context, input *eks.UpdateAccessEntryInput, accountID string) (*eks.UpdateAccessEntryOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	rec, err := s.owner.Update(ctx, acctKV, cluster, principalARN,
		aws.StringValue(input.Username), aws.StringValueSlice(input.KubernetesGroups), input.KubernetesGroups != nil)
	if err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	return &eks.UpdateAccessEntryOutput{AccessEntry: accessEntryRecordToAWS(rec)}, nil
}

func (s *EKSServiceImpl) DeleteAccessEntry(ctx context.Context, input *eks.DeleteAccessEntryInput, accountID string) (*eks.DeleteAccessEntryOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	if err := s.owner.Delete(ctx, acctKV, cluster, principalARN); err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	return &eks.DeleteAccessEntryOutput{}, nil
}

func (s *EKSServiceImpl) AssociateAccessPolicy(ctx context.Context, input *eks.AssociateAccessPolicyInput, accountID string) (*eks.AssociateAccessPolicyOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	policyARN := aws.StringValue(input.PolicyArn)
	if _, ok := access.SupportedPolicies[policyARN]; !ok {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	scope, err := validateAccessScope(input.AccessScope)
	if err != nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if scope.Type == access.ScopeNamespace {
		return nil, awserrors.Errorf(awserrors.ErrorEKSInvalidParameter,
			"accessScope.type: namespace-scoped access policies are not supported, only cluster is supported")
	}
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	assoc, err := s.owner.Associate(ctx, acctKV, cluster, principalARN, policyARN, scope)
	if err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	return &eks.AssociateAccessPolicyOutput{
		ClusterName:            aws.String(cluster),
		PrincipalArn:           aws.String(principalARN),
		AssociatedAccessPolicy: associatedPolicyToAWS(assoc),
	}, nil
}

func (s *EKSServiceImpl) DisassociateAccessPolicy(ctx context.Context, input *eks.DisassociateAccessPolicyInput, accountID string) (*eks.DisassociateAccessPolicyOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	policyARN := aws.StringValue(input.PolicyArn)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	if err := s.owner.Disassociate(ctx, acctKV, cluster, principalARN, policyARN); err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	return &eks.DisassociateAccessPolicyOutput{}, nil
}

func (s *EKSServiceImpl) ListAssociatedAccessPolicies(ctx context.Context, input *eks.ListAssociatedAccessPoliciesInput, accountID string) (*eks.ListAssociatedAccessPoliciesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	cluster := aws.StringValue(input.ClusterName)
	principalARN := aws.StringValue(input.PrincipalArn)
	acctKV, err := s.acctKVForCluster(ctx, accountID, cluster)
	if err != nil {
		return nil, err
	}
	rec, err := s.owner.Get(ctx, acctKV, cluster, principalARN)
	if err != nil {
		if errors.Is(err, access.ErrNotFound) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return nil, err
	}
	policies := make([]*eks.AssociatedAccessPolicy, 0, len(rec.AssociatedPolicies))
	for _, p := range rec.AssociatedPolicies {
		policies = append(policies, associatedPolicyToAWS(p))
	}
	page, next, err := pageEKSList("ListAssociatedAccessPolicies", policies, func(p *eks.AssociatedAccessPolicy) string { return aws.StringValue(p.PolicyArn) },
		input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	return &eks.ListAssociatedAccessPoliciesOutput{
		ClusterName:              aws.String(cluster),
		PrincipalArn:             aws.String(principalARN),
		AssociatedAccessPolicies: page,
		NextToken:                next,
	}, nil
}

func (s *EKSServiceImpl) ListAccessPolicies(ctx context.Context, input *eks.ListAccessPoliciesInput, _ string) (*eks.ListAccessPoliciesOutput, error) {
	if input == nil {
		input = &eks.ListAccessPoliciesInput{}
	}
	arns, next, err := pageEKSList("ListAccessPolicies", slices.Collect(maps.Keys(access.SupportedPolicies)), func(a string) string { return a },
		input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	policies := make([]*eks.AccessPolicy, 0, len(arns))
	for _, arn := range arns {
		policies = append(policies, &eks.AccessPolicy{
			Arn:  aws.String(arn),
			Name: aws.String(accessPolicyName(arn)),
		})
	}
	return &eks.ListAccessPoliciesOutput{AccessPolicies: policies, NextToken: next}, nil
}

// accessPolicyName extracts the policy short name from its ARN
// (…/cluster-access-policy/AmazonEKSViewPolicy → AmazonEKSViewPolicy).
func accessPolicyName(arn string) string {
	if _, after, ok := strings.CutLast(arn, "/"); ok {
		return after
	}
	return arn
}

// --- Addons (see addons.go) ---

// --- Tags ---
//
// Store-only against the cluster meta record or nodegroup record (no
// enforcement). Together with DescribeCluster/DescribeNodegroup echoing
// create-time tags this gives a stock terraform-aws provider a clean
// default_tags round-trip instead of perpetual drift. Cluster and nodegroup
// ARNs are backed; other EKS resource ARNs return NotImplemented.

func (s *EKSServiceImpl) TagResource(ctx context.Context, input *eks.TagResourceInput, accountID string) (*eks.TagResourceOutput, error) {
	arn := aws.StringValue(input.ResourceArn)
	add := aws.StringValueMap(input.Tags)

	if name, ok := clusterNameFromARN(arn); ok {
		acctKV, err := s.accountBucket(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if err := casUpdateMeta(ctx, acctKV, name, func(m *ClusterMeta) bool {
			if len(add) == 0 {
				return false
			}
			if m.Tags == nil {
				m.Tags = make(map[string]string, len(add))
			}
			maps.Copy(m.Tags, add)
			return true
		}); err != nil {
			return nil, eksTagErr(err)
		}
		return &eks.TagResourceOutput{}, nil
	}

	if cluster, ng, ok := nodegroupRefFromARN(arn); ok {
		if err := s.casUpdateNodegroupTags(ctx, accountID, arn, cluster, ng, func(tags map[string]string) (map[string]string, bool) {
			if len(add) == 0 {
				return tags, false
			}
			if tags == nil {
				tags = make(map[string]string, len(add))
			}
			maps.Copy(tags, add)
			return tags, true
		}); err != nil {
			return nil, err
		}
		return &eks.TagResourceOutput{}, nil
	}

	return nil, notImpl()
}

func (s *EKSServiceImpl) UntagResource(ctx context.Context, input *eks.UntagResourceInput, accountID string) (*eks.UntagResourceOutput, error) {
	arn := aws.StringValue(input.ResourceArn)
	keys := aws.StringValueSlice(input.TagKeys)

	if name, ok := clusterNameFromARN(arn); ok {
		acctKV, err := s.accountBucket(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if err := casUpdateMeta(ctx, acctKV, name, func(m *ClusterMeta) bool {
			changed := false
			for _, k := range keys {
				if _, ok := m.Tags[k]; ok {
					delete(m.Tags, k)
					changed = true
				}
			}
			return changed
		}); err != nil {
			return nil, eksTagErr(err)
		}
		return &eks.UntagResourceOutput{}, nil
	}

	if cluster, ng, ok := nodegroupRefFromARN(arn); ok {
		if err := s.casUpdateNodegroupTags(ctx, accountID, arn, cluster, ng, func(tags map[string]string) (map[string]string, bool) {
			changed := false
			for _, k := range keys {
				if _, ok := tags[k]; ok {
					delete(tags, k)
					changed = true
				}
			}
			return tags, changed
		}); err != nil {
			return nil, err
		}
		return &eks.UntagResourceOutput{}, nil
	}

	return nil, notImpl()
}

func (s *EKSServiceImpl) ListTagsForResource(ctx context.Context, input *eks.ListTagsForResourceInput, accountID string) (*eks.ListTagsForResourceOutput, error) {
	arn := aws.StringValue(input.ResourceArn)

	if name, ok := clusterNameFromARN(arn); ok {
		acctKV, err := s.openAccountBucket(ctx, accountID)
		if err != nil {
			return nil, eksTagErr(err)
		}
		meta, err := GetClusterMeta(ctx, acctKV, name)
		if err != nil {
			return nil, eksTagErr(err)
		}
		return &eks.ListTagsForResourceOutput{Tags: aws.StringMap(meta.Tags)}, nil
	}

	if cluster, ng, ok := nodegroupRefFromARN(arn); ok {
		acctKV, err := s.openAccountBucket(ctx, accountID)
		if err != nil {
			return nil, eksTagErr(err)
		}
		rec, err := GetNodegroupRecord(ctx, acctKV, cluster, ng)
		if err != nil {
			if errors.Is(err, ErrNodegroupNotFound) {
				return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
			}
			return nil, err
		}
		if !namesIncarnation(arn, rec) {
			return nil, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		return &eks.ListTagsForResourceOutput{Tags: aws.StringMap(rec.Tags)}, nil
	}

	return nil, notImpl()
}

// casUpdateNodegroupTags applies mutate to the nodegroup record's tag map under
// compare-and-swap. mutate returns the new tag map and whether it changed; a
// no-op skips the write. A missing nodegroup surfaces as ResourceNotFound.
func (s *EKSServiceImpl) casUpdateNodegroupTags(ctx context.Context, accountID, arn, cluster, ng string, mutate func(map[string]string) (map[string]string, bool)) error {
	acctKV, err := s.accountBucket(ctx, accountID)
	if err != nil {
		return err
	}
	_, err = kvstore.Update(ctx, acctKV, NodegroupKey(cluster, ng), kvstore.CASConfig{
		Attempts:  ngCASMaxRetries,
		NotFound:  errors.New(awserrors.ErrorEKSResourceNotFound),
		Exhausted: func(string, int) error { return errors.New(awserrors.ErrorServerInternal) },
	}, func(rec *NodegroupRecord) (bool, error) {
		if !namesIncarnation(arn, rec) {
			return false, errors.New(awserrors.ErrorEKSResourceNotFound)
		}
		tags, changed := mutate(rec.Tags)
		if !changed {
			return false, nil
		}
		rec.Tags = tags
		rec.ModifiedAt = time.Now().UTC()
		return true, nil
	})
	return err
}

// accountBucket returns the per-account KV bucket for accountID, creating it.
func (s *EKSServiceImpl) accountBucket(ctx context.Context, accountID string) (jetstream.KeyValue, error) {
	js, err := s.jetStream()
	if err != nil {
		return nil, err
	}
	acctKV, err := GetOrCreateAccountBucket(ctx, js, accountID)
	if err != nil {
		return nil, fmt.Errorf("get account bucket: %w", err)
	}
	return acctKV, nil
}

// openAccountBucket opens the per-account KV bucket without creating it. A
// missing bucket holds no cluster, so it is reported as ErrClusterNotFound.
func (s *EKSServiceImpl) openAccountBucket(ctx context.Context, accountID string) (jetstream.KeyValue, error) {
	js, err := s.jetStream()
	if err != nil {
		return nil, err
	}
	acctKV, err := OpenAccountBucket(ctx, js, accountID)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, fmt.Errorf("open account bucket: %w", ErrClusterNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("open account bucket: %w", err)
	}
	return acctKV, nil
}

func (s *EKSServiceImpl) jetStream() (jetstream.JetStream, error) {
	if s.deps.NATSConn == nil {
		return nil, errors.New("eks: nil NATS connection")
	}
	js, err := jetstream.New(s.deps.NATSConn)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	return js, nil
}

// clusterNameFromARN extracts the cluster name from an EKS cluster ARN
// (arn:aws:eks:<region>:<acct>:cluster/<name>), reporting false for any other
// ARN shape (e.g. nodegroup) the tag store does not back.
func clusterNameFromARN(arn string) (string, bool) {
	service, _, _, resource, ok := resourcearn.Split(arn)
	if !ok || service != "eks" {
		return "", false
	}
	resType, name, found := strings.Cut(resource, "/")
	if !found || resType != "cluster" || name == "" {
		return "", false
	}
	return name, true
}

// nodegroupRefFromARN extracts (cluster, nodegroup) from an EKS nodegroup ARN
// (arn:aws:eks:<region>:<acct>:nodegroup/<cluster>/<ng>/<uuid>), reporting false
// for any other ARN shape.
func nodegroupRefFromARN(arn string) (string, string, bool) {
	service, _, _, resource, ok := resourcearn.Split(arn)
	if !ok || service != "eks" {
		return "", "", false
	}
	resType, rest, found := strings.Cut(resource, "/")
	if !found || resType != "nodegroup" {
		return "", "", false
	}
	seg := strings.SplitN(rest, "/", 3)
	if len(seg) < 2 || seg[0] == "" || seg[1] == "" {
		return "", "", false
	}
	return seg[0], seg[1], true
}

// namesIncarnation reports whether arn carries rec's UUID, so an ARN of a
// deleted group never reaches a re-created group of the same name.
func namesIncarnation(arn string, rec *NodegroupRecord) bool {
	_, want, _ := strings.CutLast(arn, "/")
	_, have, _ := strings.CutLast(rec.Arn, "/")
	return want == have
}

// eksTagErr maps a meta-store error to the AWS-visible tag-op error: a missing
// cluster surfaces as ResourceNotFound, everything else passes through.
func eksTagErr(err error) error {
	if errors.Is(err, ErrClusterNotFound) {
		return errors.New(awserrors.ErrorEKSResourceNotFound)
	}
	return err
}

// --- helpers ---

func notImpl() error { return errors.New(awserrors.ErrorNotImplemented) }

func validateCreateClusterInput(input *eks.CreateClusterInput, accountID string) error {
	if input == nil || input.Name == nil || *input.Name == "" {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	// The cluster role must be a role in the caller's own account.
	if roleAccount, _, err := auth.ParseRoleARN(aws.StringValue(input.RoleArn)); err != nil || roleAccount != accountID {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if input.ResourcesVpcConfig == nil || len(input.ResourcesVpcConfig.SubnetIds) == 0 {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	for _, sn := range input.ResourcesVpcConfig.SubnetIds {
		if sn == nil || *sn == "" {
			return errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}
	// The control plane image runs one Kubernetes version; an omitted version
	// takes it, as AWS takes its default.
	if v := input.Version; v != nil && *v != defaultK8sVersion {
		return awserrors.Errorf(awserrors.ErrorEKSInvalidParameter,
			"unsupported Kubernetes version %q, supported versions: %s", *v, defaultK8sVersion)
	}
	if input.AccessConfig != nil && input.AccessConfig.AuthenticationMode != nil {
		mode := *input.AccessConfig.AuthenticationMode
		switch mode {
		case "", eks.AuthenticationModeApi, eks.AuthenticationModeApiAndConfigMap:
			// Spinifex has no aws-auth ConfigMap path, but that side of
			// API_AND_CONFIG_MAP grants nothing here, so the cluster still runs
			// as API. Bare CONFIG_MAP falls to the default: no working auth path.
		default:
			return awserrors.Errorf(awserrors.ErrorInvalidParameter,
				"accessConfig.authenticationMode: %q is not a supported value, expected one of %q, %q",
				mode, eks.AuthenticationModeApi, eks.AuthenticationModeApiAndConfigMap)
		}
	}
	// AWS rejects disabling both public and private endpoint access — the
	// control plane would be unreachable.
	if v := input.ResourcesVpcConfig; v != nil &&
		v.EndpointPublicAccess != nil && !*v.EndpointPublicAccess &&
		v.EndpointPrivateAccess != nil && !*v.EndpointPrivateAccess {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return nil
}

// defaultPublicAccessCidr is the AWS-default allowed source range for a public
// cluster endpoint when the caller specifies none.
const defaultPublicAccessCidr = "0.0.0.0/0"

// endpointAccess resolves apiserver endpoint exposure from the request,
// applying AWS defaults (public on, private off) to omitted fields.
func endpointAccess(vpc *eks.VpcConfigRequest) (public, private bool) {
	public, private = true, false
	if vpc == nil {
		return public, private
	}
	if vpc.EndpointPublicAccess != nil {
		public = *vpc.EndpointPublicAccess
	}
	if vpc.EndpointPrivateAccess != nil {
		private = *vpc.EndpointPrivateAccess
	}
	return public, private
}

// publicAccessCidrs returns the allowed source ranges for a public endpoint,
// defaulting to 0.0.0.0/0 (AWS parity) when public access is on and none given.
// Nil for a private-only endpoint.
func publicAccessCidrs(vpc *eks.VpcConfigRequest, public bool) []string {
	if !public {
		return nil
	}
	if vpc != nil && len(vpc.PublicAccessCidrs) > 0 {
		return aws.StringValueSlice(vpc.PublicAccessCidrs)
	}
	return []string{defaultPublicAccessCidr}
}

// clusterJoinEndpoint is the apiserver URL nodegroup workers join through. With
// private access on, workers prefer the customer-VPC (Set A) private endpoint on
// :443 so a private-only cluster needs no NAT GW egress — the core 301 win.
// Otherwise (public-only, or no provisioned private endpoint) the published
// endpoint is used. For a private-only cluster meta.Endpoint already equals the
// private endpoint, so the two agree.
func clusterJoinEndpoint(meta *ClusterMeta) string {
	if meta.ResourcesVpcConfig != nil && meta.ResourcesVpcConfig.EndpointPrivateAccess && meta.PrivateEndpointIP != "" {
		return "https://" + net.JoinHostPort(meta.PrivateEndpointIP, strconv.FormatInt(clusterNLBListenPort, 10))
	}
	// Workers join by IP so cluster bring-up never waits on DNS resolution of the
	// published endpoint name (EndpointIP is a cert SAN like the DNS name).
	if meta.EndpointIP != "" {
		return "https://" + net.JoinHostPort(meta.EndpointIP, strconv.FormatInt(clusterNLBListenPort, 10))
	}
	return meta.Endpoint
}

// DesiredDNSChanges returns the UPSERT records for every endpoint-ready cluster
// across all account buckets, plus whether the enumeration was authoritative. Clusters
// live in per-account KV buckets, so a complete cross-tenant view requires
// reading every one: any bucket-read failure yields ok=false so the reconcile
// suppresses EKS pruning rather than delete a tenant's endpoint on a partial view.
func (s *EKSServiceImpl) DesiredDNSChanges() (changes []dns.Change, ok bool) {
	if s == nil || s.baseDomain == "" {
		return nil, false
	}
	js, err := jetstream.New(s.deps.NATSConn)
	if err != nil {
		return nil, false
	}
	names, err := accountBucketNames(s.bgCtx, s.deps.NATSConn)
	if err != nil {
		slog.Warn("DesiredDNSChanges: enumerate account buckets", "err", err)
		return nil, false
	}
	for _, name := range names {
		acctKV, err := js.KeyValue(s.bgCtx, name)
		if err != nil {
			return nil, false
		}
		clusters, err := listClusterNames(s.bgCtx, acctKV)
		if err != nil {
			return nil, false
		}
		for _, cluster := range clusters {
			meta, err := GetClusterMeta(s.bgCtx, acctKV, cluster)
			if err != nil {
				slog.Warn("DesiredDNSChanges: read cluster metadata", "bucket", name, "cluster", cluster, "err", err)
				return nil, false
			}
			if (meta.Status != ClusterStatusCreating && meta.Status != ClusterStatusActive) ||
				meta.EndpointDNSName == "" || meta.EndpointIP == "" {
				continue
			}
			changes = append(changes, dns.EKSChanges(
				dns.ActionUpsert, meta.EndpointDNSName, s.baseDomain, meta.EndpointIP,
			)...)
		}
	}
	return changes, true
}

func (s *EKSServiceImpl) markFailed(ctx context.Context, kv jetstream.KeyValue, name string) {
	if err := SetClusterStatus(ctx, kv, name, ClusterStatusFailed); err != nil && !errors.Is(err, ErrClusterDeleting) {
		slog.Warn("CreateCluster: SetClusterStatus(FAILED) failed", "cluster", name, "err", err)
	}
}

// spawnBootstrap launches the one-shot NATS bootstrap subscriber for a cluster.
// kinds nil means a fresh CreateCluster (wait on all four subjects); a non-nil
// subset is a daemon-restart resume that waits only on the missing artifacts.
func (s *EKSServiceImpl) spawnBootstrap(accountID, clusterName string, kv jetstream.KeyValue, kinds []string) {
	boot, err := NewNATSBootstrap(s.deps.NATSConn, kv, s.deps.MasterKey, accountID, clusterName)
	if err != nil {
		slog.Error("spawnBootstrap: NewNATSBootstrap failed", "cluster", clusterName, "err", err)
		return
	}
	ctx, cancel := context.WithCancel(s.bgCtx)
	key := clusterLeaseName(accountID, clusterName)
	entry := &bootstrapRun{cancel: cancel}
	s.bootstrapMu.Lock()
	if s.bootstraps == nil {
		s.bootstraps = map[string]*bootstrapRun{}
	}
	if prev := s.bootstraps[key]; prev != nil {
		prev.cancel()
	}
	s.bootstraps[key] = entry
	s.bootstrapMu.Unlock()
	go func() {
		defer func() {
			cancel()
			s.bootstrapMu.Lock()
			if s.bootstraps[key] == entry {
				delete(s.bootstraps, key)
			}
			s.bootstrapMu.Unlock()
		}()
		err := boot.RunForKinds(ctx, kinds)
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		// Bootstrap died without collecting all requested artifacts. Without
		// this the cluster sits in CREATING forever — fail it so
		// DescribeCluster surfaces the cause and DeleteCluster can reclaim the
		// resources.
		slog.Warn("NATSBootstrap exited; marking cluster FAILED", "cluster", clusterName, "err", err)
		if markErr := MarkClusterFailed(s.bgCtx, kv, clusterName, "bootstrap failed: "+err.Error()); markErr != nil &&
			!errors.Is(markErr, ErrClusterNotFound) {
			slog.Error("spawnBootstrap: MarkClusterFailed", "cluster", clusterName, "err", markErr)
		}
	}()
}

// bootstrapRun is one running bootstrap subscriber; its pointer identifies the
// map entry so an exiting run removes only its own.
type bootstrapRun struct {
	cancel context.CancelFunc
}

// stopBootstrap cancels this process's bootstrap subscriber for a cluster, so
// a cluster being torn down stops collecting artifacts into its prefix.
func (s *EKSServiceImpl) stopBootstrap(accountID, clusterName string) {
	key := clusterLeaseName(accountID, clusterName)
	s.bootstrapMu.Lock()
	run := s.bootstraps[key]
	delete(s.bootstraps, key)
	s.bootstrapMu.Unlock()
	if run != nil {
		run.cancel()
	}
}

func (s *EKSServiceImpl) spawnReconciler(accountID, clusterName string, _ *ClusterMeta) {
	acctKV, err := s.accountBucket(s.bgCtx, accountID)
	if err != nil {
		slog.Error("spawnReconciler: account bucket", "err", err)
		return
	}
	// Health gates on the control plane's NATS self-report, not an HTTP probe:
	// k3s binds the apiserver to the VPC node-ip, unreachable from the host. The
	// CP publishes {healthz,node_count} on the mgmt bus the daemon already shares.
	stateSubject := StateSubject(accountID, clusterName)
	addonStatusSubject := eksv1.AddonStatusSubject(accountID, clusterName)
	opts := []ReconcilerOption{
		WithStateSource(s.deps.NATSConn, stateSubject),
		WithAddonStatusSource(s.deps.NATSConn, addonStatusSubject, s.addons()),
	}
	if s.deps.CPControl != nil {
		// The control-plane VMs are launched under the system account (see
		// placeControlPlane), not the customer account that owns the cluster
		// record. CP describe/recover must therefore run as the system account —
		// the customer account cannot see or own its own cluster's CP VMs.
		opts = append(opts, WithCPInstanceControl(cpControlAdapter{ctl: s.deps.CPControl, accountID: awsidentifiers.GlobalAccountID}))
		// Member-count reconcile: replace a terminated/gone CP member with a fresh
		// one that joins the surviving quorum. The service replays the persisted
		// create template; gated on CPControl since replacement needs member describe.
		opts = append(opts, WithCPProvisioner(s))
		// Last-resort etcd quorum-reformation: when every member is VM-running but
		// etcd never reformed after a simultaneous restart, drive a k3s cluster-reset
		// via per-member recovery directives the on-VM agent applies on boot.
		opts = append(opts, WithEtcdResetRecovery(0, 0, 0))
	}
	spawn := func(ctx context.Context, _, _ string) (func(), <-chan struct{}, error) {
		return RunClusterReconciler(ctx, s.leases.Get(clusterLeaseName(accountID, clusterName)), acctKV, accountID, clusterName, "", opts...)
	}
	if err := s.registry.Spawn(s.bgCtx, accountID, clusterName, spawn); err != nil {
		slog.Error("spawnReconciler: registry spawn", "cluster", clusterName, "err", err)
	}
}

// eksPlatformVersion is the platform build DescribeCluster reports. AWS bumps
// this per Kubernetes patch/security release; Spinifex has no such release
// train yet, so every cluster reports the same stable value.
const eksPlatformVersion = "eks.1"

// defaultServiceIPv4CIDR is the service CIDR every cluster genuinely runs: k3s's
// own built-in default (see coredns-mulga.yaml's 10.43.0.10 clusterIP). No
// per-cluster --service-cidr flag is ever threaded through, so this is the real
// value in force, not a synthesised guess.
const defaultServiceIPv4CIDR = "10.43.0.0/16"

// defaultClusterSupportType is projected when the caller specified no
// upgradePolicy, matching the AWS-documented default.
const defaultClusterSupportType = eks.SupportTypeStandard

// clusterNetworkConfigFromInput captures the requested Kubernetes network
// config verbatim; nil if the caller specified none of it.
func clusterNetworkConfigFromInput(n *eks.KubernetesNetworkConfigRequest) *ClusterNetworkConfig {
	if n == nil {
		return nil
	}
	// The request shape has no ServiceIpv6Cidr — AWS derives it itself from the
	// unique-local range; a caller can only ask for ipFamily and (for ipv4) a
	// custom ServiceIpv4Cidr.
	cfg := &ClusterNetworkConfig{
		IpFamily:        aws.StringValue(n.IpFamily),
		ServiceIpv4Cidr: aws.StringValue(n.ServiceIpv4Cidr),
	}
	if cfg.IpFamily == "" && cfg.ServiceIpv4Cidr == "" {
		return nil
	}
	return cfg
}

// clusterNetworkConfigToAWS projects the stored network config, falling back to
// the real ipv4/10.43.0.0/16 values every cluster actually runs when the
// caller (or a record predating this field) specified none.
func clusterNetworkConfigToAWS(meta *ClusterNetworkConfig) *eks.KubernetesNetworkConfigResponse {
	ipFamily := eks.IpFamilyIpv4
	if meta != nil && meta.IpFamily != "" {
		ipFamily = meta.IpFamily
	}
	out := &eks.KubernetesNetworkConfigResponse{IpFamily: aws.String(ipFamily)}
	if ipFamily == eks.IpFamilyIpv6 {
		if meta != nil && meta.ServiceIpv6Cidr != "" {
			out.ServiceIpv6Cidr = aws.String(meta.ServiceIpv6Cidr)
		}
		return out
	}
	serviceCidr := defaultServiceIPv4CIDR
	if meta != nil && meta.ServiceIpv4Cidr != "" {
		serviceCidr = meta.ServiceIpv4Cidr
	}
	out.ServiceIpv4Cidr = aws.String(serviceCidr)
	return out
}

// clusterUpgradePolicyFromInput captures the requested upgrade policy verbatim;
// nil if the caller specified none.
func clusterUpgradePolicyFromInput(u *eks.UpgradePolicyRequest) *ClusterUpgradePolicyMeta {
	if u == nil || aws.StringValue(u.SupportType) == "" {
		return nil
	}
	return &ClusterUpgradePolicyMeta{SupportType: aws.StringValue(u.SupportType)}
}

// clusterUpgradePolicyToAWS projects the stored upgrade policy, falling back to
// the AWS-standard default when none was requested (or the record predates
// this field).
func clusterUpgradePolicyToAWS(meta *ClusterUpgradePolicyMeta) *eks.UpgradePolicyResponse {
	supportType := defaultClusterSupportType
	if meta != nil && meta.SupportType != "" {
		supportType = meta.SupportType
	}
	return &eks.UpgradePolicyResponse{SupportType: aws.String(supportType)}
}

// allClusterLogTypes lists every EKS control-plane log type, used to report an
// honest "everything disabled" default when no logging was requested.
var allClusterLogTypes = []string{
	eks.LogTypeApi,
	eks.LogTypeAudit,
	eks.LogTypeAuthenticator,
	eks.LogTypeControllerManager,
	eks.LogTypeScheduler,
}

// clusterLoggingFromInput captures the requested clusterLogging list verbatim,
// including disabled entries; nil if the caller specified none.
func clusterLoggingFromInput(l *eks.Logging) []ClusterLogSetup {
	if l == nil || len(l.ClusterLogging) == 0 {
		return nil
	}
	out := make([]ClusterLogSetup, 0, len(l.ClusterLogging))
	for _, ls := range l.ClusterLogging {
		if ls == nil {
			continue
		}
		out = append(out, ClusterLogSetup{
			Types:   aws.StringValueSlice(ls.Types),
			Enabled: aws.BoolValue(ls.Enabled),
		})
	}
	return out
}

// clusterLoggingToAWS projects the stored logging config. No control-plane
// logging is ever actually exported, so an empty/absent request (or a record
// predating this field) honestly reports every known type disabled rather
// than omitting the block.
func clusterLoggingToAWS(stored []ClusterLogSetup) *eks.Logging {
	entries := stored
	if len(entries) == 0 {
		entries = []ClusterLogSetup{{Types: allClusterLogTypes, Enabled: false}}
	}
	setups := make([]*eks.LogSetup, 0, len(entries))
	for _, e := range entries {
		setups = append(setups, &eks.LogSetup{
			Types:   aws.StringSlice(e.Types),
			Enabled: aws.Bool(e.Enabled),
		})
	}
	return &eks.Logging{ClusterLogging: setups}
}

func clusterMetaToAWS(meta *ClusterMeta) *eks.Cluster {
	if meta == nil {
		return nil
	}
	out := &eks.Cluster{
		Name:      aws.String(meta.Name),
		Arn:       aws.String(meta.Arn),
		Status:    aws.String(string(meta.Status)),
		Version:   aws.String(meta.Version),
		RoleArn:   aws.String(meta.RoleArn),
		CreatedAt: aws.Time(meta.CreatedAt),
	}
	if meta.Endpoint != "" {
		out.Endpoint = aws.String(meta.Endpoint)
	}
	if meta.OIDCIssuer != "" {
		out.Identity = &eks.Identity{Oidc: &eks.OIDC{Issuer: aws.String(meta.OIDCIssuer)}}
	}
	if meta.CertificateAuthorityB64 != "" {
		out.CertificateAuthority = &eks.Certificate{Data: aws.String(meta.CertificateAuthorityB64)}
	}
	if meta.ResourcesVpcConfig != nil {
		out.ResourcesVpcConfig = &eks.VpcConfigResponse{
			SubnetIds:             aws.StringSlice(meta.ResourcesVpcConfig.SubnetIds),
			SecurityGroupIds:      aws.StringSlice(meta.ResourcesVpcConfig.SecurityGroupIds),
			VpcId:                 aws.String(meta.ResourcesVpcConfig.VpcId),
			EndpointPublicAccess:  aws.Bool(meta.ResourcesVpcConfig.EndpointPublicAccess),
			EndpointPrivateAccess: aws.Bool(meta.ResourcesVpcConfig.EndpointPrivateAccess),
			PublicAccessCidrs:     aws.StringSlice(meta.ResourcesVpcConfig.PublicAccessCidrs),
		}
		if meta.ResourcesVpcConfig.ClusterSecurityGroupId != "" {
			out.ResourcesVpcConfig.ClusterSecurityGroupId = aws.String(meta.ResourcesVpcConfig.ClusterSecurityGroupId)
		}
	}
	out.KubernetesNetworkConfig = clusterNetworkConfigToAWS(meta.KubernetesNetworkConfig)
	bootstrapAdmin := true
	if meta.BootstrapClusterCreatorAdminPermissions != nil {
		bootstrapAdmin = *meta.BootstrapClusterCreatorAdminPermissions
	}
	// Empty covers a record persisted before this field, or an unset request;
	// both mean the AWS-default API mode.
	authMode := meta.AuthenticationMode
	if authMode == "" {
		authMode = eks.AuthenticationModeApi
	}
	out.AccessConfig = &eks.AccessConfigResponse{
		AuthenticationMode:                      aws.String(authMode),
		BootstrapClusterCreatorAdminPermissions: aws.Bool(bootstrapAdmin),
	}
	out.PlatformVersion = aws.String(eksPlatformVersion)
	out.UpgradePolicy = clusterUpgradePolicyToAWS(meta.UpgradePolicy)
	out.Logging = clusterLoggingToAWS(meta.Logging)
	var issues []*eks.ClusterIssue
	if meta.HealthIssue != "" {
		issues = append(issues, &eks.ClusterIssue{
			Code:    aws.String(eks.ClusterIssueCodeClusterUnreachable),
			Message: aws.String(meta.HealthIssue),
		})
	}
	// A stuck delete names its step in tenant words only; LastDeleteReapError
	// carries system-account IDs and stays operator-side.
	if meta.Status == ClusterStatusDeleting && meta.DeleteFailedStep != "" {
		issues = append(issues, &eks.ClusterIssue{
			Code:    aws.String(eks.ClusterIssueCodeInternalFailure),
			Message: aws.String("Cluster deletion has not completed and is being retried. Waiting on: " + meta.DeleteFailedStep + "."),
		})
	}
	// StatusReason is the launch-failure cause MarkClusterFailed recorded; surface
	// it here too, since the real EKS DescribeCluster response has no dedicated
	// "why did CREATE_FAILED happen" field and Health.Issues is the analogue.
	if meta.Status == ClusterStatusFailed && meta.StatusReason != "" {
		issues = append(issues, &eks.ClusterIssue{
			Code:    aws.String(eks.ClusterIssueCodeInternalFailure),
			Message: aws.String(meta.StatusReason),
		})
	}
	if len(issues) > 0 {
		out.Health = &eks.ClusterHealth{Issues: issues}
	}
	if len(meta.Tags) > 0 {
		out.Tags = aws.StringMap(meta.Tags)
	}
	return out
}

// natsTransient reports whether err is a transient NATS/JetStream condition
// rather than a genuine fault. These occur in the post-restart window before
// the KV stream's Raft group has elected a leader: JetStream requests get no
// responder, time out, or the stream is briefly unreachable.
func natsTransient(err error) bool {
	return err != nil && (errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, nats.ErrNoStreamResponse) ||
		errors.Is(err, nats.ErrConnectionClosed))
}

// eksReadUnavailableOr maps a transient NATS/JetStream failure to a retryable
// ServiceUnavailable (503) so AWS clients back off and retry, instead of the
// daemon sanitizing an unrecognised wrapped error to a misleading 500
// InternalError. Non-transient errors pass through wrapped so real faults stay
// visible.
func eksReadUnavailableOr(err error, op string) error {
	if natsTransient(err) {
		slog.Warn("EKS read temporarily unavailable", "op", op, "err", err)
		return errors.New(awserrors.ErrorServiceUnavailable)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func listClusterNames(ctx context.Context, kv jetstream.KeyValue) ([]string, error) {
	keys, err := kv.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("kv keys: %w", err)
	}
	suffix := "/meta"
	names := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		rest, prefixed := strings.CutPrefix(k, "clusters/")
		name, suffixed := strings.CutSuffix(rest, suffix)
		if !prefixed || !suffixed {
			continue
		}
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

func deref(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

// launchTemplateVersionReader is the narrow launch-template surface a worker
// launch needs: the same call EC2 RunInstances uses to expand a template.
type launchTemplateVersionReader interface {
	DescribeLaunchTemplateVersions(ctx context.Context, input *ec2.DescribeLaunchTemplateVersionsInput, accountID string) (*ec2.DescribeLaunchTemplateVersionsOutput, error)
}
