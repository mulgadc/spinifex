package elbv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	acmdomain "github.com/mulgadc/spinifex/spinifex/domains/acm"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/network/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// elbv2ManagedByTag is an alias for the shared tag key (kept for readability).
	elbv2ManagedByTag = tags.ManagedByKey
	// elbv2ManagedByValue is the tag value for ELBv2-managed resources.
	elbv2ManagedByValue = tags.ManagedByELBv2
	// elbv2LBTag is the tag key storing the parent LB ARN on managed ENIs.
	elbv2LBTag = tags.LBARNKey

	// heartbeatPersistInterval is how often a no-op heartbeat writes to KV.
	heartbeatPersistInterval = 60 * time.Second
	// lbProvisioningTimeout bounds how long an LB may sit in provisioning
	// waiting for its lb-agent's first heartbeat before the reaper marks it
	// failed. Kept below the e2e 5m wait so a wedged LB terminal-fails and the
	// harness can retry rather than time out.
	lbProvisioningTimeout = 4 * time.Minute
	// lbReaperInterval is how often the lifecycle reaper sweeps for stuck LBs.
	lbReaperInterval = 30 * time.Second

	// Health check fields are interpolated into the HAProxy template; restrict
	// to characters that cannot terminate or inject directives.
	maxHealthCheckPathLen    = 1024
	maxHealthCheckMatcherLen = 64
)

var (
	healthCheckPathRegex    = regexp.MustCompile(`^[A-Za-z0-9._~/?#%&=+-]+$`)
	healthCheckMatcherRegex = regexp.MustCompile(`^[0-9,-]+$`)
)

func validateHealthCheckPath(p string) error {
	if len(p) == 0 || len(p) > maxHealthCheckPathLen || !healthCheckPathRegex.MatchString(p) {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return nil
}

func validateHealthCheckMatcher(m string) error {
	if len(m) == 0 || len(m) > maxHealthCheckMatcherLen || !healthCheckMatcherRegex.MatchString(m) {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return nil
}

// resolveMgmtRoute returns the (gateway, target) for the lb-agent's host route to AWSGW.
// Multi-node: returns MgmtRoute{Gateway,Target}. Single-node internet-facing: no route
// (EIP provides SNAT). Single-node internal: route forced via br-mgmt IP.
func (s *ELBv2ServiceImpl) resolveMgmtRoute(scheme string) (gateway, target string) {
	if s.MgmtRouteGateway != "" && s.MgmtRouteTarget != "" {
		return s.MgmtRouteGateway, s.MgmtRouteTarget
	}
	if scheme == SchemeInternal && s.MgmtBridgeIP != "" && s.AdvertiseIP != "" {
		return s.MgmtBridgeIP, s.AdvertiseIP
	}
	if scheme == SchemeInternal {
		slog.Warn("resolveMgmtRoute: internal LB has no mgmt return route; lb-agent cannot reach AWSGW and the LB will stay provisioning",
			"mgmtRouteGateway", s.MgmtRouteGateway,
			"mgmtRouteTarget", s.MgmtRouteTarget,
			"mgmtBridgeIP", s.MgmtBridgeIP,
			"advertiseIP", s.AdvertiseIP)
	}
	return "", ""
}

// Ensure ELBv2ServiceImpl implements ELBv2Service at compile time.
var _ ELBv2Service = (*ELBv2ServiceImpl)(nil)

// ELBv2ServiceImpl implements ELBv2 operations with NATS JetStream persistence.
type ELBv2ServiceImpl struct {
	config           *config.Config
	store            *Store
	acmStore         *acmdomain.Store                    // resolves listener cert ARNs → PEM; nil-safe (HTTPS unavailable when nil)
	nc               *nats.Conn                          // NATS connection for JetStream KV store
	VPCService       *ec2vpc.VPCServiceImpl              // nil-safe: ENI ops skipped when nil (e.g. in tests)
	InstanceLauncher SystemInstanceLauncher              // nil-safe: system VM ops skipped when nil
	IAM              iamdomain.SystemInstanceRoleEnsurer // nil-safe: LB VM falls back to baked static creds when nil (tests set directly)
	// IAMProvider lazily resolves the IAM ensurer at launch time so it cannot
	// race the NATS KV backend at daemon startup. Preferred over IAM when set.
	IAMProvider                func() iamdomain.SystemInstanceRoleEnsurer
	SystemAccessKey            string // System account access key for ALB agent SigV4 auth
	SystemSecretKey            string // System account secret key for ALB agent SigV4 auth
	GatewayURL                 string // AWS gateway URL for ALB agent outbound connections
	MgmtRouteGateway           string // br-mgmt IP (next-hop for mgmt route); empty when AWSGW is on 0.0.0.0
	MgmtRouteTarget            string // AWSGW bind IP to route via mgmt NIC
	MgmtBridgeIP               string // br-mgmt IP, populated whenever br-mgmt exists (single + multi node) for the internal-scheme fallback route
	AdvertiseIP                string // AdvertiseIP / WAN gateway, populated whenever set; used as the internal-scheme fallback route target on single-node
	CACert                     string // PEM-encoded CA certificate delivered to microvm guests via fw_cfg
	nodeID                     string
	region                     string
	dnsBaseDomain              string        // northstar default_domain; "" disables DNS registration (falls back to spinifex.local naming)
	systemInstanceType         string        // instance type for system VMs; resolved lazily via systemInstanceTypeFunc
	systemInstanceTypeFunc     func() string // returns the smallest available instance type
	systemInstanceTypeMu       sync.Mutex    // guards lazy resolution of systemInstanceType
	systemInstanceTypeResolved bool          // true once systemInstanceType has been resolved to a non-empty value
	ctx                        context.Context
	cancel                     context.CancelFunc
	hc                         *healthChecker
	reaperInterval             time.Duration // lifecycle reaper tick; 0 falls back to lbReaperInterval
	endpointServiceExists      func(ctx context.Context, serviceID string) (bool, error)

	recoveryLBIndexMu sync.Mutex
	recoveryLBIndex   map[string]*LoadBalancerRecord

	// launchWG tracks in-flight LB-VM launches from CreateLoadBalancer; not awaited
	// at shutdown to avoid blocking Close on a multi-minute boot. Exposed via
	// WaitLaunches so tests can join the background launch deterministically.
	launchWG sync.WaitGroup

	// clock is read by the gateway claim grace and target drain; nil is time.Now.
	clock func() time.Time
	// gatewayEndpoints lists the endpoints a gateway node serves; nil serves none.
	gatewayEndpoints GatewayEndpoints

	// nlbRealization is RealizationOVN when new network load balancers are
	// built from OVN rows; empty keeps the system VM realization.
	nlbRealization string
	// nlbVIPs reserves the private address of a mapping; nil uses VPCService.
	nlbVIPs nlbVIPAllocator
	// igws, eips and publicPool serve internet-facing OVN network load
	// balancers; without all three those stay on the system VM realization.
	igws       IGWAttachment
	eips       EIPHolder
	publicPool PublicPool
}

// WaitLaunches blocks until every in-flight asynchronous LB-VM launch started by
// CreateLoadBalancer has finished. Test-only join point.
func (s *ELBv2ServiceImpl) WaitLaunches() { s.launchWG.Wait() }

// NewELBv2ServiceImplWithNATS creates an ELBv2 service backed by JetStream KV.
// masterKey is the same deployment key the ACM service is constructed with;
// ELBv2 needs it to decrypt CertRecord.PrivateKey when resolving listener
// certificates, since it opens its own Store over the shared ACM bucket.
func NewELBv2ServiceImplWithNATS(cfg *config.Config, nc *nats.Conn, masterKey []byte) (*ELBv2ServiceImpl, error) {
	region := "us-east-1"
	nodeID := ""
	if cfg != nil {
		if cfg.Region != "" {
			region = cfg.Region
		}
		nodeID = cfg.Node
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Both KV stores open under the service lifetime context, so the constructor
	// has to establish it first.
	store, err := NewStore(ctx, nc)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create ELBv2 store: %w", err)
	}

	// ACM store shares JetStream KV; its bucket opens under the service lifetime
	// context. Fatal: a nil acmStore is indistinguishable from "certificate not
	// found" everywhere it is consulted (resolveCertPEM, validateListenerCerts),
	// so a construction failure here must fail the whole service rather than
	// silently degrade every HTTPS listener.
	acmStore, acmErr := acmdomain.NewStore(ctx, nc, masterKey)
	if acmErr != nil {
		cancel()
		return nil, fmt.Errorf("failed to create ELBv2 ACM store: %w", acmErr)
	}

	hc := newHealthChecker(store)

	svc := &ELBv2ServiceImpl{
		config:         cfg,
		store:          store,
		acmStore:       acmStore,
		nc:             nc,
		nodeID:         nodeID,
		region:         region,
		dnsBaseDomain:  dns.ResolveBaseDomain(cfg),
		ctx:            ctx,
		cancel:         cancel,
		hc:             hc,
		reaperInterval: lbReaperInterval,
	}
	hc.onChanged = svc.reRenderForTargetGroups
	if cfg != nil {
		switch cfg.ELBv2.NLBRealization {
		case "":
		case RealizationOVN:
			svc.nlbRealization = RealizationOVN
		default:
			slog.Warn("ELBv2 nlb_realization is not a known value; network load balancers keep the system VM realization",
				"nlb_realization", cfg.ELBv2.NLBRealization)
		}
	}
	return svc, nil
}

// Close cancels background goroutines.
func (s *ELBv2ServiceImpl) Close() {
	if s.cancel != nil {
		s.cancel()
	}
}

// ResetTargetHealthOnStartup resets every non-draining target to "initial" so
// stale "healthy" state doesn't mislead DescribeTargetHealth after a restart;
// the next lb-agent heartbeat re-evaluates and converges within one interval.
func (s *ELBv2ServiceImpl) ResetTargetHealthOnStartup(ctx context.Context) error {
	if s == nil || s.store == nil {
		return nil
	}
	tgs, err := s.store.ListTargetGroups(ctx)
	if err != nil {
		return fmt.Errorf("list target groups: %w", err)
	}
	// The data-path leader owns the state of the targets of OVN load balancers.
	ovn, err := s.store.ovnServedTargetGroups(ctx)
	if err != nil {
		return fmt.Errorf("find target groups of OVN load balancers: %w", err)
	}
	resetTGs := 0
	resetTargets := 0
	for _, tg := range tgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ovn[tg.TargetGroupID] {
			continue
		}
		// Counted inside the CAS body and only added on commit, so a retried
		// attempt does not count the same target twice.
		reset := 0
		updated, err := s.store.UpdateTargetGroup(ctx, tg.TargetGroupID, func(rec *TargetGroupRecord) (bool, error) {
			reset = 0
			for i := range rec.Targets {
				t := &rec.Targets[i]
				// Draining state is driven by DeregisterTargets; don't clobber it.
				if t.HealthState == TargetHealthDraining {
					continue
				}
				if t.HealthState == TargetHealthInitial {
					continue
				}
				t.HealthState = TargetHealthInitial
				t.HealthDesc = "Target registration is in progress"
				reset++
			}
			return reset > 0, nil
		})
		if err != nil {
			if !errors.Is(err, ErrTargetGroupNotFound) {
				slog.Error("ResetTargetHealthOnStartup: persist failed",
					"tgId", tg.TargetGroupID, "err", err)
			}
			continue
		}
		if updated != nil && reset > 0 {
			resetTargets += reset
			resetTGs++
		}
	}
	if resetTargets > 0 {
		slog.Info("ELBv2: reset target health on startup",
			"targetsReset", resetTargets, "targetGroupsTouched", resetTGs)
	}
	return nil
}

// SetSystemInstanceTypeFunc sets a function that resolves the smallest available instance type.
func (s *ELBv2ServiceImpl) SetSystemInstanceTypeFunc(fn func() string) {
	s.systemInstanceTypeMu.Lock()
	defer s.systemInstanceTypeMu.Unlock()
	s.systemInstanceTypeFunc = fn
	s.systemInstanceType = ""
	s.systemInstanceTypeResolved = false
}

// getSystemInstanceType returns the instance type for system VMs, caching only non-empty results.
func (s *ELBv2ServiceImpl) getSystemInstanceType() string {
	s.systemInstanceTypeMu.Lock()
	defer s.systemInstanceTypeMu.Unlock()
	if s.systemInstanceTypeResolved {
		return s.systemInstanceType
	}
	if s.systemInstanceTypeFunc != nil {
		s.systemInstanceType = s.systemInstanceTypeFunc()
	}
	if s.systemInstanceType != "" {
		s.systemInstanceTypeResolved = true
	}
	return s.systemInstanceType
}

// buildLBAgentEnv returns the KEY=value blob written to /etc/conf.d/lb-agent via
// fw_cfg on the direct-boot path. Every lb-agent heartbeats over its on-link
// br-mgmt NIC (the mgmt-bridge URL): the heartbeat is control-plane and must
// survive a host reboot that strands the OVN/EIP data plane, so it never rides
// the WAN. mgmtGatewayURL falls back to the WAN URL when no mgmt bridge exists.
func (s *ELBv2ServiceImpl) buildLBAgentEnv(lbID string, staticCreds bool) string {
	// staticCreds false ⇒ no LB_ACCESS_KEY/LB_SECRET_KEY: the agent's signer
	// falls back to the AWS SDK chain, which reads IMDS instance-role creds.
	if !staticCreds {
		return fmt.Sprintf("LB_LB_ID=%s\nLB_GATEWAY_URL=%s\nLB_REGION=%s\n",
			lbID, s.mgmtGatewayURL(), s.region)
	}
	return fmt.Sprintf("LB_LB_ID=%s\nLB_GATEWAY_URL=%s\nLB_ACCESS_KEY=%s\nLB_SECRET_KEY=%s\nLB_REGION=%s\n",
		lbID, s.mgmtGatewayURL(), s.SystemAccessKey, s.SystemSecretKey, s.region)
}

// mgmtGatewayURL is the AWS gateway URL an lb-agent reaches over its on-link
// br-mgmt NIC (MgmtBridgeIP). The port is taken from the configured WAN
// GatewayURL so both paths target the same AWSGW listener. Falls back to the
// WAN URL when no mgmt bridge exists (e.g. dev-shim networking).
func (s *ELBv2ServiceImpl) mgmtGatewayURL() string {
	if s.MgmtBridgeIP == "" {
		return s.GatewayURL
	}
	port := "9999"
	if u, err := url.Parse(s.GatewayURL); err == nil && u.Port() != "" {
		port = u.Port()
	}
	return "https://" + net.JoinHostPort(s.MgmtBridgeIP, port)
}

// subnetCIDRForIP returns "ip/prefixlen" from a host IP and subnet CIDR block.
// Returns empty string on parse failure.
func subnetCIDRForIP(hostIP, subnetCIDR string) string {
	_, ipNet, err := net.ParseCIDR(subnetCIDR)
	if err != nil {
		return ""
	}
	ones, _ := ipNet.Mask.Size()
	return fmt.Sprintf("%s/%d", hostIP, ones)
}

// subnetGatewayIP derives the gateway IP (network address +1) from a subnet
// CIDR block. Returns empty string on parse failure.
func subnetGatewayIP(subnetCIDR string) string {
	_, ipNet, err := net.ParseCIDR(subnetCIDR)
	if err != nil {
		return ""
	}
	gw := ipNet.IP.To4()
	if gw == nil {
		return ""
	}
	gwCopy := make(net.IP, len(gw))
	copy(gwCopy, gw)
	gwCopy[3]++
	return gwCopy.String()
}

// buildMicrovmNICs constructs the NIC slice for a direct-boot microvm.
// NIC[0] is the primary VPC ENI; NIC[1] is the mgmt NIC (MAC/CIDR filled
// post-allocation); NIC[2+] are extra ENIs for multi-subnet ALBs.
func (s *ELBv2ServiceImpl) buildMicrovmNICs(primaryIP, primaryMAC, primarySubnetID, _, scheme string, extraENIs []ExtraENIInput, accountID string) []NICConfig {
	// Resolve primary subnet CIDR for NIC[0] prefix and gateway.
	primaryCIDR := ""
	primaryGateway := ""
	if s.VPCService != nil && primarySubnetID != "" {
		if subnet, err := s.VPCService.GetSubnet(accountID, primarySubnetID); err == nil && subnet != nil {
			primaryCIDR = subnetCIDRForIP(primaryIP, subnet.CidrBlock)
			primaryGateway = subnetGatewayIP(subnet.CidrBlock)
		} else {
			slog.Warn("buildMicrovmNICs: could not look up primary subnet", "subnetId", primarySubnetID, "err", err)
		}
	}

	nics := []NICConfig{
		// NIC[0]: primary VPC ENI — default route owner.
		{
			MAC:       primaryMAC,
			CIDR:      primaryCIDR,
			Gateway:   primaryGateway,
			IsDefault: true,
		},
	}

	// NIC[1]: mgmt NIC — daemon fills MAC/CIDR. Empty return from resolveMgmtRoute
	// intentionally skips the route for single-node internet-facing LBs.
	mgmtRouteGW, mgmtRouteTarget := s.resolveMgmtRoute(scheme)
	nics = append(nics, NICConfig{
		IsDefault: false,
		RouteDst:  mgmtRouteTarget, // AWSGW IP — destination to reach
		RouteVia:  mgmtRouteGW,     // br-mgmt IP — next-hop
	})

	// NIC[2+]: extra ENIs for multi-subnet ALBs.
	for _, extra := range extraENIs {
		extraCIDR := ""
		extraGateway := ""
		// Cross-account extras carry their own AccountID; the subnet record is
		// account-keyed, so resolve under it. Empty falls back to accountID.
		extraAccount := extra.AccountID
		if extraAccount == "" {
			extraAccount = accountID
		}
		if s.VPCService != nil && extra.SubnetID != "" {
			if subnet, err := s.VPCService.GetSubnet(extraAccount, extra.SubnetID); err == nil && subnet != nil {
				extraCIDR = subnetCIDRForIP(extra.ENIIP, subnet.CidrBlock)
				extraGateway = subnetGatewayIP(subnet.CidrBlock)
			} else {
				slog.Warn("buildMicrovmNICs: could not look up extra subnet", "subnetId", extra.SubnetID, "err", err)
			}
		}
		nics = append(nics, NICConfig{
			MAC:       extra.ENIMac,
			CIDR:      extraCIDR,
			Gateway:   extraGateway,
			IsDefault: false,
		})
	}

	return nics
}

// describeENIs resolves ENI IDs in one VPC call, keyed by NetworkInterfaceId.
// Returns an empty map when the VPC service is unavailable or the call errors.
func (s *ELBv2ServiceImpl) describeENIs(ctx context.Context, eniIDs []string, accountID string) map[string]*ec2.NetworkInterface {
	eniDetails := make(map[string]*ec2.NetworkInterface, len(eniIDs))
	if s.VPCService == nil || len(eniIDs) == 0 {
		return eniDetails
	}
	eniPtrs := make([]*string, 0, len(eniIDs))
	for _, id := range eniIDs {
		eniPtrs = append(eniPtrs, aws.String(id))
	}
	result, err := s.VPCService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: eniPtrs,
	}, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "VPC describe ENIs failed", "count", len(eniIDs), "err", err)
		return eniDetails
	}
	for _, eni := range result.NetworkInterfaces {
		if eni.NetworkInterfaceId != nil {
			eniDetails[*eni.NetworkInterfaceId] = eni
		}
	}
	return eniDetails
}

// buildExtraENIInputs builds ExtraENIInput for all non-primary ENIs (eniIDs[0] excluded).
// ENIs missing from eniDetails are skipped.
func buildExtraENIInputs(eniIDs []string, eniDetails map[string]*ec2.NetworkInterface) []ExtraENIInput {
	if len(eniIDs) <= 1 {
		return nil
	}
	extras := make([]ExtraENIInput, 0, len(eniIDs)-1)
	for i := 1; i < len(eniIDs); i++ {
		eni := eniDetails[eniIDs[i]]
		if eni == nil {
			continue
		}
		extras = append(extras, ExtraENIInput{
			ENIID:    eniIDs[i],
			ENIMac:   aws.StringValue(eni.MacAddress),
			ENIIP:    aws.StringValue(eni.PrivateIpAddress),
			SubnetID: aws.StringValue(eni.SubnetId),
		})
	}
	return extras
}

// lbVMLaunch is the outcome of booting the LB system VM. failed is true when
// the VM could not be launched; failReason carries the cause for State.Reason.
type lbVMLaunch struct {
	instanceID string
	vpcIP      string
	publicIP   string
	hostPorts  map[int]int
	failed     bool
	failReason string
}

// launchLBVM boots the system VM for a load balancer. The first ENI is the
// primary NIC; extras give multi-subnet data-plane presence. No-op when no
// launcher is configured. Shared by CreateLoadBalancer and SetSubnets.
func (s *ELBv2ServiceImpl) launchLBVM(ctx context.Context, lbID, scheme string, eniIDs, subnets []string, accountID string, crossAccountENIs []ExtraENIInput, trunk *TrunkInput) lbVMLaunch {
	var res lbVMLaunch
	if s.InstanceLauncher == nil || len(eniIDs) == 0 || len(subnets) == 0 {
		return res
	}

	eniDetails := s.describeENIs(ctx, eniIDs, accountID)
	primary := eniDetails[eniIDs[0]]
	primaryIP := ""
	primaryMAC := ""
	if primary != nil {
		primaryIP = aws.StringValue(primary.PrivateIpAddress)
		primaryMAC = aws.StringValue(primary.MacAddress)
	}

	// Same-account extras come from the (already-described) primary ENI set;
	// cross-account extras arrive fully populated (the caller created them in the
	// other account) and are not in eniDetails, so append them directly.
	extraENIInputs := buildExtraENIInputs(eniIDs, eniDetails)
	extraENIInputs = append(extraENIInputs, crossAccountENIs...)

	if s.GatewayURL == "" || s.SystemAccessKey == "" || s.SystemSecretKey == "" {
		slog.ErrorContext(ctx, "launchLBVM: system credentials not configured — cannot launch LB VM", "lbId", lbID)
		res.failed = true
		res.failReason = "system credentials not configured for LB VM launch"
		return res
	}

	// Prefer IMDS instance-role creds: attach a system instance profile so the
	// lb-agent authenticates with scoped, rotating credentials and no static
	// secret rides in fw_cfg. Falls back to baked system keys when IAM is unwired.
	// The role lives in the system account because the LB VM (and its ENI) run
	// there — IMDS resolves the profile under the instance's account.
	profileARN := s.ensureLBInstanceProfile(awsidentifiers.GlobalAccountID)

	nics := withTrunk(s.buildMicrovmNICs(primaryIP, primaryMAC, subnets[0], eniIDs[0], scheme, extraENIInputs, accountID), trunk)
	launchInput := &SystemInstanceInput{
		Trunk:                 trunk,
		InstanceType:          s.getSystemInstanceType(),
		SubnetID:              subnets[0],
		ENIID:                 eniIDs[0],
		ENIMac:                primaryMAC,
		ENIIP:                 primaryIP,
		ExtraENIs:             extraENIInputs,
		Scheme:                scheme,
		AccountID:             accountID,
		NICs:                  nics,
		LBAgentEnv:            s.buildLBAgentEnv(lbID, profileARN == ""),
		CACert:                s.CACert,
		IamInstanceProfileArn: profileARN,
	}
	// Dev-mode only: forward HTTP/HTTPS ports from host for local testing.
	// In production (VPC networking), traffic reaches the LB VM's VPC IP directly.
	if s.config != nil && s.config.Daemon.DevNetworking {
		launchInput.HostfwdPorts = []int{80, 443}
	}

	out, launchErr := s.InstanceLauncher.LaunchSystemInstance(launchInput)
	if launchErr != nil {
		slog.ErrorContext(ctx, "launchLBVM: failed to launch LB VM", "lbId", lbID, "err", launchErr)
		res.failed = true
		res.failReason = fmt.Sprintf("LB VM launch failed: %v", launchErr)
		return res
	}

	res.instanceID = out.InstanceID
	res.vpcIP = out.PrivateIP
	res.publicIP = out.PublicIP
	res.hostPorts = out.HostfwdMap
	slog.InfoContext(ctx, "launchLBVM: LB VM launched", "lbId", lbID, "instanceId", out.InstanceID, "ip", out.PrivateIP, "publicIp", out.PublicIP, "hostfwd", out.HostfwdMap)
	return res
}

// loadRecoveryLBIndex returns the instanceID→LB map, populated lazily.
// Errors are not cached so transient JetStream failures don't condemn recovery.
func (s *ELBv2ServiceImpl) loadRecoveryLBIndex(ctx context.Context) (map[string]*LoadBalancerRecord, error) {
	s.recoveryLBIndexMu.Lock()
	defer s.recoveryLBIndexMu.Unlock()
	if s.recoveryLBIndex != nil {
		return s.recoveryLBIndex, nil
	}
	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list lb records: %w", err)
	}
	index := make(map[string]*LoadBalancerRecord, len(lbs))
	for _, r := range lbs {
		if r.InstanceID != "" {
			index[r.InstanceID] = r
		}
	}
	s.recoveryLBIndex = index
	return s.recoveryLBIndex, nil
}

// invalidateRecoveryLBIndex forces the next recovery lookup to re-list LB records.
func (s *ELBv2ServiceImpl) invalidateRecoveryLBIndex() {
	s.recoveryLBIndexMu.Lock()
	s.recoveryLBIndex = nil
	s.recoveryLBIndexMu.Unlock()
}

// RebuildSystemInstanceInput reconstructs the launch input for host-reboot recovery.
// The instance→LB map is memoised so concurrent recovery candidates share one ListLoadBalancers call.
func (s *ELBv2ServiceImpl) RebuildSystemInstanceInput(rc RecoveryContext) (*SystemInstanceInput, error) {
	index, err := s.loadRecoveryLBIndex(s.ctx)
	if err != nil {
		return nil, err
	}
	lb := index[rc.InstanceID]
	if lb == nil {
		// Another node may have launched or relaunched this VM since the index was built.
		s.invalidateRecoveryLBIndex()
		if index, err = s.loadRecoveryLBIndex(s.ctx); err != nil {
			return nil, err
		}
		lb = index[rc.InstanceID]
	}
	if lb == nil {
		return nil, fmt.Errorf("no LB record references instance %s", rc.InstanceID)
	}
	if len(lb.Subnets) == 0 || len(lb.ENIs) == 0 {
		return nil, fmt.Errorf("lb %s has no subnets/ENIs to rebuild from", lb.LoadBalancerID)
	}

	eniDetails := s.describeENIs(s.ctx, lb.ENIs, lb.AccountID)
	// For multi-ENI LBs the VPC store must supply all MAC/IP/subnet details.
	if len(lb.ENIs) > 1 && len(eniDetails) < len(lb.ENIs) {
		return nil, fmt.Errorf("describe lb %s ENIs: got %d/%d", lb.LoadBalancerID, len(eniDetails), len(lb.ENIs))
	}
	primaryMAC := rc.ENIMac
	if primary := eniDetails[lb.ENIs[0]]; primary != nil {
		if mac := aws.StringValue(primary.MacAddress); mac != "" {
			primaryMAC = mac
		}
	}
	if primaryMAC == "" {
		return nil, fmt.Errorf("no MAC for primary ENI %s of lb %s", lb.ENIs[0], lb.LoadBalancerID)
	}
	extraENIs := buildExtraENIInputs(lb.ENIs, eniDetails)
	// Cross-account extras live in another account and aren't in lb.ENIs/eniDetails;
	// they were persisted fully populated, so re-attach them as-is.
	extraENIs = append(extraENIs, lb.CrossAccountENIs...)

	trunk := gatewayTrunk(lb.Type, lb.LoadBalancerID)
	nics := withTrunk(s.buildMicrovmNICs(lb.VPCIP, primaryMAC, lb.Subnets[0], lb.ENIs[0], lb.Scheme, extraENIs, lb.AccountID), trunk)
	// Re-inject mgmt NIC MAC/CIDR — buildMicrovmNICs leaves them blank.
	if len(nics) > 1 && rc.MgmtMAC != "" {
		nics[1].MAC = rc.MgmtMAC
		if rc.MgmtIP != "" {
			nics[1].CIDR = rc.MgmtIP + "/24"
		}
	}

	// Re-ensure the instance profile so a recovered LB VM keeps IMDS creds; the
	// ensure is idempotent and converges on the existing role/profile. The role
	// lives in the system account where the LB VM runs, not the LB owner account.
	profileARN := s.ensureLBInstanceProfile(awsidentifiers.GlobalAccountID)

	return &SystemInstanceInput{
		Trunk:                 trunk,
		InstanceType:          rc.InstanceType,
		SubnetID:              lb.Subnets[0],
		ENIID:                 lb.ENIs[0],
		ENIMac:                primaryMAC,
		ENIIP:                 lb.VPCIP,
		ExtraENIs:             extraENIs,
		Scheme:                lb.Scheme,
		AccountID:             lb.AccountID,
		NICs:                  nics,
		LBAgentEnv:            s.buildLBAgentEnv(lb.LoadBalancerID, profileARN == ""),
		CACert:                s.CACert,
		IamInstanceProfileArn: profileARN,
	}, nil
}

// resolveENIBindAddr looks up the private IP of the first ENI belonging to the ALB.
// Returns empty string if VPC service is unavailable or no ENIs exist.
func (s *ELBv2ServiceImpl) resolveENIBindAddr(ctx context.Context, lb *LoadBalancerRecord) string {
	if s.VPCService == nil || len(lb.ENIs) == 0 {
		return ""
	}

	result, err := s.VPCService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(lb.ENIs[0])},
	}, lb.AccountID)
	if err != nil || len(result.NetworkInterfaces) == 0 {
		slog.DebugContext(ctx, "Could not resolve ALB ENI bind address", "eniId", lb.ENIs[0], "err", err)
		return ""
	}

	if result.NetworkInterfaces[0].PrivateIpAddress != nil {
		return *result.NetworkInterfaces[0].PrivateIpAddress
	}
	return ""
}

// updateStoredConfig generates the data-plane config, hashes it, and stores it
// on the LB record. The agent fetches it on the next heartbeat when the hash changes.
func (s *ELBv2ServiceImpl) updateStoredConfig(ctx context.Context, lb *LoadBalancerRecord) error {
	// An OVN load balancer has no data-path VM; the intent pass compiles it.
	if lb.InstanceID == "" || lb.Realization == RealizationOVN {
		return nil
	}
	if lb.Type == LoadBalancerTypeGateway {
		// The node's heartbeat renders its configuration, so a request never
		// waits for the fan-out over the load balancer's endpoints.
		return nil
	}

	listeners, err := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "updateStoredConfig: failed to list listeners", "lbArn", lb.LoadBalancerArn, "err", err)
		return fmt.Errorf("list listeners: %w", err)
	}

	bindAddr := s.resolveENIBindAddr(ctx, lb)

	// Collect rules per listener and target groups referenced by listeners + rules.
	rulesByListener := make(map[string][]*RuleRecord)
	tgByArn := make(map[string]*TargetGroupRecord)

	loadTG := func(tgArn string) {
		if tgArn == "" {
			return
		}
		if _, ok := tgByArn[tgArn]; ok {
			return
		}
		tg, tgErr := s.store.replicaReads().GetTargetGroupByArn(ctx, tgArn)
		if tgErr != nil || tg == nil {
			slog.DebugContext(ctx, "updateStoredConfig: target group not found", "tgArn", tgArn)
			return
		}
		tgByArn[tgArn] = tg
	}

	for _, l := range listeners {
		for _, a := range l.DefaultActions {
			loadTG(a.TargetGroupArn)
		}
		rules, rErr := s.store.ListRulesByListener(ctx, l.ListenerArn)
		if rErr != nil {
			slog.ErrorContext(ctx, "updateStoredConfig: failed to list rules", "listenerArn", l.ListenerArn, "err", rErr)
			return fmt.Errorf("list rules: %w", rErr)
		}
		if len(rules) > 0 {
			rulesByListener[l.ListenerArn] = rules
		}
		for _, r := range rules {
			for _, a := range r.Actions {
				loadTG(a.TargetGroupArn)
			}
		}
	}

	certPEMByArn, err := s.resolveListenerCerts(ctx, listeners, lb.AccountID)
	if err != nil {
		slog.ErrorContext(ctx, "updateStoredConfig: failed to resolve certs", "lbId", lb.LoadBalancerID, "err", err)
		return fmt.Errorf("resolve certs: %w", err)
	}

	configContent, certFiles, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, rulesByListener, bindAddr, certPEMByArn)
	if err != nil {
		slog.ErrorContext(ctx, "updateStoredConfig: failed to generate config", "lbId", lb.LoadBalancerID, "err", err)
		return fmt.Errorf("generate config: %w", err)
	}

	// NLBs: the agent actively probes targets (nginx has no upstream probing).
	var healthTargets []HealthTargetSpec
	if lb.Type == LoadBalancerTypeNetwork {
		healthTargets = buildNLBHealthTargets(tgByArn)
	}
	// The agent re-fetches only when the hash moves, so probe settings are part of it.
	hashed := configContent
	if len(healthTargets) > 0 {
		probes, err := json.Marshal(healthTargets)
		if err != nil {
			return fmt.Errorf("marshal health targets: %w", err)
		}
		hashed += "\n# probes " + string(probes)
	}
	hash := configCertHash(hashed, certFiles)
	lb.ConfigText = configContent
	lb.ConfigHash = hash
	lb.CertFiles = certFiles
	lb.HealthTargets = healthTargets

	// Only the rendered fields are written, under CAS, so a concurrent heartbeat
	// or re-render of the same LB is never overwritten with a stale record.
	if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		rec.ConfigText = lb.ConfigText
		rec.ConfigHash = lb.ConfigHash
		rec.CertFiles = lb.CertFiles
		rec.HealthTargets = lb.HealthTargets
		return true, nil
	}); err != nil {
		slog.ErrorContext(ctx, "updateStoredConfig: failed to persist LB", "lbId", lb.LoadBalancerID, "err", err)
		return fmt.Errorf("persist LB: %w", err)
	}

	slog.InfoContext(ctx, "updateStoredConfig: config stored",
		"lbId", lb.LoadBalancerID, "hash", hash[:12], "size", len(configContent), "certs", len(certFiles))
	return nil
}

// reRenderForTargetGroups regenerates the stored config of every load balancer
// that references one of tgIDs, so a target health change reaches the data plane.
// The LB is re-read just before rendering and failures are logged, never returned.
func (s *ELBv2ServiceImpl) reRenderForTargetGroups(ctx context.Context, tgIDs []string) {
	changed := make(map[string]struct{}, len(tgIDs))
	for _, id := range tgIDs {
		changed[id] = struct{}{}
	}
	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "reRenderForTargetGroups: failed to list load balancers", "err", err)
		return
	}
	for _, listed := range lbs {
		tgs, err := s.store.TargetGroupsForLB(ctx, listed.LoadBalancerID)
		if err != nil {
			slog.ErrorContext(ctx, "reRenderForTargetGroups: failed to resolve target groups", "lbId", listed.LoadBalancerID, "err", err)
			continue
		}
		uses := false
		for _, tg := range tgs {
			if _, ok := changed[tg.TargetGroupID]; ok {
				uses = true
				break
			}
		}
		if !uses {
			continue
		}
		lb, err := s.store.replicaReads().GetLoadBalancer(ctx, listed.LoadBalancerID)
		if err != nil || lb == nil {
			slog.ErrorContext(ctx, "reRenderForTargetGroups: failed to re-read load balancer", "lbId", listed.LoadBalancerID, "err", err)
			continue
		}
		if err := s.updateStoredConfig(ctx, lb); err != nil {
			slog.ErrorContext(ctx, "reRenderForTargetGroups: re-render failed", "lbId", lb.LoadBalancerID, "err", err)
		}
	}
}

// resolveListenerCerts resolves each distinct certificate ARN to its combined PEM.
// Returns nil for HTTP-only listeners.
func (s *ELBv2ServiceImpl) resolveListenerCerts(ctx context.Context, listeners []*ListenerRecord, accountID string) (map[string]string, error) {
	var out map[string]string
	for _, l := range listeners {
		for _, c := range l.Certificates {
			if _, ok := out[c.CertificateArn]; ok {
				continue
			}
			pem, err := s.resolveCertPEM(ctx, c.CertificateArn, accountID)
			if errors.Is(err, errCertNoMaterial) {
				// Leave it out so the renderer skips it and the other frontends still load.
				slog.WarnContext(ctx, "resolveListenerCerts: certificate has no material, not staged", "certArn", c.CertificateArn)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("cert %s: %w", c.CertificateArn, err)
			}
			if out == nil {
				out = make(map[string]string)
			}
			out[c.CertificateArn] = pem
		}
	}
	return out, nil
}

// errCertNoMaterial means the ACM record has no leaf or no private key, for
// example a certificate that is still PENDING_VALIDATION.
var errCertNoMaterial = errors.New("certificate has no issued material")

// resolveCertPEM loads a certificate from ACM and returns its combined PEM
// (leaf + chain + key). Cross-account certs are treated as absent.
func (s *ELBv2ServiceImpl) resolveCertPEM(ctx context.Context, arn, accountID string) (string, error) {
	if s.acmStore == nil {
		return "", errors.New(awserrors.ErrorELBv2CertificateNotFound)
	}
	rec, err := s.acmStore.GetCert(ctx, arn)
	if err != nil {
		return "", fmt.Errorf("get cert: %w", err)
	}
	if rec == nil || rec.AccountID != accountID {
		return "", errors.New(awserrors.ErrorELBv2CertificateNotFound)
	}
	if strings.TrimSpace(rec.Certificate) == "" || strings.TrimSpace(rec.PrivateKey) == "" {
		return "", errCertNoMaterial
	}

	var b strings.Builder
	b.WriteString(strings.TrimRight(rec.Certificate, "\n"))
	b.WriteByte('\n')
	if rec.CertificateChain != "" {
		b.WriteString(strings.TrimRight(rec.CertificateChain, "\n"))
		b.WriteByte('\n')
	}
	b.WriteString(strings.TrimRight(rec.PrivateKey, "\n"))
	b.WriteByte('\n')
	return b.String(), nil
}

// validateListenerCerts confirms every certificate ARN resolves in the ACM store,
// is owned by the account and has issued material. Rejects at the API boundary to avoid silently
// freezing data-plane convergence at config-render time.
func (s *ELBv2ServiceImpl) validateListenerCerts(ctx context.Context, certs []ListenerCertificate, accountID string) error {
	if s.acmStore == nil {
		return nil
	}
	for _, c := range certs {
		_, err := s.resolveCertPEM(ctx, c.CertificateArn, accountID)
		if err == nil {
			continue
		}
		if errors.Is(err, errCertNoMaterial) || errors.Is(err, jetstream.ErrInvalidKey) ||
			err.Error() == awserrors.ErrorELBv2CertificateNotFound {
			return errors.New(awserrors.ErrorELBv2CertificateNotFound)
		}
		slog.ErrorContext(ctx, "validateListenerCerts: read certificate failed", "certArn", c.CertificateArn, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

// configCertHash hashes the config and all cert files so a cert rotation triggers
// an agent reload even when the config text is unchanged.
func configCertHash(configContent string, certFiles map[string]string) string {
	h := sha256.New()
	h.Write([]byte(configContent))
	paths := slices.Sorted(maps.Keys(certFiles))
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write([]byte(certFiles[p]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// updateStoredConfigForTargetGroup finds all LBs that reference the given target
// group (via listeners) and updates their stored config.
func (s *ELBv2ServiceImpl) updateStoredConfigForTargetGroup(ctx context.Context, tgArn string) error {
	allListeners, err := s.store.ListListeners(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "updateStoredConfigForTargetGroup: failed to list listeners", "err", err)
		return fmt.Errorf("list listeners: %w", err)
	}

	lbArns := make(map[string]bool)
	for _, l := range allListeners {
		for _, a := range l.DefaultActions {
			if a.TargetGroupArn == tgArn {
				lbArns[l.LoadBalancerArn] = true
			}
		}
	}

	// Rules may forward to a TG even if the listener default action does not.
	allRules, rulesErr := s.store.ListRules(ctx)
	if rulesErr != nil {
		slog.ErrorContext(ctx, "updateStoredConfigForTargetGroup: failed to list rules", "err", rulesErr)
		return fmt.Errorf("list rules: %w", rulesErr)
	}
	listenerLB := make(map[string]string, len(allListeners))
	for _, l := range allListeners {
		listenerLB[l.ListenerArn] = l.LoadBalancerArn
	}
	for _, r := range allRules {
		for _, a := range r.Actions {
			if a.TargetGroupArn != tgArn {
				continue
			}
			if lbArn, ok := listenerLB[r.ListenerArn]; ok {
				lbArns[lbArn] = true
			}
		}
	}

	for lbArn := range lbArns {
		lb, lbErr := s.store.replicaReads().GetLoadBalancerByArn(ctx, lbArn)
		if lbErr != nil || lb == nil {
			continue
		}
		if err := s.updateStoredConfig(ctx, lb); err != nil {
			return err
		}
	}
	return nil
}

// UpdateStoredConfigForCert re-renders every load balancer that references
// certArn, per the ACM InUseBy index, after new material has been written
// under that ARN. Mirrors updateStoredConfigForTargetGroup: a load balancer
// that no longer exists is skipped, and updateStoredConfig itself no-ops for
// one that hasn't gone active (lb.InstanceID == ""), so neither can fail the
// certificate write that triggered the fan-out. Zero load balancers in the
// index is a no-op.
func (s *ELBv2ServiceImpl) UpdateStoredConfigForCert(ctx context.Context, certArn string) error {
	if s.acmStore == nil {
		return nil
	}
	rec, err := s.acmStore.GetCert(ctx, certArn)
	if err != nil {
		slog.ErrorContext(ctx, "UpdateStoredConfigForCert: failed to load cert", "certArn", certArn, "err", err)
		return fmt.Errorf("get cert: %w", err)
	}
	if rec == nil {
		return nil
	}

	// InUseBy is already a de-duplicated set of LB ARNs, but re-key it here
	// too so two listeners on the same LB never trigger a double render.
	lbArns := make(map[string]bool, len(rec.InUseBy))
	for _, arn := range rec.InUseBy {
		lbArns[arn] = true
	}

	for lbArn := range lbArns {
		lb, lbErr := s.store.replicaReads().GetLoadBalancerByArn(ctx, lbArn)
		if lbErr != nil || lb == nil {
			continue
		}
		if err := s.updateStoredConfig(ctx, lb); err != nil {
			return err
		}
	}
	return nil
}

// certsUsedByLB returns the set of certificate ARNs referenced by any
// listener currently persisted for lbArn. Used to reconcile the ACM InUseBy
// index against listener mutations.
func (s *ELBv2ServiceImpl) certsUsedByLB(ctx context.Context, lbArn string) (map[string]bool, error) {
	listeners, err := s.store.ListListenersByLB(ctx, lbArn)
	if err != nil {
		return nil, err
	}
	used := make(map[string]bool, len(listeners))
	for _, l := range listeners {
		for _, c := range l.Certificates {
			used[c.CertificateArn] = true
		}
	}
	return used, nil
}

// syncCertInUseIndex reconciles the ACM InUseBy index for lbArn against a
// pre-mutation certificate-usage snapshot (from certsUsedByLB), adding or
// removing lbArn from each affected certificate's InUseBy set so the index
// keeps tracking listeners as currently persisted. Best-effort: errors are
// logged, not returned, since a listener mutation must not fail because
// bookkeeping on an unrelated index failed.
func (s *ELBv2ServiceImpl) syncCertInUseIndex(ctx context.Context, lbArn string, before map[string]bool) {
	if s.acmStore == nil {
		return
	}
	after, err := s.certsUsedByLB(ctx, lbArn)
	if err != nil {
		slog.ErrorContext(ctx, "syncCertInUseIndex: failed to list listeners", "lbArn", lbArn, "err", err)
		return
	}
	for arn := range before {
		if after[arn] {
			continue
		}
		if err := s.acmStore.RemoveInUseBy(ctx, arn, lbArn); err != nil {
			slog.ErrorContext(ctx, "syncCertInUseIndex: failed to remove InUseBy entry", "certArn", arn, "lbArn", lbArn, "err", err)
		}
	}
	for arn := range after {
		if before[arn] {
			continue
		}
		if err := s.acmStore.AddInUseBy(ctx, arn, lbArn); err != nil {
			slog.ErrorContext(ctx, "syncCertInUseIndex: failed to add InUseBy entry", "certArn", arn, "lbArn", lbArn, "err", err)
		}
	}
}

// ReconcileCertInUseIndex rebuilds the ACM InUseBy index from the listener
// records currently persisted. syncCertInUseIndex only ever runs on a listener
// mutation, so a listener that predates the index has no entry, and a
// certificate with an empty index neither fans out on renewal nor trips
// DeleteCertificate's in-use guard. Safe to call repeatedly: it writes only
// differences, so a converged index costs zero writes.
func (s *ELBv2ServiceImpl) ReconcileCertInUseIndex(ctx context.Context) error {
	if s.acmStore == nil {
		return nil
	}

	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		return fmt.Errorf("list load balancers: %w", err)
	}

	// certArn → the LB ARNs that should be indexed against it.
	desired := make(map[string]map[string]bool)
	for _, lb := range lbs {
		used, usedErr := s.certsUsedByLB(ctx, lb.LoadBalancerArn)
		if usedErr != nil {
			// Skipping one LB would silently drop its entries, which is the bug
			// being fixed, so give up rather than write a partial index.
			return fmt.Errorf("list listeners for %s: %w", lb.LoadBalancerArn, usedErr)
		}
		for arn := range used {
			if desired[arn] == nil {
				desired[arn] = make(map[string]bool)
			}
			desired[arn][lb.LoadBalancerArn] = true
		}
	}

	certs, err := s.acmStore.ListAllCertMetadata(ctx)
	if err != nil {
		return fmt.Errorf("list certificates: %w", err)
	}

	// Walking every certificate rather than only the referenced ones is what
	// makes this a rebuild and not just a backfill: it also drops entries naming
	// a load balancer that no longer exists.
	added, removed := 0, 0
	for _, rec := range certs {
		want := desired[rec.CertificateArn]
		have := make(map[string]bool, len(rec.InUseBy))
		for _, arn := range rec.InUseBy {
			have[arn] = true
		}

		for arn := range have {
			if want[arn] {
				continue
			}
			if err := s.acmStore.RemoveInUseBy(ctx, rec.CertificateArn, arn); err != nil {
				slog.ErrorContext(ctx, "ReconcileCertInUseIndex: failed to remove InUseBy entry",
					"certArn", rec.CertificateArn, "lbArn", arn, "err", err)
				continue
			}
			removed++
		}
		for arn := range want {
			if have[arn] {
				continue
			}
			if err := s.acmStore.AddInUseBy(ctx, rec.CertificateArn, arn); err != nil {
				slog.ErrorContext(ctx, "ReconcileCertInUseIndex: failed to add InUseBy entry",
					"certArn", rec.CertificateArn, "lbArn", arn, "err", err)
				continue
			}
			added++
		}
	}

	if added > 0 || removed > 0 {
		slog.InfoContext(ctx, "ReconcileCertInUseIndex: rebuilt ACM InUseBy index",
			"certificates", len(certs), "loadBalancers", len(lbs), "added", added, "removed", removed)
	}
	return nil
}

// LBAgentHeartbeat processes a heartbeat from an LB agent. On first heartbeat
// transitions LB provisioning→active, processes health, and returns the config hash.
func (s *ELBv2ServiceImpl) LBAgentHeartbeat(ctx context.Context, input *LBAgentHeartbeatInput, accountID string) (*LBAgentHeartbeatOutput, error) {
	if input.LBID == nil || *input.LBID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lbID := *input.LBID
	slog.DebugContext(ctx, "LBAgentHeartbeat received", "lbId", lbID, "accountId", accountID)
	lb, err := s.store.GetLoadBalancer(ctx, lbID)
	if err != nil {
		slog.ErrorContext(ctx, "LBAgentHeartbeat: failed to get LB", "lbId", lbID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || (lb.AccountID != accountID && accountID != awsidentifiers.GlobalAccountID) {
		// Log to distinguish a stuck-in-provisioning LB from one whose heartbeat never arrived.
		slog.WarnContext(ctx, "LBAgentHeartbeat: LB not found or account mismatch",
			"lbId", lbID, "accountId", accountID, "found", lb != nil)
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}
	// An OVN load balancer has no agent, and only the intent pass activates it.
	if lb.Realization == RealizationOVN {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}

	now := time.Now().UTC()
	heartbeatStale := now.Sub(lb.LastHeartbeat) >= heartbeatPersistInterval
	lb.LastHeartbeat = now

	// Both writes touch only the fields this heartbeat owns, under CAS, so a
	// concurrent config re-render of the same LB is never rolled back.
	activationLost := false
	switch {
	case lb.State == StateProvisioning:
		// First heartbeat: transition provisioning → active.
		activated := false
		committed, err := s.store.UpdateLoadBalancer(ctx, lbID, func(rec *LoadBalancerRecord) (bool, error) {
			activated = rec.State == StateProvisioning
			if activated {
				rec.State = StateActive
				rec.StateReason = ""
				rec.ActiveSince = now
			}
			rec.LastHeartbeat = now
			return true, nil
		})
		if err != nil {
			slog.ErrorContext(ctx, "LBAgentHeartbeat: failed to persist activation", "lbId", lbID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		lb = committed
		// A concurrent timeout can win the CAS; then report it and apply neither
		// config nor target health from this heartbeat.
		if lb.State != StateActive {
			activationLost = true
			break
		}
		if activated {
			slog.InfoContext(ctx, "LB transitioned to active via heartbeat", "lbId", lbID)
		}
		// Build data-plane config on activation: reactive calls during create
		// no-op while InstanceID is empty, so we build it now from existing listeners/targets.
		if err := s.updateStoredConfig(ctx, lb); err != nil {
			slog.ErrorContext(ctx, "LBAgentHeartbeat: failed to build config on activation", "lbId", lbID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	case heartbeatStale:
		// Refresh the heartbeat timestamp only; avoid writing the full record on every tick.
		if _, err := s.store.UpdateLoadBalancer(ctx, lbID, func(rec *LoadBalancerRecord) (bool, error) {
			rec.LastHeartbeat = now
			return true, nil
		}); err != nil {
			slog.ErrorContext(ctx, "LBAgentHeartbeat: failed to persist LB", "lbId", lbID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	// A gateway node converges here: GENEVE target changes do not render on
	// the request path, so each heartbeat renders and stores only on change.
	if lb.Type == LoadBalancerTypeGateway && lb.State == StateActive && !activationLost {
		served, err := s.storeGatewayConfig(ctx, lb)
		if err != nil {
			slog.ErrorContext(ctx, "LBAgentHeartbeat: failed to converge gateway config", "lbId", lbID, "err", err)
		}
		s.markServedEndpoints(ctx, lb, input, served)
	}

	s.recordDataPathEvidence(ctx, lb, input)

	// Process health report directly — no JSON round-trip needed.
	if len(input.Servers) > 0 && !activationLost {
		s.hc.handleHealthReportDirect(ctx, input.toHealthReport())
	}

	return &LBAgentHeartbeatOutput{
		Status:     aws.String(lb.State),
		ConfigHash: aws.String(lb.ConfigHash),
	}, nil
}

// GetLBConfig returns the stored HAProxy config and hash for a load balancer.
func (s *ELBv2ServiceImpl) GetLBConfig(ctx context.Context, input *GetLBConfigInput, accountID string) (*GetLBConfigOutput, error) {
	if input.LBID == nil || *input.LBID == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lbID := *input.LBID
	lb, err := s.store.GetLoadBalancer(ctx, lbID)
	if err != nil {
		slog.ErrorContext(ctx, "GetLBConfig: failed to get LB", "lbId", lbID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.Realization == RealizationOVN || (lb.AccountID != accountID && accountID != awsidentifiers.GlobalAccountID) {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}

	return &GetLBConfigOutput{
		ConfigText:    aws.String(lb.ConfigText),
		ConfigHash:    aws.String(lb.ConfigHash),
		CertFiles:     certFilesToSDK(lb.CertFiles),
		Engine:        aws.String(engineForType(lb.Type)),
		HealthTargets: healthTargetsToSDK(lb.HealthTargets),
	}, nil
}

// healthTargetsToSDK converts the stored health-target specs into the SDK
// HealthTarget slice delivered to the nginx agent.
func healthTargetsToSDK(specs []HealthTargetSpec) []*HealthTarget {
	if len(specs) == 0 {
		return nil
	}
	out := make([]*HealthTarget, 0, len(specs))
	for i := range specs {
		out = append(out, &HealthTarget{
			ServerName: aws.String(specs[i].ServerName),
			Address:    aws.String(specs[i].Address),
			Protocol:   aws.String(specs[i].Protocol),
			Path:       aws.String(specs[i].Path),
			Matcher:    aws.String(specs[i].Matcher),
		})
	}
	return out
}

// certFilesToSDK converts the stored path→PEM map into a sorted CertFile slice.
func certFilesToSDK(certFiles map[string]string) []*CertFile {
	if len(certFiles) == 0 {
		return nil
	}
	paths := slices.Sorted(maps.Keys(certFiles))
	out := make([]*CertFile, 0, len(paths))
	for _, p := range paths {
		out = append(out, &CertFile{Path: aws.String(p), PEM: aws.String(certFiles[p])})
	}
	return out
}

// resolveTargetIP looks up the private IP for an instance by finding its primary ENI.
// found is false when no ENI in the account is attached to the instance, which
// is how a non-existent instance shows; without a VPC service nothing is checked.
func (s *ELBv2ServiceImpl) resolveTargetIP(ctx context.Context, instanceID, accountID string) (ip string, found bool, err error) {
	if s.VPCService == nil {
		return "", true, nil
	}

	result, err := s.VPCService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("attachment.instance-id"), Values: []*string{aws.String(instanceID)}},
		},
	}, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "RegisterTargets: ENI lookup failed", "instanceId", instanceID, "err", err)
		return "", false, errors.New(awserrors.ErrorServerInternal)
	}
	// The filter matches wildcards, so require the attachment to name this exact instance.
	if len(result.NetworkInterfaces) == 0 || result.NetworkInterfaces[0].Attachment == nil ||
		aws.StringValue(result.NetworkInterfaces[0].Attachment.InstanceId) != instanceID {
		return "", false, nil
	}
	return aws.StringValue(result.NetworkInterfaces[0].PrivateIpAddress), true, nil
}

// resolveRegisteredTargetIP returns the private IP for a target being registered.
// For ip-type targets the ID is the IP; for instance targets it is resolved via
// the primary ENI, and found is false when the instance does not exist.
func (s *ELBv2ServiceImpl) resolveRegisteredTargetIP(ctx context.Context, targetType, id, accountID string) (ip string, found bool, err error) {
	switch targetType {
	case TargetTypeIP:
		if net.ParseIP(id) == nil {
			slog.WarnContext(ctx, "RegisterTargets: ip target id is not a valid IP", "id", id)
			return "", false, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		return id, true, nil
	default: // instance
		if net.ParseIP(id) != nil {
			slog.WarnContext(ctx, "RegisterTargets: instance target group given an IP address", "id", id)
			return "", false, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		return s.resolveTargetIP(ctx, id, accountID)
	}
}

// elbv2ResourceTypeFromArn extracts the resource type from an ELBv2 ARN. The
// gateway's policy resolver parses the same ARNs with the same rules, so the
// two cannot disagree about which object a request addresses.
func elbv2ResourceTypeFromArn(arn string) (resourcearn.ELBv2ResourceType, error) {
	parsed, ok := resourcearn.ParseELBv2(arn)
	if !ok {
		return "", errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return parsed.Kind, nil
}

// isCompatibleProtocol reports whether a listener protocol is compatible with a target group protocol.
func isCompatibleProtocol(listenerProto, tgProto string) bool {
	switch listenerProto {
	case "":
		return tgProto == ProtocolGENEVE
	case ProtocolHTTP, ProtocolHTTPS:
		return tgProto == ProtocolHTTP || tgProto == ProtocolHTTPS
	case ProtocolTCP:
		return tgProto == ProtocolTCP
	case ProtocolUDP:
		return tgProto == ProtocolUDP
	case ProtocolTLS:
		return tgProto == ProtocolTCP || tgProto == ProtocolTLS
	case ProtocolTCPUDP:
		return tgProto == ProtocolTCPUDP
	default:
		return false
	}
}

// --- Load Balancer operations ---

// CreateLoadBalancer provisions the LB and returns immediately with it in
// `provisioning` while the data-plane VM boots on a background goroutine
// (267.4: an inline multi-minute boot head-of-line-blocks the shared gateway
// responder, which then times out and re-publishes the create). Callers that
// need the LB's front-end address before proceeding — e.g. EKS, which bakes the
// IP into the control-plane apiserver cert SAN — must use CreateLoadBalancerSync.
func (s *ELBv2ServiceImpl) CreateLoadBalancer(ctx context.Context, input *elbv2.CreateLoadBalancerInput, accountID string) (*elbv2.CreateLoadBalancerOutput, error) {
	return s.createLoadBalancer(ctx, input, accountID, false, nil)
}

// CreateLoadBalancerSync creates the LB and drives its data-plane launch
// synchronously, so the returned LB already carries its LoadBalancerAddresses
// (LaunchSystemInstance is a bounded request/reply that returns the allocated
// front-end IP before the multi-minute guest boot). Use only from an
// off-responder worker — the launch blocks up to the system-instance timeout, so
// running it on the shared gateway responder would reintroduce 267.4. The LB
// still flips provisioning → active on the lb-agent's first heartbeat.
func (s *ELBv2ServiceImpl) CreateLoadBalancerSync(input *elbv2.CreateLoadBalancerInput, accountID string) (*elbv2.CreateLoadBalancerOutput, error) {
	return s.createLoadBalancer(context.Background(), input, accountID, true, nil)
}

// CreateClusterNLBSync creates an NLB synchronously (like CreateLoadBalancerSync)
// and also threads one or more cross-account ENIs onto the LB VM at launch. EKS
// uses it to give an otherwise system-VPC cluster NLB a customer-VPC (Set A)
// front-end, so in-VPC clients and workers reach the control plane privately
// while inheriting CP-level HA from the NLB target group. Each ExtraENIInput
// carries its own AccountID (the customer account that owns the Set A ENI).
func (s *ELBv2ServiceImpl) CreateClusterNLBSync(input *elbv2.CreateLoadBalancerInput, accountID string, crossAccountENIs []ExtraENIInput) (*elbv2.CreateLoadBalancerOutput, error) {
	return s.createLoadBalancer(context.Background(), input, accountID, true, crossAccountENIs)
}

func (s *ELBv2ServiceImpl) createLoadBalancer(ctx context.Context, input *elbv2.CreateLoadBalancerInput, accountID string, syncLaunch bool, crossAccountENIs []ExtraENIInput) (*elbv2.CreateLoadBalancerOutput, error) {
	if input.Name == nil || *input.Name == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	name := *input.Name

	tags, err := tagsFromSDK(input.Tags)
	if err != nil {
		return nil, err
	}

	// Resolve load balancer type — default to application (ALB).
	lbType := LoadBalancerTypeApplication
	if input.Type != nil && *input.Type != "" {
		lbType = *input.Type
		if lbType != LoadBalancerTypeApplication && lbType != LoadBalancerTypeNetwork && lbType != LoadBalancerTypeGateway {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}
	gateway := lbType == LoadBalancerTypeGateway
	if gateway {
		if err := s.validateGatewayCreate(ctx, input, flattenSubnetIDs(input.Subnets, input.SubnetMappings), accountID); err != nil {
			return nil, err
		}
	}

	// AWS caps a load balancer at 5 security groups (ALBs always; NLBs since Aug
	// 2023). NLBs with customer SGs skip the managed SG and let the caller own the
	// listener-port rules; NLBs without SGs keep the managed-SG default below.
	if len(input.SecurityGroups) > maxLBSecurityGroups {
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}

	// A gateway has no scheme in AWS. Its node is built as an internal one:
	// no public address, and the management route of an internal node.
	scheme := SchemeInternetFacing
	if gateway {
		scheme = SchemeInternal
	}
	if input.Scheme != nil && *input.Scheme != "" {
		scheme = *input.Scheme
		if scheme != SchemeInternetFacing && scheme != SchemeInternal {
			return nil, errors.New(awserrors.ErrorELBv2InvalidScheme)
		}
	}

	// Only ipv4 front ends are served, as SetIpAddressType enforces, and
	// Spinifex has no Outposts customer-owned address pools.
	if t := aws.StringValue(input.IpAddressType); t != "" && t != IPAddressTypeIPv4 {
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}
	if aws.StringValue(input.CustomerOwnedIpv4Pool) != "" {
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}

	subnets := flattenSubnetIDs(input.Subnets, input.SubnetMappings)

	var securityGroups []string
	for _, sg := range input.SecurityGroups {
		if sg != nil {
			securityGroups = append(securityGroups, *sg)
		}
	}

	// Calls that wait for the data path (EKS) stay on the system VM
	// realization, and so do internet-facing NLBs where the OVN realization
	// cannot give every subnet a public address.
	allocations := requestedAllocations(input.SubnetMappings)
	ovn := s.nlbRealization == RealizationOVN && lbType == LoadBalancerTypeNetwork &&
		(scheme == SchemeInternal || s.ovnServesPublic(subnets, allocations, accountID)) &&
		!syncLaunch && len(crossAccountENIs) == 0
	if ovn && scheme == SchemeInternal && len(allocations) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"An internal load balancer cannot have an Elastic IP address")
	}

	want := &LoadBalancerRecord{Type: lbType, Scheme: scheme, Subnets: subnets, SecurityGroups: securityGroups, Tags: tags}
	if ovn {
		want.RequestedAddresses = requestedMappingAddresses(input.SubnetMappings)
		for id, alloc := range allocations {
			if want.PublicAddresses == nil {
				want.PublicAddresses = map[string]PublicAddress{}
			}
			want.PublicAddresses[id] = PublicAddress{AllocationID: alloc}
		}
	}
	if out, err := s.repeatCreateLoadBalancer(ctx, want, name, accountID); out != nil || err != nil {
		return out, err
	}
	var ovnPlan ovnCreatePlan
	if ovn {
		var err error
		if ovnPlan, err = s.planOVNCreate(ctx, subnets, securityGroups, want.RequestedAddresses, accountID); err != nil {
			return nil, err
		}
		if scheme == SchemeInternetFacing {
			if err := s.planOVNPublic(ctx, &ovnPlan, allocations, accountID); err != nil {
				return nil, err
			}
		}
	}

	lbID := awsidentifiers.GenerateResourceID("lb")
	lbArn := resourcearn.FormatELBv2LoadBalancer(s.region, accountID, name, lbID, lbType)
	arnPathSegment := resourcearn.ELBv2LBPathSegment(lbType)
	dnsPrefix := ""
	if scheme == SchemeInternal {
		dnsPrefix = "internal-"
	}
	// Under the northstar base domain when configured so the DNSName actually
	// resolves; otherwise the legacy spinifex.local suffix (not northstar-served).
	elbZone := s.dnsBaseDomain
	if elbZone == "" {
		elbZone = "spinifex.local"
	}
	dnsName := dns.ELBName(dnsPrefix, name, lbID, s.region, elbZone)
	if gateway {
		dnsName = ""
	}

	// Atomically claim the name before ENI/VM work. SDK retries lose the claim;
	// orphaned claims from crashed creates are reclaimed. Every failure releases it.
	claimOK, claimDup, claimErr := s.store.ClaimLBName(ctx, name, accountID, lbID)
	if claimErr != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: name claim failed", "name", name, "err", claimErr)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if claimDup {
		// A create that won the claim may have persisted its record since the lookup above.
		if out, err := s.repeatCreateLoadBalancer(ctx, want, name, accountID); out != nil || err != nil {
			return out, err
		}
		return nil, errDuplicateLoadBalancerName(name)
	}
	if !claimOK {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if ovn {
		record := &LoadBalancerRecord{
			LoadBalancerArn:    lbArn,
			LoadBalancerID:     lbID,
			DNSName:            dnsName,
			Name:               name,
			Scheme:             scheme,
			Type:               lbType,
			Realization:        RealizationOVN,
			State:              StateProvisioning,
			VpcId:              ovnPlan.vpcID,
			SecurityGroups:     securityGroups,
			Subnets:            subnets,
			AvailZones:         ovnPlan.zones,
			RequestedAddresses: want.RequestedAddresses,
			PublicAddresses:    ovnPlan.public,
			IPAddressType:      IPAddressTypeIPv4,
			NodeID:             s.nodeID,
			Tags:               tags,
			AccountID:          accountID,
			CreatedAt:          time.Now().UTC(),
		}
		return s.createOVNLoadBalancer(ctx, record, ovnPlan)
	}

	// Create ENIs in each subnet (when VPC service is available)
	var eniIDs []string
	var availZones []AvailZoneInfo
	vpcID := ""
	var nlbManagedSGID string
	if s.VPCService != nil && len(subnets) > 0 {
		// An NLB without customer SGs gets a dedicated managed SG on all its ENIs
		// and CreateListener opens listener ports on it; otherwise the ENIs fall
		// back to the VPC default SG and inbound listener traffic is dropped. When
		// the caller supplies SGs they replace the managed SG and own the rules.
		eniGroups := securityGroups
		managedSG := s.createNLBManagedSG
		if gateway {
			managedSG = s.createGatewayManagedSG
		}
		if (lbType == LoadBalancerTypeNetwork || gateway) && len(securityGroups) == 0 {
			sgID, sgErr := managedSG(ctx, lbID, lbArn, subnets[0], accountID)
			if sgErr != nil {
				slog.ErrorContext(ctx, "CreateLoadBalancer: failed to create managed NLB SG", "lbId", lbID, "err", sgErr)
				s.releaseLBNameClaim(ctx, name, accountID, lbID)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			nlbManagedSGID = sgID
			eniGroups = []string{sgID}
		}
		for _, subnetID := range subnets {
			eniIn := &ec2.CreateNetworkInterfaceInput{
				SubnetId:    aws.String(subnetID),
				Description: aws.String(lbENIDescription(arnPathSegment, name, lbID)),
				TagSpecifications: []*ec2.TagSpecification{
					{
						ResourceType: aws.String("network-interface"),
						Tags: []*ec2.Tag{
							{Key: aws.String(elbv2ManagedByTag), Value: aws.String(elbv2ManagedByValue)},
							{Key: aws.String(elbv2LBTag), Value: aws.String(lbArn)},
						},
					},
				},
			}
			// SG enforcement gates inbound traffic via ENI port-group membership set at
			// creation. NLBs use the managed SG; ALBs use customer SGs. Empty Groups
			// falls back to the VPC default SG inside CreateNetworkInterface.
			if len(eniGroups) > 0 {
				eniIn.Groups = aws.StringSlice(eniGroups)
			}
			eniOut, eniErr := s.createLBInterface(ctx, eniIn, lbType, accountID)
			if eniErr != nil {
				// Rollback so a partial ENI creation doesn't leak resources.
				s.rollbackLBInfra(ctx, eniIDs, nlbManagedSGID, name, accountID, lbID)
				slog.ErrorContext(ctx, "CreateLoadBalancer: failed to create ENI", "subnet", subnetID, "err", eniErr)
				return nil, errors.New(awserrors.ErrorELBv2SubnetNotFound)
			}

			eni := eniOut.NetworkInterface
			eniIDs = append(eniIDs, *eni.NetworkInterfaceId)

			if eni.VpcId != nil && vpcID == "" {
				vpcID = *eni.VpcId
			}
			az := ""
			if eni.AvailabilityZone != nil {
				az = *eni.AvailabilityZone
			}
			availZones = append(availZones, AvailZoneInfo{
				ZoneName: az,
				SubnetId: subnetID,
			})
		}
	}

	// VM boot is async to avoid blocking the gateway responder. The create
	// returns provisioning immediately; launcher-less deployments are active on the spot.
	state := StateActive
	stateReason := ""
	willLaunch := s.InstanceLauncher != nil && len(eniIDs) > 0 && len(subnets) > 0
	if willLaunch {
		state = StateProvisioning
		stateReason = "awaiting first lb-agent heartbeat"
		// Internal LBs without a mgmt return route would hang in provisioning;
		// mark failed immediately so the broken path is visible.
		if scheme == SchemeInternal {
			if gw, tgt := s.resolveMgmtRoute(scheme); gw == "" || tgt == "" {
				slog.ErrorContext(ctx, "CreateLoadBalancer: internal LB has no mgmt return route; marking failed (lb-agent cannot heartbeat AWSGW)",
					"lbId", lbID,
					"mgmtBridgeIP", s.MgmtBridgeIP,
					"advertiseIP", s.AdvertiseIP)
				state = StateFailed
				stateReason = "internal LB has no mgmt return route (lb-agent cannot heartbeat AWSGW)"
			}
		}
	}

	// Attributes left nil — defaults derived from lb.Type on read.
	// InstanceID/VPCIP/HostPorts are filled by the async launch.
	record := &LoadBalancerRecord{
		LoadBalancerArn:  lbArn,
		LoadBalancerID:   lbID,
		DNSName:          dnsName,
		Name:             name,
		Scheme:           scheme,
		Type:             lbType,
		State:            state,
		StateReason:      stateReason,
		VpcId:            vpcID,
		SecurityGroups:   securityGroups,
		NLBManagedSGID:   nlbManagedSGID,
		Subnets:          subnets,
		AvailZones:       availZones,
		ENIs:             eniIDs,
		CrossAccountENIs: crossAccountENIs,
		IPAddressType:    IPAddressTypeIPv4,
		NodeID:           s.nodeID,
		Tags:             tags,
		AccountID:        accountID,
		CreatedAt:        time.Now().UTC(),
	}

	if err := s.store.PutLoadBalancer(ctx, record); err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to persist record", "lbId", lbID, "err", err)
		// Rollback so unowned ENIs/SG don't leak.
		s.rollbackLBInfra(ctx, eniIDs, nlbManagedSGID, name, accountID, lbID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	if willLaunch {
		// Snapshot the launch inputs; the async goroutine must not read the record
		// the caller is about to return.
		lc := lbLaunchCtx{lbID: lbID, lbArn: lbArn, scheme: scheme, eniIDs: eniIDs, subnets: subnets, accountID: accountID, crossAccountENIs: crossAccountENIs,
			trunk: gatewayTrunk(lbType, lbID)}
		if syncLaunch {
			// Drive the data-plane launch inline so the returned record carries the
			// allocated front-end IP. The caller is off the gateway responder, so
			// 267.4 does not apply.
			launched, err := s.provisionLBDataPlane(ctx, lc)
			if err != nil {
				slog.ErrorContext(ctx, "CreateLoadBalancerSync: data-plane launch failed", "lbArn", lbArn, "err", err)
				// Unwind completely rather than leaving the failed record behind.
				// A synchronous caller gets an error and no ARN, and this path's
				// LBs live in the system account (the EKS managed CP VPC), so the
				// record is unreachable to the cluster owner — it cannot be
				// diagnosed, only leaked. The managed SG is the costly part: it
				// pins its VPC against DeleteVpc with DependencyViolation, which
				// no retry can clear. The async path keeps its failed record on
				// purpose; the caller holds the ARN there and can reclaim it.
				s.rollbackLBInfra(ctx, eniIDs, nlbManagedSGID, name, accountID, lbID)
				if delErr := s.store.DeleteLoadBalancer(ctx, lbID); delErr != nil {
					slog.ErrorContext(ctx, "CreateLoadBalancerSync: rollback failed to delete record", "lbId", lbID, "err", delErr)
				}
				return nil, lbLaunchError(err)
			}
			// Return the record the launch wrote: a re-read can be answered by a
			// replica that has not applied that write yet, losing the front-end IP.
			record = launched
		} else {
			s.launchWG.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						slog.ErrorContext(ctx, "CreateLoadBalancer: async launch panic", "lbId", lc.lbID, "panic", r)
						s.markLBFailed(ctx, lc.lbArn, fmt.Sprintf("LB VM launch panicked: %v", r))
					}
				}()
				s.launchLBVMAsync(ctx, lc)
			})
		}
	}

	// Agent heartbeat will transition provisioning → active on first contact.

	slog.InfoContext(ctx, "CreateLoadBalancer accepted", "name", name, "lbArn", lbArn, "enis", len(eniIDs), "state", record.State, "accountID", accountID, "sync", syncLaunch)

	return &elbv2.CreateLoadBalancerOutput{
		LoadBalancers: []*elbv2.LoadBalancer{s.lbRecordToSDK(ctx, record)},
	}, nil
}

// repeatCreateLoadBalancer resolves a create for a name the account already holds:
// the stored load balancer when its settings and tags equal want's, otherwise
// DuplicateLoadBalancerName. Both results are nil when no record holds the name.
func (s *ELBv2ServiceImpl) repeatCreateLoadBalancer(ctx context.Context, want *LoadBalancerRecord, name, accountID string) (*elbv2.CreateLoadBalancerOutput, error) {
	existing, err := s.store.GetLoadBalancerByName(ctx, name, accountID)
	if err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to check duplicate name", "name", name, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if existing == nil {
		return nil, nil
	}
	if existing.Type == want.Type && existing.Scheme == want.Scheme &&
		sameStringSet(existing.Subnets, want.Subnets) && sameStringSet(existing.SecurityGroups, want.SecurityGroups) &&
		maps.Equal(existing.Tags, want.Tags) && maps.Equal(existing.RequestedAddresses, want.RequestedAddresses) &&
		maps.Equal(allocationIDs(existing.PublicAddresses), allocationIDs(want.PublicAddresses)) {
		return &elbv2.CreateLoadBalancerOutput{
			LoadBalancers: []*elbv2.LoadBalancer{s.lbRecordToSDK(ctx, existing)},
		}, nil
	}
	return nil, errDuplicateLoadBalancerName(name)
}

// errDuplicateLoadBalancerName is AWS's refusal of a name the account already holds.
func errDuplicateLoadBalancerName(name string) error {
	return awserrors.Errorf(awserrors.ErrorELBv2DuplicateLoadBalancer,
		"A load balancer with the same name '%s' exists, but with different settings", name)
}

// sameStringSet reports whether a and b hold the same distinct values in any order.
func sameStringSet(a, b []string) bool {
	as, bs := make(map[string]bool, len(a)), make(map[string]bool, len(b))
	for _, v := range a {
		as[v] = true
	}
	for _, v := range b {
		bs[v] = true
	}
	return maps.Equal(as, bs)
}

// lbLaunchCtx carries the immutable inputs for an asynchronous LB-VM launch.
type lbLaunchCtx struct {
	lbID      string
	lbArn     string
	scheme    string
	eniIDs    []string
	subnets   []string
	accountID string
	// crossAccountENIs are extra ENIs owned by a different account than eniIDs
	// (each carries its own AccountID), threaded onto the LB VM at launch.
	crossAccountENIs []ExtraENIInput
	// trunk is a gateway node's endpoint trunk; nil for other types.
	trunk *TrunkInput
}

// provisionLBDataPlane boots the LB-VM and folds the result into the persisted
// record: on success the instance/VPC-IP/host-ports and the per-AZ front-end IP
// are recorded and the LB stays provisioning until the lb-agent heartbeats; on
// failure the record is marked failed so the API reflects the broken data plane.
// On success it returns the record it persisted.
// Synchronous — launchLBVM (a bounded LaunchSystemInstance request/reply) returns
// the allocated front-end IP before the guest boot completes. Callers choose
// whether to run it inline (CreateLoadBalancerSync) or on a background goroutine
// (launchLBVMAsync).
func (s *ELBv2ServiceImpl) provisionLBDataPlane(ctx context.Context, lc lbLaunchCtx) (*LoadBalancerRecord, error) {
	launch := s.launchLBVM(ctx, lc.lbID, lc.scheme, lc.eniIDs, lc.subnets, lc.accountID, lc.crossAccountENIs, lc.trunk)

	record, err := s.store.GetLoadBalancerByArn(ctx, lc.lbArn)
	if err != nil || record == nil {
		return nil, fmt.Errorf("reload record for %s: %w", lc.lbArn, err)
	}

	if launch.failed {
		record.State = StateFailed
		record.StateReason = launch.failReason
		if putErr := s.store.PutLoadBalancer(ctx, record); putErr != nil {
			return nil, fmt.Errorf("persist failed state for %s: %w", lc.lbArn, putErr)
		}
		return nil, fmt.Errorf("lb-vm launch failed for %s: %s", lc.lbArn, launch.failReason)
	}

	record.InstanceID = launch.instanceID
	record.VPCIP = launch.vpcIP
	record.HostPorts = launch.hostPorts
	if launch.publicIP != "" && len(record.AvailZones) > 0 {
		record.AvailZones[0].PublicIP = launch.publicIP
	}
	if putErr := s.store.PutLoadBalancer(ctx, record); putErr != nil {
		return nil, fmt.Errorf("persist launch result for %s: %w", lc.lbArn, putErr)
	}
	return record, nil
}

// lbFrontendIP is the address the load balancer's DNS name should resolve to:
// the public IP for an internet-facing LB, the VPC IP for an internal one.
func lbFrontendIP(r *LoadBalancerRecord) string {
	if r.Scheme != SchemeInternal && len(r.AvailZones) > 0 && r.AvailZones[0].PublicIP != "" {
		return r.AvailZones[0].PublicIP
	}
	return r.VPCIP
}

// DNSWatchBucket is the bucket behind DesiredDNSChanges, so the DNS reconcile
// can be woken by a load-balancer change rather than poll for one. Nil when
// there is no store to watch.
func (s *ELBv2ServiceImpl) DNSWatchBucket() *kvstore.Bucket {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.WatchBucket()
}

// DesiredDNSChanges returns the UPSERT records for every endpoint-ready load
// balancer across all accounts, plus whether the enumeration was authoritative. The KV
// store spans every tenant, so a successful list is a complete cross-account
// view; a store error yields ok=false so the reconcile suppresses ELB pruning
// rather than delete another tenant's live record on a partial view.
//
// The daemon's reconcile loop calls this without a context, so the read runs on
// the service lifetime context: the sweep should stop once the service closes.
func (s *ELBv2ServiceImpl) DesiredDNSChanges() (changes []dns.Change, ok bool) {
	if s == nil || s.store == nil || s.dnsBaseDomain == "" {
		return nil, false
	}
	lbs, err := s.store.ListLoadBalancersStrict(s.ctx)
	if err != nil {
		return nil, false
	}
	for _, lb := range lbs {
		if lb.Realization == RealizationOVN {
			ch, ok := s.ovnDNSChanges(lb)
			if !ok {
				return nil, false
			}
			changes = append(changes, ch...)
			continue
		}
		if (lb.State != StateProvisioning && lb.State != StateActive) ||
			lb.DNSName == "" || lbFrontendIP(lb) == "" {
			continue
		}
		changes = append(changes, dns.ELBChanges(
			dns.ActionUpsert, lb.DNSName, s.dnsBaseDomain, lbFrontendIP(lb),
		)...)
	}
	return changes, true
}

// ovnDNSChanges returns the record of an OVN-realized load balancer. The name
// resolves only while the load balancer is active, to the public VIP of each
// mapping when internet-facing and to the private VIP when internal. ok is
// false when the stored intent cannot be read, so the caller does not prune on
// a partial view.
func (s *ELBv2ServiceImpl) ovnDNSChanges(lb *LoadBalancerRecord) (changes []dns.Change, ok bool) {
	if lb.State != StateActive || lb.DNSName == "" {
		return nil, true
	}
	entry, err := s.store.intentGet(s.ctx, lb.LoadBalancerID)
	if err != nil {
		return nil, errors.Is(err, jetstream.ErrKeyNotFound)
	}
	intent, err := networkv1.DecodeNLBIntent(entry.Value())
	if err != nil {
		return nil, false
	}
	public := lb.Scheme == SchemeInternetFacing
	var vips []string
	for _, m := range intent.Mappings {
		vip := m.PrivateVIP
		if public {
			vip = m.PublicVIP
		}
		if vip != "" {
			vips = append(vips, vip)
		}
	}
	if len(vips) == 0 || s.dnsBaseDomain == "" {
		return nil, true
	}
	slices.Sort(vips)
	return []dns.Change{{
		Action: dns.ActionUpsertSet, Zone: s.dnsBaseDomain, Name: lb.DNSName, Type: "A", Values: slices.Compact(vips),
	}}, true
}

// launchLBVMAsync runs provisionLBDataPlane on the background goroutine spawned
// by CreateLoadBalancer; failures are logged (the record is already marked
// failed inside provisionLBDataPlane). Runs after CreateLoadBalancer has returned.
func (s *ELBv2ServiceImpl) launchLBVMAsync(ctx context.Context, lc lbLaunchCtx) {
	if _, err := s.provisionLBDataPlane(ctx, lc); err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: async launch failed", "lbArn", lc.lbArn, "err", err)
	}
}

// lbLaunchPassthroughCodes are the AWS error codes a data-plane launch failure may
// carry that name a real, actionable cause. Capacity shortfalls are the ones a caller
// can do something about (retry, free an address, pick another type); anything else is
// a defect on our side and stays ServerInternal rather than inventing a client error.
var lbLaunchPassthroughCodes = []string{
	awserrors.ErrorInsufficientAddressCapacity,
	awserrors.ErrorInsufficientInstanceCapacity,
	awserrors.ErrorInsufficientCapacity,
	awserrors.ErrorInsufficientCapacityOnHost,
}

// lbLaunchError maps a data-plane launch failure onto the error code that caused it,
// so the caller sees why the create failed. Flattening every launch failure to
// ServerInternal discards the one fact that makes the failure diagnosable: an address
// exhaustion reported as an internal error looks like a bug in the gateway rather than
// a capacity problem in the VPC.
func lbLaunchError(err error) error {
	for _, code := range lbLaunchPassthroughCodes {
		if awserrors.IsErrorCode(err, code) {
			return errors.New(code)
		}
	}
	return errors.New(awserrors.ErrorServerInternal)
}

// rollbackLBInfra tears down ENIs, the NLB managed SG, and the name claim created
// by a partial CreateLoadBalancer. Each step is best-effort and idempotent.
func (s *ELBv2ServiceImpl) rollbackLBInfra(ctx context.Context, eniIDs []string, nlbManagedSGID, name, accountID, lbID string) {
	if s.VPCService != nil {
		for _, eniID := range eniIDs {
			if _, delErr := s.VPCService.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
				NetworkInterfaceId: aws.String(eniID),
			}, accountID); delErr != nil {
				slog.ErrorContext(ctx, "CreateLoadBalancer: rollback failed to delete ENI", "eni", eniID, "err", delErr)
			}
		}
	}
	s.deleteNLBManagedSG(ctx, nlbManagedSGID, accountID)
	s.releaseLBNameClaim(ctx, name, accountID, lbID)
}

// markLBFailed reloads the LB record and flips it to the failed state,
// recording reason for State.Reason.
func (s *ELBv2ServiceImpl) markLBFailed(ctx context.Context, lbArn, reason string) {
	record, err := s.store.GetLoadBalancerByArn(ctx, lbArn)
	if err != nil || record == nil {
		return
	}
	record.State = StateFailed
	record.StateReason = reason
	if putErr := s.store.PutLoadBalancer(ctx, record); putErr != nil {
		slog.Error("CreateLoadBalancer: failed to persist failed state", "lbArn", lbArn, "err", putErr)
	}
}

// reapStuckProvisioningLBs marks failed each appliance LB that has sat in
// provisioning past lbProvisioningTimeout without an lb-agent heartbeat. It
// keeps the VM and ENIs for an explicit delete. Caller supplies now for tests.
func (s *ELBv2ServiceImpl) reapStuckProvisioningLBs(ctx context.Context, now time.Time) {
	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		slog.Error("ELBv2 lifecycle reaper: failed to list load balancers", "err", err)
		return
	}
	reason := fmt.Sprintf("lb-agent did not heartbeat within %s of provisioning", lbProvisioningTimeout)
	for _, lb := range lbs {
		if lb == nil || !provisioningTimedOut(lb, now) {
			continue
		}
		failed := false
		_, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
			failed = provisioningTimedOut(rec, now)
			if failed {
				rec.State = StateFailed
				rec.StateReason = reason
			}
			return failed, nil
		})
		switch {
		case errors.Is(err, ErrLoadBalancerNotFound):
			continue
		case err != nil:
			slog.Error("ELBv2 lifecycle reaper: failed to mark LB failed", "lbId", lb.LoadBalancerID, "err", err)
			continue
		case failed:
			slog.Warn("ELBv2 lifecycle reaper: LB stuck in provisioning, marked failed",
				"lbArn", lb.LoadBalancerArn, "lbId", lb.LoadBalancerID,
				"instanceId", lb.InstanceID, "createdAt", lb.CreatedAt)
		}
	}
}

// provisioningTimedOut reports whether an appliance LB has gone past
// lbProvisioningTimeout in provisioning with no heartbeat.
func provisioningTimedOut(lb *LoadBalancerRecord, now time.Time) bool {
	return lb.Realization == "" && lb.State == StateProvisioning && lb.LastHeartbeat.IsZero() &&
		!lb.CreatedAt.IsZero() && now.Sub(lb.CreatedAt) >= lbProvisioningTimeout
}

// StartLifecycleReaper runs reapStuckProvisioningLBs on a ticker until the
// service context is cancelled (via Close). Call once at daemon startup.
func (s *ELBv2ServiceImpl) StartLifecycleReaper(ctx context.Context) {
	interval := s.reaperInterval
	if interval <= 0 {
		interval = lbReaperInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reapStuckProvisioningLBs(ctx, time.Now().UTC())
				s.expireDrainedTargets(ctx, s.clockNow().UTC())
			}
		}
	}()
}

func (s *ELBv2ServiceImpl) DeleteLoadBalancer(ctx context.Context, input *elbv2.DeleteLoadBalancerInput, accountID string) (*elbv2.DeleteLoadBalancerOutput, error) {
	if input.LoadBalancerArn == nil || *input.LoadBalancerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, *input.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to get LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.AccountID != accountID {
		// Idempotent: return success for absent/unowned LBs.
		return &elbv2.DeleteLoadBalancerOutput{}, nil
	}
	if isOVNNetworkLB(lb) && lb.State == StateDeleting {
		// A repeat delete: the first one already marked it.
		return &elbv2.DeleteLoadBalancerOutput{}, nil
	}
	// Refuse before any cascade so a protected balancer loses nothing.
	if deletionProtected(lb) {
		return nil, awserrors.Errorf(awserrors.ErrorOperationNotPermitted,
			"Load balancer '%s' cannot be deleted because deletion protection is enabled", lb.LoadBalancerArn)
	}
	held, err := s.claimHeld(ctx, lb)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to read the claiming service", "lbId", lb.LoadBalancerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if held {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2ResourceInUse,
			"Load balancer '%s' cannot be deleted because it is currently associated with another service", lb.LoadBalancerArn)
	}

	if isOVNNetworkLB(lb) {
		return s.deleteOVNLoadBalancer(ctx, lb)
	}

	// Exclude data-path repair before anything touches the VM or its ENIs.
	if err := s.store.SuspendLBHealth(ctx, lb.LoadBalancerID); err != nil {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to suspend data-path repair", "lbId", lb.LoadBalancerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Cascade-delete all listeners and their rules so no orphan pins a TG as ResourceInUse.
	listeners, err := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to list listeners for cascade", "lbArn", lb.LoadBalancerArn, "err", err)
		s.resumeLBHealth(ctx, lb.LoadBalancerID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	for _, l := range listeners {
		if err := s.deleteListenerCascade(ctx, l); err != nil {
			slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to cascade listener delete", "listenerID", l.ListenerID, "err", err)
			s.resumeLBHealth(ctx, lb.LoadBalancerID)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	// Reap floating-IP NAT now; conditional VM/ENI teardown paths can miss it.
	s.reapFloatingIPNAT(lb)

	// Terminate ALB VM in background; shutdown can take seconds (QMP powerdown).
	if lb.InstanceID != "" && s.InstanceLauncher != nil {
		instanceID := lb.InstanceID
		go func() {
			if err := s.InstanceLauncher.TerminateSystemInstance(instanceID); err != nil {
				slog.WarnContext(ctx, "Failed to terminate ALB VM during LB deletion", "lbId", lb.LoadBalancerID, "instanceId", instanceID, "err", err)
			}
		}()
	}

	// Delete system-managed ENIs under one detach+delete flow — the LB is the
	// ENI's owner tearing it down, so force=true is correct (same reason it's
	// correct for instance terminate).
	if s.VPCService != nil {
		var survivingENIs []string
		for _, eniID := range lb.ENIs {
			if _, eniErr := s.VPCService.DetachAndDeleteENI(ctx, accountID, eniID, true); eniErr != nil {
				slog.ErrorContext(ctx, "Failed to detach+delete ALB ENI during cleanup", "eniId", eniID, "err", eniErr)
				survivingENIs = append(survivingENIs, eniID)
			}
		}
		if len(survivingENIs) > 0 {
			// Do not drop the LB record while its ENIs survive: it is the only
			// thing that still names them, and losing it makes the leak
			// unrecoverable. Keep it with the surviving set so a retried
			// delete (or the orphan reaper) can still find and finish them.
			lb.ENIs = survivingENIs
			if putErr := s.store.PutLoadBalancer(ctx, lb); putErr != nil {
				slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to persist surviving ENIs", "lbId", lb.LoadBalancerID, "err", putErr)
			}
			return nil, awserrors.Errorf(awserrors.ErrorDependencyViolation,
				"load balancer ENIs could not be deleted: %v", survivingENIs)
		}
		// The managed NLB SG can only be removed once its ENIs are gone.
		s.deleteNLBManagedSG(ctx, lb.NLBManagedSGID, accountID)
	}

	if err := s.store.DeleteLoadBalancer(ctx, lb.LoadBalancerID); err != nil {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to delete record", "lbId", lb.LoadBalancerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.store.DeleteLBHealth(ctx, lb.LoadBalancerID); err != nil {
		slog.WarnContext(ctx, "DeleteLoadBalancer: failed to delete data-path evidence", "lbId", lb.LoadBalancerID, "err", err)
	}

	// Release the name claim so the name is reusable. Idempotent on a missing
	// key, so a delete that races the record removal still converges.
	s.releaseLBNameClaim(ctx, lb.Name, accountID, lb.LoadBalancerID)

	slog.InfoContext(ctx, "DeleteLoadBalancer completed", "lbArn", *input.LoadBalancerArn, "enis", len(lb.ENIs), "accountID", accountID)

	return &elbv2.DeleteLoadBalancerOutput{}, nil
}

// deletionProtected reads deletion_protection.enabled from the stored
// attributes, falling back to the type's default.
func deletionProtected(lb *LoadBalancerRecord) bool {
	v, ok := lb.Attributes[AttrDeletionProtection]
	if !ok {
		v = DefaultLoadBalancerAttributes(lb.Type)[AttrDeletionProtection]
	}
	return v == "true"
}

// releaseLBNameClaim drops the per-account LB name claim. Failures are logged but
// not fatal; leaked claims are reclaimed by the crash-orphan path on next create.
func (s *ELBv2ServiceImpl) releaseLBNameClaim(ctx context.Context, name, accountID, lbID string) {
	if err := s.store.ReleaseLBName(ctx, name, accountID, lbID); err != nil {
		slog.Warn("failed to release LB name claim", "name", name, "accountID", accountID, "err", err)
	}
}

// reapFloatingIPNAT removes the OVN dnat_and_snat rule for an internet-facing
// LB's floating IP. Idempotent; internal LBs are a no-op.
func (s *ELBv2ServiceImpl) reapFloatingIPNAT(lb *LoadBalancerRecord) {
	publicIP := ""
	for _, az := range lb.AvailZones {
		if az.PublicIP != "" {
			publicIP = az.PublicIP
			break
		}
	}
	if publicIP == "" || lb.VPCIP == "" || lb.VpcId == "" {
		return
	}
	portName := ""
	if len(lb.ENIs) > 0 {
		portName = topology.Port(lb.ENIs[0])
	}
	projection.New(s.nc).RemoveNAT(lb.VpcId, publicIP, lb.VPCIP, portName, "")
	slog.Info("DeleteLoadBalancer: reaped floating-IP NAT",
		"lbId", lb.LoadBalancerID, "externalIp", publicIP, "logicalIp", lb.VPCIP)
}

func (s *ELBv2ServiceImpl) DescribeLoadBalancers(ctx context.Context, input *elbv2.DescribeLoadBalancersInput, accountID string) (*elbv2.DescribeLoadBalancersOutput, error) {
	if (input.PageSize != nil || aws.StringValue(input.Marker) != "") && (len(input.Names) > 0 || len(input.LoadBalancerArns) > 0) {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "Pagination is not supported when specifying load balancers")
	}

	allLBs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeLoadBalancers: failed to list LBs", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Build filter sets
	arnFilter := make(map[string]bool)
	for _, arn := range input.LoadBalancerArns {
		if arn != nil {
			arnFilter[*arn] = true
		}
	}
	nameFilter := make(map[string]bool)
	for _, name := range input.Names {
		if name != nil {
			nameFilter[*name] = true
		}
	}

	result := make([]*elbv2.LoadBalancer, 0)
	for _, lb := range allLBs {
		if lb.AccountID != accountID || lb.State == StateDeleting {
			continue
		}
		if len(arnFilter) > 0 && !arnFilter[lb.LoadBalancerArn] {
			continue
		}
		if len(nameFilter) > 0 && !nameFilter[lb.Name] {
			continue
		}
		result = append(result, s.lbRecordToSDK(ctx, lb))
	}

	// AWS fails the whole call when any requested ARN or name is unknown.
	if len(arnFilter) > 0 {
		for _, lb := range result {
			delete(arnFilter, aws.StringValue(lb.LoadBalancerArn))
		}
		if len(arnFilter) > 0 {
			return nil, awserrors.Errorf(awserrors.ErrorELBv2LoadBalancerNotFound,
				"One or more load balancers not found")
		}
	}
	if len(nameFilter) > 0 {
		for _, lb := range result {
			delete(nameFilter, aws.StringValue(lb.LoadBalancerName))
		}
		var missing []string
		for _, name := range aws.StringValueSlice(input.Names) {
			if nameFilter[name] {
				missing = append(missing, name)
				delete(nameFilter, name)
			}
		}
		if len(missing) > 0 {
			return nil, awserrors.Errorf(awserrors.ErrorELBv2LoadBalancerNotFound,
				"Load balancers '[%s]' not found", strings.Join(missing, ", "))
		}
	}

	page, nextMarker, err := PageResults("DescribeLoadBalancers", result, func(lb *elbv2.LoadBalancer) string {
		return aws.StringValue(lb.LoadBalancerName)
	}, input.Marker, input.PageSize)
	if err != nil {
		return nil, err
	}

	return &elbv2.DescribeLoadBalancersOutput{
		LoadBalancers: page,
		NextMarker:    nextMarker,
	}, nil
}

// --- Target Group operations ---

func (s *ELBv2ServiceImpl) CreateTargetGroup(ctx context.Context, input *elbv2.CreateTargetGroupInput, accountID string) (*elbv2.CreateTargetGroupOutput, error) {
	if input.Name == nil || *input.Name == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	name := *input.Name

	protocol := ProtocolHTTP
	if input.Protocol != nil && *input.Protocol != "" {
		protocol = *input.Protocol
	}

	// Validate protocol.
	geneve := protocol == ProtocolGENEVE
	switch protocol {
	case ProtocolHTTP, ProtocolHTTPS, ProtocolTCP, ProtocolUDP, ProtocolTLS, ProtocolTCPUDP, ProtocolGENEVE:
		// valid
	default:
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// ProtocolVersion applies only to HTTP/HTTPS target groups (AWS defaults to
	// HTTP1). It must round-trip: the load balancer controller always sends it and
	// recreates the TG if Describe reads it back empty.
	protocolVersion := ""
	if protocol == ProtocolHTTP || protocol == ProtocolHTTPS {
		protocolVersion = ProtocolVersionHTTP1
		if input.ProtocolVersion != nil && *input.ProtocolVersion != "" {
			protocolVersion = *input.ProtocolVersion
		}
		switch protocolVersion {
		case ProtocolVersionHTTP1, ProtocolVersionHTTP2, ProtocolVersionGRPC:
			// valid
		default:
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}

	port := int64(80)
	if input.Port != nil {
		port = *input.Port
	}
	if geneve {
		if err := checkGENEVEPort(input.Port, "Port must be 6081 for GENEVE target groups."); err != nil {
			return nil, err
		}
	}

	vpcID := ""
	if input.VpcId != nil {
		vpcID = *input.VpcId
	}

	// AWS rejects a VPC the caller does not own with ValidationError.
	if vpcID != "" && s.VPCService != nil {
		if _, err := s.VPCService.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []*string{aws.String(vpcID)}}, accountID); err != nil {
			if awserrors.IsNotFound(err) {
				return nil, errors.New(awserrors.ErrorValidationError)
			}
			slog.ErrorContext(ctx, "CreateTargetGroup: failed to look up VPC", "vpcId", vpcID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	targetType := TargetTypeInstance
	if input.TargetType != nil && *input.TargetType != "" {
		targetType = *input.TargetType
	}
	if geneve && targetType != TargetTypeInstance && targetType != TargetTypeIP {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "Target type '%s' is not valid", targetType)
	}
	if targetType != TargetTypeInstance && targetType != TargetTypeIP {
		slog.WarnContext(ctx, "CreateTargetGroup: unsupported target type", "targetType", targetType)
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// Only IPv4 targets are supported; ipv6 is a valid AWS value we cannot serve.
	switch aws.StringValue(input.IpAddressType) {
	case "", IPAddressTypeIPv4:
	case "ipv6":
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	default:
		return nil, errors.New(awserrors.ErrorValidationError)
	}

	// Use NLB health check defaults for NLB protocols.
	var hc HealthCheckConfig
	switch protocol {
	case ProtocolTCP, ProtocolUDP, ProtocolTLS, ProtocolTCPUDP:
		hc = DefaultNLBHealthCheck()
	case ProtocolGENEVE:
		hc = DefaultGENEVEHealthCheck()
	default:
		hc = DefaultHealthCheck()
	}
	if input.HealthCheckEnabled != nil {
		hc.Enabled = *input.HealthCheckEnabled
	}
	if input.HealthCheckProtocol != nil {
		hc.Protocol = *input.HealthCheckProtocol
	}
	if input.HealthCheckPort != nil {
		hc.Port = *input.HealthCheckPort
	}
	if input.HealthCheckPath != nil {
		if err := validateHealthCheckPath(*input.HealthCheckPath); err != nil {
			return nil, err
		}
		hc.Path = *input.HealthCheckPath
	}
	if input.HealthCheckIntervalSeconds != nil {
		hc.IntervalSeconds = *input.HealthCheckIntervalSeconds
	}
	if input.HealthCheckTimeoutSeconds != nil {
		hc.TimeoutSeconds = *input.HealthCheckTimeoutSeconds
	}
	if input.HealthyThresholdCount != nil {
		hc.HealthyThreshold = *input.HealthyThresholdCount
	}
	if input.UnhealthyThresholdCount != nil {
		hc.UnhealthyThreshold = *input.UnhealthyThresholdCount
	}
	if input.Matcher != nil && input.Matcher.HttpCode != nil {
		if err := validateHealthCheckMatcher(*input.Matcher.HttpCode); err != nil {
			return nil, err
		}
		hc.Matcher = *input.Matcher.HttpCode
	}
	if geneve {
		if err := checkGENEVEHealthCheckProtocol(hc.Protocol); err != nil {
			return nil, err
		}
	}

	// A repeated create with the same settings, after defaults, returns the existing group.
	existing, err := s.store.GetTargetGroupByName(ctx, accountID, name, vpcID)
	if err != nil {
		slog.ErrorContext(ctx, "CreateTargetGroup: failed to check duplicate name", "name", name, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if existing != nil {
		if existing.Protocol == protocol && existing.ProtocolVersion == protocolVersion && existing.Port == port &&
			existing.TargetType == targetType && existing.HealthCheck == hc {
			return &elbv2.CreateTargetGroupOutput{
				TargetGroups: []*elbv2.TargetGroup{s.createdTGToSDK(existing)},
			}, nil
		}
		return nil, awserrors.Errorf(awserrors.ErrorELBv2DuplicateTargetGroup,
			"A target group with the same name '%s' exists, but with different settings", name)
	}

	tgID := awsidentifiers.GenerateResourceID("tg")
	tgArn := resourcearn.FormatELBv2TargetGroup(s.region, accountID, name, tgID)

	tags, err := tagsFromSDK(input.Tags)
	if err != nil {
		return nil, err
	}

	record := &TargetGroupRecord{
		TargetGroupArn:  tgArn,
		TargetGroupID:   tgID,
		Name:            name,
		Protocol:        protocol,
		ProtocolVersion: protocolVersion,
		Port:            port,
		VpcId:           vpcID,
		TargetType:      targetType,
		HealthCheck:     hc,
		Tags:            tags,
		AccountID:       accountID,
		CreatedAt:       time.Now().UTC(),
	}

	if err := s.store.PutTargetGroup(ctx, record); err != nil {
		slog.ErrorContext(ctx, "CreateTargetGroup: failed to persist record", "tgId", tgID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateTargetGroup completed", "name", name, "tgArn", tgArn, "accountID", accountID)

	return &elbv2.CreateTargetGroupOutput{
		TargetGroups: []*elbv2.TargetGroup{s.createdTGToSDK(record)},
	}, nil
}

// AWS omits LoadBalancerArns from a CreateTargetGroup result, while
// DescribeTargetGroups and ModifyTargetGroup return it as an empty list.
func (s *ELBv2ServiceImpl) createdTGToSDK(r *TargetGroupRecord) *elbv2.TargetGroup {
	tg := s.tgRecordToSDK(r, nil)
	tg.LoadBalancerArns = nil
	return tg
}

func (s *ELBv2ServiceImpl) ModifyTargetGroup(ctx context.Context, input *elbv2.ModifyTargetGroupInput, accountID string) (*elbv2.ModifyTargetGroupOutput, error) {
	if input.TargetGroupArn == nil || *input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	// Resolved before the write, so a lookup failure cannot report a saved change as failed.
	tgLBs, err := s.targetGroupLoadBalancers(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyTargetGroup: failed to resolve load balancers", "arn", *input.TargetGroupArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Under CAS, so a health-check change and a concurrent target registration
	// on the same group cannot discard each other.
	tg, err := s.updateTargetGroupCAS(ctx, *input.TargetGroupArn, accountID, "ModifyTargetGroup", func(rec *TargetGroupRecord) (bool, error) {
		hc := rec.HealthCheck
		if input.HealthCheckEnabled != nil {
			hc.Enabled = *input.HealthCheckEnabled
		}
		if input.HealthCheckProtocol != nil {
			hc.Protocol = *input.HealthCheckProtocol
		}
		if input.HealthCheckPort != nil {
			hc.Port = *input.HealthCheckPort
		}
		if input.HealthCheckPath != nil {
			if err := validateHealthCheckPath(*input.HealthCheckPath); err != nil {
				return false, err
			}
			hc.Path = *input.HealthCheckPath
		}
		if input.HealthCheckIntervalSeconds != nil {
			hc.IntervalSeconds = *input.HealthCheckIntervalSeconds
		}
		if input.HealthCheckTimeoutSeconds != nil {
			hc.TimeoutSeconds = *input.HealthCheckTimeoutSeconds
		}
		if input.HealthyThresholdCount != nil {
			hc.HealthyThreshold = *input.HealthyThresholdCount
		}
		if input.UnhealthyThresholdCount != nil {
			hc.UnhealthyThreshold = *input.UnhealthyThresholdCount
		}
		if input.Matcher != nil && input.Matcher.HttpCode != nil {
			if err := validateHealthCheckMatcher(*input.Matcher.HttpCode); err != nil {
				return false, err
			}
			hc.Matcher = *input.Matcher.HttpCode
		}
		if rec.Protocol == ProtocolGENEVE {
			if err := checkGENEVEHealthCheckProtocol(hc.Protocol); err != nil {
				return false, err
			}
		}
		if hc == rec.HealthCheck {
			return false, nil
		}
		rec.HealthCheck = hc
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	s.reRenderForTargetGroups(ctx, []string{tg.TargetGroupID})

	slog.InfoContext(ctx, "ModifyTargetGroup completed", "arn", tg.TargetGroupArn, "accountID", accountID)

	return &elbv2.ModifyTargetGroupOutput{
		TargetGroups: []*elbv2.TargetGroup{s.tgRecordToSDK(tg, tgLBs[tg.TargetGroupArn])},
	}, nil
}

func (s *ELBv2ServiceImpl) DeleteTargetGroup(ctx context.Context, input *elbv2.DeleteTargetGroupInput, accountID string) (*elbv2.DeleteTargetGroupOutput, error) {
	if input.TargetGroupArn == nil || *input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	tg, err := s.store.GetTargetGroupByArn(ctx, *input.TargetGroupArn)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteTargetGroup: failed to get TG", "arn", *input.TargetGroupArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if tg == nil || tg.AccountID != accountID {
		// Idempotent: return success for absent/unowned TGs.
		return &elbv2.DeleteTargetGroupOutput{}, nil
	}

	// Only live listeners/rules (whose LB still exists) pin the TG as ResourceInUse.
	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteTargetGroup: failed to list load balancers for in-use check", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	liveLB := make(map[string]bool, len(lbs))
	for _, lb := range lbs {
		liveLB[lb.LoadBalancerArn] = true
	}

	// Check if any live listener references this target group.
	listeners, err := s.store.ListListeners(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteTargetGroup: failed to list listeners for in-use check", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	liveListener := make(map[string]bool, len(listeners))
	for _, l := range listeners {
		if !liveLB[l.LoadBalancerArn] {
			continue
		}
		liveListener[l.ListenerArn] = true
		for _, action := range l.DefaultActions {
			if action.TargetGroupArn == tg.TargetGroupArn {
				return nil, awserrors.Errorf(awserrors.ErrorELBv2TargetGroupInUse,
					"Target group '%s' is currently in use by a listener or a rule", tg.TargetGroupArn)
			}
		}
	}

	// Block deletion when a live rule still forwards to the target group.
	allRules, err := s.store.ListRules(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteTargetGroup: failed to list rules for in-use check", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	for _, r := range allRules {
		if !liveListener[r.ListenerArn] {
			continue
		}
		for _, action := range r.Actions {
			if action.TargetGroupArn == tg.TargetGroupArn {
				return nil, awserrors.Errorf(awserrors.ErrorELBv2TargetGroupInUse,
					"Target group '%s' is currently in use by a listener or a rule", tg.TargetGroupArn)
			}
		}
	}

	if err := s.store.DeleteTargetGroup(ctx, tg.TargetGroupID); err != nil {
		slog.ErrorContext(ctx, "DeleteTargetGroup: failed to delete record", "tgId", tg.TargetGroupID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "DeleteTargetGroup completed", "tgArn", *input.TargetGroupArn, "accountID", accountID)

	return &elbv2.DeleteTargetGroupOutput{}, nil
}

func (s *ELBv2ServiceImpl) DescribeTargetGroups(ctx context.Context, input *elbv2.DescribeTargetGroupsInput, accountID string) (*elbv2.DescribeTargetGroupsOutput, error) {
	for _, arn := range aws.StringValueSlice(input.TargetGroupArns) {
		if parsed, ok := resourcearn.ParseELBv2(arn); !ok || parsed.Kind != resourcearn.ELBv2TargetGroup {
			return nil, awserrors.Errorf(awserrors.ErrorValidationError, "'%s' is not a valid target group ARN", arn)
		}
	}

	if lbArn := aws.StringValue(input.LoadBalancerArn); lbArn != "" {
		if err := s.requireLoadBalancer(ctx, lbArn, accountID); err != nil {
			return nil, err
		}
	}

	allTGs, err := s.store.ListTargetGroups(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTargetGroups: failed to list TGs", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	tgLBs, err := s.targetGroupLoadBalancers(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTargetGroups: failed to resolve load balancers", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	arnFilter := make(map[string]bool)
	for _, arn := range input.TargetGroupArns {
		if arn != nil {
			arnFilter[*arn] = true
		}
	}
	nameFilter := make(map[string]bool)
	for _, name := range input.Names {
		if name != nil {
			nameFilter[*name] = true
		}
	}

	result := make([]*elbv2.TargetGroup, 0)
	for _, tg := range allTGs {
		if tg.AccountID != accountID {
			continue
		}
		if len(arnFilter) > 0 && !arnFilter[tg.TargetGroupArn] {
			continue
		}
		if len(nameFilter) > 0 && !nameFilter[tg.Name] {
			continue
		}
		if lbArn := aws.StringValue(input.LoadBalancerArn); lbArn != "" && !slices.Contains(tgLBs[tg.TargetGroupArn], lbArn) {
			continue
		}
		result = append(result, s.tgRecordToSDK(tg, tgLBs[tg.TargetGroupArn]))
	}

	// AWS fails the whole call when any requested ARN or name is unknown.
	if len(arnFilter) > 0 || len(nameFilter) > 0 {
		for _, tg := range result {
			delete(arnFilter, aws.StringValue(tg.TargetGroupArn))
			delete(nameFilter, aws.StringValue(tg.TargetGroupName))
		}
		if len(arnFilter) > 0 || len(nameFilter) > 0 {
			return nil, awserrors.Errorf(awserrors.ErrorELBv2TargetGroupNotFound, "One or more target groups not found")
		}
	}

	page, nextMarker, err := PageResults("DescribeTargetGroups", result, func(tg *elbv2.TargetGroup) string {
		return aws.StringValue(tg.TargetGroupName) + " " + aws.StringValue(tg.TargetGroupArn)
	}, input.Marker, input.PageSize)
	if err != nil {
		return nil, err
	}

	return &elbv2.DescribeTargetGroupsOutput{
		TargetGroups: page,
		NextMarker:   nextMarker,
	}, nil
}

// PageResults returns the page of the items operation scope lists that marker and
// pageSize select, in key order. AWS allows a PageSize of 1 to 400; without one the whole result is
// returned. A marker resumes at a key, so a deletion between pages skips nothing.
func PageResults[T any](scope string, items []T, key func(T) string, marker *string, pageSize *int64) ([]T, *string, error) {
	if pageSize != nil {
		switch {
		case *pageSize < 1:
			return nil, nil, awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value '%d' at 'pageSize' failed to satisfy constraint: Member must have value greater than or equal to 1", *pageSize)
		case *pageSize > 400:
			return nil, nil, awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value '%d' at 'pageSize' failed to satisfy constraint: Member must have value less than or equal to 400", *pageSize)
		}
	}
	req, err := paging.NewRequest(scope, int(aws.Int64Value(pageSize)), aws.StringValue(marker))
	if err != nil {
		return nil, nil, awserrors.Errorf(awserrors.ErrorValidationError, "Invalid Marker Id: %s", aws.StringValue(marker))
	}
	page, next := paging.Page(items, key, req)
	if next == "" {
		return page, nil, nil
	}
	return page, aws.String(next), nil
}

// --- Target registration ---

// targetKey identifies a registered target within its group. Port is always the
// resolved one (the group default when the caller sent none), so the same target
// never appears under two keys.
func targetKey(id string, port int64) string {
	return fmt.Sprintf("%s:%d", id, port)
}

// updateTargetGroupCAS mutates the target group at arn under optimistic
// concurrency, mapping an absent or cross-account record onto the ELBv2
// not-found error and anything unclassified onto an internal error.
func (s *ELBv2ServiceImpl) updateTargetGroupCAS(ctx context.Context, arn, accountID, opName string, mutate func(*TargetGroupRecord) (bool, error)) (*TargetGroupRecord, error) {
	tg, err := s.store.UpdateTargetGroupByArn(ctx, arn, func(rec *TargetGroupRecord) (bool, error) {
		if rec.AccountID != accountID {
			return false, ErrTargetGroupNotFound
		}
		return mutate(rec)
	})
	switch {
	case err == nil:
		return tg, nil
	case errors.Is(err, ErrTargetGroupNotFound):
		return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
	}
	// An error the mutation raised already carries its own AWS code; only an
	// unclassified store or contention failure becomes an internal error.
	if _, ok := awserrors.ResolveErrorCode(err); ok {
		return nil, err
	}
	slog.ErrorContext(ctx, opName+": failed to update TG", "arn", arn, "err", err)
	return nil, errors.New(awserrors.ErrorServerInternal)
}

func (s *ELBv2ServiceImpl) RegisterTargets(ctx context.Context, input *elbv2.RegisterTargetsInput, accountID string) (*elbv2.RegisterTargetsOutput, error) {
	if input.TargetGroupArn == nil || *input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	tgArn := *input.TargetGroupArn

	tg, err := s.store.GetTargetGroupByArn(ctx, tgArn)
	if err != nil {
		slog.ErrorContext(ctx, "RegisterTargets: failed to get TG", "arn", tgArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if tg == nil || tg.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
	}

	// Resolve private IPs before the CAS loop: an ENI lookup is network I/O and
	// must not repeat on every retry. An already-registered target is skipped
	// without one, so re-registering never depends on the instance still existing.
	registered := make(map[string]bool, len(tg.Targets))
	for _, t := range tg.Targets {
		registered[targetKey(t.Id, t.Port)] = t.HealthState != TargetHealthDraining
	}
	pending := make([]Target, 0, len(input.Targets))
	var invalid []string
	for _, td := range input.Targets {
		if td.Id == nil {
			continue
		}
		port := tg.Port
		if td.Port != nil {
			port = *td.Port
		}
		if tg.Protocol == ProtocolGENEVE {
			if err := checkGENEVEPort(&port, "Port must be 6081 for targets on a GENEVE target group."); err != nil {
				return nil, err
			}
		}
		if registered[targetKey(*td.Id, port)] {
			continue // Already registered
		}
		privateIP, found, err := s.resolveRegisteredTargetIP(ctx, tg.TargetType, *td.Id, accountID)
		if err != nil {
			return nil, err
		}
		if tg.Protocol == ProtocolGENEVE && tg.TargetType == TargetTypeIP {
			if err := s.checkGENEVETargetAddress(ctx, tg, privateIP); err != nil {
				return nil, err
			}
		}
		if !found {
			invalid = append(invalid, "'"+*td.Id+"'")
			continue
		}
		pending = append(pending, Target{
			Id:          *td.Id,
			Port:        port,
			HealthState: TargetHealthInitial,
			HealthDesc:  "Target registration is in progress",
			PrivateIP:   privateIP,
		})
	}
	registeredAt := time.Now().UTC()

	if len(invalid) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "The following targets are not valid instances: %s", strings.Join(invalid, ", "))
	}

	// The append runs against the record as committed, not the copy read above,
	// so two concurrent registrations on one group both land.
	if _, err := s.updateTargetGroupCAS(ctx, tgArn, accountID, "RegisterTargets", func(rec *TargetGroupRecord) (bool, error) {
		present := make(map[string]int, len(rec.Targets))
		for i, t := range rec.Targets {
			present[targetKey(t.Id, t.Port)] = i
		}
		changed := false
		for _, t := range pending {
			t.RegisteredAt = registeredAt
			key := targetKey(t.Id, t.Port)
			// Registering a draining target again ends its deregistration.
			if i, ok := present[key]; ok {
				if rec.Targets[i].HealthState == TargetHealthDraining {
					rec.Targets[i] = t
					changed = true
				}
				continue
			}
			present[key] = len(rec.Targets)
			rec.Targets = append(rec.Targets, t)
			changed = true
		}
		return changed, nil
	}); err != nil {
		return nil, err
	}

	// A gateway node converges on the recorded targets from its heartbeat, so
	// the request does not wait for its configuration.
	if tg.Protocol != ProtocolGENEVE {
		if err := s.updateStoredConfigForTargetGroup(ctx, tgArn); err != nil {
			slog.ErrorContext(ctx, "RegisterTargets: failed to update config", "arn", tgArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	slog.InfoContext(ctx, "RegisterTargets completed", "tgArn", tgArn, "targetsAdded", len(input.Targets), "accountID", accountID)

	return &elbv2.RegisterTargetsOutput{}, nil
}

func (s *ELBv2ServiceImpl) DeregisterTargets(ctx context.Context, input *elbv2.DeregisterTargetsInput, accountID string) (*elbv2.DeregisterTargetsOutput, error) {
	if input.TargetGroupArn == nil || *input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	tgArn := *input.TargetGroupArn

	tg, err := s.store.GetTargetGroupByArn(ctx, tgArn)
	if err != nil {
		slog.ErrorContext(ctx, "DeregisterTargets: failed to get TG", "arn", tgArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if tg == nil || tg.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
	}

	// Build removal set
	removeSet := make(map[string]bool)
	for _, td := range input.Targets {
		if td.Id == nil {
			continue
		}
		port := tg.Port
		if td.Port != nil {
			port = *td.Port
		}
		removeSet[targetKey(*td.Id, port)] = true
	}

	// A target of an OVN load balancer always drains; the data-path leader
	// removes it once the delay has passed, also when the delay is zero.
	ovnDrain := false
	if networkTargetProtocol(tg.Protocol) {
		ovnDrain, err = s.dependencyBlocks(ctx, dependencyTargetGroup, tg.TargetGroupID, "")
		if err != nil {
			slog.ErrorContext(ctx, "DeregisterTargets: failed to read the listeners of a target group", "arn", tgArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	// removed is rebuilt on every attempt, so a lost CAS race cannot leave a
	// target from an abandoned attempt in the health-checker eviction list.
	var removed []Target
	now := s.clockNow().UTC()
	updated, err := s.updateTargetGroupCAS(ctx, tgArn, accountID, "DeregisterTargets", func(rec *TargetGroupRecord) (bool, error) {
		removed = nil
		drains := ovnDrain || (rec.Protocol == ProtocolGENEVE && deregistrationDelay(rec) > 0)
		remaining := make([]Target, 0, len(rec.Targets))
		for _, t := range rec.Targets {
			if removeSet[targetKey(t.Id, t.Port)] {
				if drains && t.HealthState == TargetHealthDraining {
					remaining = append(remaining, t)
					continue
				}
				removed = append(removed, t)
				if drains {
					t.HealthState, t.HealthDesc, t.DeregisteredAt = TargetHealthDraining, "Target deregistration is in progress", now
					remaining = append(remaining, t)
				}
				continue
			}
			remaining = append(remaining, t)
		}
		if len(removed) == 0 {
			return false, nil
		}
		rec.Targets = remaining
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	for _, t := range removed {
		s.hc.removeTarget(updated.TargetGroupID, t.Id, t.Port)
	}

	// A gateway node converges from its heartbeat, as in RegisterTargets. The
	// data-path leader converges an OVN load balancer, so its group needs no
	// configuration fan-out.
	if tg.Protocol != ProtocolGENEVE && !ovnDrain {
		if err := s.updateStoredConfigForTargetGroup(ctx, tgArn); err != nil {
			slog.ErrorContext(ctx, "DeregisterTargets: failed to update config", "arn", tgArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	slog.InfoContext(ctx, "DeregisterTargets completed", "tgArn", tgArn, "targetsRemoved", len(input.Targets), "accountID", accountID)

	return &elbv2.DeregisterTargetsOutput{}, nil
}

func (s *ELBv2ServiceImpl) DescribeTargetHealth(ctx context.Context, input *elbv2.DescribeTargetHealthInput, accountID string) (*elbv2.DescribeTargetHealthOutput, error) {
	if input.TargetGroupArn == nil || *input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	tg, err := s.store.GetTargetGroupByArn(ctx, *input.TargetGroupArn)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTargetHealth: failed to get TG", "arn", *input.TargetGroupArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if tg == nil || tg.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
	}

	// Optional: filter to specific targets
	targetFilter := make(map[string]bool)
	for _, td := range input.Targets {
		if td.Id != nil {
			targetFilter[*td.Id] = true
		}
	}

	// A target group not forwarded to by any listener serves no traffic; its
	// targets report "unused" (AWS Target.NotInUse), not "initial".
	inUse, err := s.store.TargetGroupInUse(ctx, tg.TargetGroupArn)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeTargetHealth: failed to check TG association", "arn", tg.TargetGroupArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	descriptions := make([]*elbv2.TargetHealthDescription, 0)
	for _, t := range tg.Targets {
		if len(targetFilter) > 0 && !targetFilter[t.Id] {
			continue
		}

		state, healthDesc := t.HealthState, t.HealthDesc
		var reason string
		if !inUse && t.HealthState != TargetHealthDraining {
			state = TargetHealthUnused
			healthDesc = "Target group is not configured to receive traffic from the load balancer"
			reason = "Target.NotInUse"
		}
		if t.HealthState == TargetHealthDraining {
			reason = "Target.DeregistrationInProgress"
		}

		health := &elbv2.TargetHealth{
			State:       aws.String(state),
			Description: aws.String(healthDesc),
		}
		if reason != "" {
			health.Reason = aws.String(reason)
		}
		desc := &elbv2.TargetHealthDescription{
			Target: &elbv2.TargetDescription{
				Id:   aws.String(t.Id),
				Port: aws.Int64(t.Port),
			},
			TargetHealth: health,
		}
		descriptions = append(descriptions, desc)
	}

	return &elbv2.DescribeTargetHealthOutput{
		TargetHealthDescriptions: descriptions,
	}, nil
}

// --- Listener operations ---

// listenerActionFromSDK converts an SDK listener action to stored form,
// preserving fixed-response/redirect config to avoid dangling backends.
func listenerActionFromSDK(a *elbv2.Action) ListenerAction {
	action := ListenerAction{}
	if a.Type != nil {
		action.Type = *a.Type
	}
	if a.TargetGroupArn != nil {
		action.TargetGroupArn = *a.TargetGroupArn
	}
	// Forward actions may carry the target group via ForwardConfig (the modern
	// weighted shape the LB controller emits) instead of the flat field. Flatten
	// the first target group so the single-TG model resolves it.
	if action.TargetGroupArn == "" && a.ForwardConfig != nil {
		for _, tg := range a.ForwardConfig.TargetGroups {
			if tg != nil && tg.TargetGroupArn != nil && *tg.TargetGroupArn != "" {
				action.TargetGroupArn = *tg.TargetGroupArn
				break
			}
		}
	}
	if a.FixedResponseConfig != nil {
		fr := &FixedResponseAction{}
		if a.FixedResponseConfig.StatusCode != nil {
			fr.StatusCode = *a.FixedResponseConfig.StatusCode
		}
		if a.FixedResponseConfig.ContentType != nil {
			fr.ContentType = *a.FixedResponseConfig.ContentType
		}
		if a.FixedResponseConfig.MessageBody != nil {
			fr.MessageBody = *a.FixedResponseConfig.MessageBody
		}
		action.FixedResponse = fr
	}
	if a.RedirectConfig != nil {
		rd := &RedirectAction{}
		if a.RedirectConfig.Protocol != nil {
			rd.Protocol = *a.RedirectConfig.Protocol
		}
		if a.RedirectConfig.Host != nil {
			rd.Host = *a.RedirectConfig.Host
		}
		if a.RedirectConfig.Port != nil {
			rd.Port = *a.RedirectConfig.Port
		}
		if a.RedirectConfig.Path != nil {
			rd.Path = *a.RedirectConfig.Path
		}
		if a.RedirectConfig.Query != nil {
			rd.Query = *a.RedirectConfig.Query
		}
		if a.RedirectConfig.StatusCode != nil {
			rd.StatusCode = *a.RedirectConfig.StatusCode
		}
		action.Redirect = rd
	}
	return action
}

// validateListenerAction enforces the per-type action contract. Redirect and
// fixed-response fields are validated here so invalid input fails at the API,
// not at render time.
func validateListenerAction(a ListenerAction) error {
	if a.Type == ActionTypeRedirect {
		if a.Redirect == nil {
			return errors.New(awserrors.ErrorMissingParameter)
		}
		return validateRedirectAction(a.Redirect)
	}
	if a.Type == ActionTypeFixedResponse {
		return validateFixedResponseAction(a.FixedResponse)
	}
	return nil
}

// fixedResponseContentTypes are the only ContentType values ELBv2 accepts.
var fixedResponseContentTypes = map[string]bool{
	"text/plain":             true,
	"text/css":               true,
	"text/html":              true,
	"application/javascript": true,
	"application/json":       true,
}

// maxFixedResponseBodyLen is ELBv2's MessageBody length limit in characters.
const maxFixedResponseBodyLen = 1024

// validateFixedResponseAction rejects a ContentType ELBv2 does not allow, or a
// MessageBody that is too long or holds control characters.
func validateFixedResponseAction(fr *FixedResponseAction) error {
	if fr == nil {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	if fr.ContentType != "" && !fixedResponseContentTypes[fr.ContentType] {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if utf8.RuneCountInString(fr.MessageBody) > maxFixedResponseBodyLen {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	if strings.ContainsFunc(fr.MessageBody, unicode.IsControl) {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return nil
}

// validateRedirectAction rejects an unsupported status code or render-unsafe fields.
func validateRedirectAction(rd *RedirectAction) error {
	if rd == nil {
		return errors.New(awserrors.ErrorMissingParameter)
	}
	switch rd.StatusCode {
	case "HTTP_301", "HTTP_302":
	default:
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	for _, f := range []string{rd.Protocol, rd.Host, rd.Port, rd.Path, rd.Query} {
		if !validRedirectField(f) {
			return errors.New(awserrors.ErrorInvalidParameterValue)
		}
	}
	return nil
}

// buildListenerCertificates validates certificates and SSL policy for a listener.
// Secure protocols require exactly one default cert and receive a default SslPolicy when unset.
func buildListenerCertificates(protocol string, in []*elbv2.Certificate, sslPolicy *string) ([]ListenerCertificate, string, error) {
	policy := ""
	if sslPolicy != nil {
		policy = *sslPolicy
	}

	if !protocolRequiresCert(protocol) {
		if len(in) > 0 || policy != "" {
			return nil, "", errors.New(awserrors.ErrorInvalidParameterValue)
		}
		return nil, "", nil
	}

	if len(in) == 0 {
		return nil, "", awserrors.Errorf(awserrors.ErrorValidationError, "A certificate must be specified for %s listeners", protocol)
	}

	certs := make([]ListenerCertificate, 0, len(in))
	defaults := 0
	for _, c := range in {
		if c == nil || c.CertificateArn == nil || *c.CertificateArn == "" {
			return nil, "", errors.New(awserrors.ErrorInvalidParameterValue)
		}
		isDefault := c.IsDefault != nil && *c.IsDefault
		if isDefault {
			defaults++
		}
		certs = append(certs, ListenerCertificate{
			CertificateArn: *c.CertificateArn,
			IsDefault:      isDefault,
		})
	}
	switch defaults {
	case 0:
		certs[0].IsDefault = true
	case 1:
	default:
		return nil, "", errors.New(awserrors.ErrorInvalidParameterValue)
	}

	if policy == "" {
		policy = DefaultSslPolicy
	} else if !isKnownSslPolicy(policy) {
		return nil, "", awserrors.Errorf(awserrors.ErrorELBv2SSLPolicyNotFound, "SSL policy '%s' not found", policy)
	}

	return certs, policy, nil
}

func (s *ELBv2ServiceImpl) CreateListener(ctx context.Context, input *elbv2.CreateListenerInput, accountID string) (*elbv2.CreateListenerOutput, error) {
	if input.LoadBalancerArn == nil || *input.LoadBalancerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.DefaultActions) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, *input.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "CreateListener: failed to get LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// A deleting load balancer is already gone to its owner.
	if lb == nil || lb.AccountID != accountID || lb.State == StateDeleting {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}

	protocol := ProtocolHTTP
	if input.Protocol != nil && *input.Protocol != "" {
		protocol = *input.Protocol
	}
	port := int64(80)
	if input.Port != nil {
		port = *input.Port
	}

	// Validate protocol is appropriate for the LB type.
	switch lb.Type {
	case LoadBalancerTypeGateway:
		if input.Protocol != nil || input.Port != nil {
			return nil, errGatewayListenerPort()
		}
		protocol, port = "", 0
	case LoadBalancerTypeNetwork:
		switch protocol {
		case ProtocolTCP, ProtocolUDP, ProtocolTLS, ProtocolTCPUDP:
			// valid NLB protocols
		default:
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		if err := checkOVNListenerProtocol(lb, protocol); err != nil {
			return nil, err
		}
	default: // application
		switch protocol {
		case ProtocolHTTP, ProtocolHTTPS:
			// valid ALB protocols
		default:
			return nil, awserrors.Errorf(awserrors.ErrorValidationError, "Listener protocol '%s' must be one of 'HTTPS, HTTP'", protocol)
		}
	}

	// Check for duplicate listener on same port
	existingListeners, err := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "CreateListener: failed to list existing listeners", "lbArn", lb.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	for _, l := range existingListeners {
		if l.Port == port {
			return nil, awserrors.Errorf(awserrors.ErrorELBv2DuplicateListener,
				"A listener already exists on this port for this load balancer '%s'", lb.LoadBalancerArn)
		}
	}

	// Validate listener-to-target-group protocol compatibility.
	for _, sdk := range input.DefaultActions {
		// Check the stored form: it also takes the group from ForwardConfig.
		if a := listenerActionFromSDK(sdk); a.Type == ActionTypeForward && a.TargetGroupArn != "" {
			tg, tgErr := s.store.GetTargetGroupByArn(ctx, a.TargetGroupArn)
			if tgErr != nil {
				slog.ErrorContext(ctx, "CreateListener: failed to get target group", "arn", a.TargetGroupArn, "err", tgErr)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			if tg == nil || tg.AccountID != accountID {
				return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
			}
			if !isCompatibleProtocol(protocol, tg.Protocol) {
				return nil, incompatibleGroupError(protocol, tg.TargetGroupArn)
			}
			if err := checkOVNListenerGroup(lb, tg); err != nil {
				return nil, err
			}
		}
	}

	certs, sslPolicy, err := buildListenerCertificates(protocol, input.Certificates, input.SslPolicy)
	if err != nil {
		return nil, err
	}
	if err := s.validateListenerCerts(ctx, certs, accountID); err != nil {
		return nil, err
	}

	listenerID := awsidentifiers.GenerateResourceID("lst")
	listenerArn := resourcearn.FormatELBv2Listener(s.region, accountID, lb.Name, lb.LoadBalancerID, listenerID, lb.Type)

	var actions []ListenerAction
	for _, a := range input.DefaultActions {
		action := listenerActionFromSDK(a)
		if err := validateListenerAction(action); err != nil {
			return nil, err
		}
		actions = append(actions, action)
	}

	tags, err := tagsFromSDK(input.Tags)
	if err != nil {
		return nil, err
	}

	record := &ListenerRecord{
		ListenerArn:     listenerArn,
		ListenerID:      listenerID,
		LoadBalancerArn: lb.LoadBalancerArn,
		Protocol:        protocol,
		Port:            port,
		DefaultActions:  actions,
		AccountID:       accountID,
		CreatedAt:       time.Now().UTC(),
		Certificates:    certs,
		SslPolicy:       sslPolicy,
		Tags:            tags,
	}

	// Snapshot cert usage before persisting so the InUseBy index can be
	// reconciled against it once the new listener is in the store.
	certsBefore, certsBeforeErr := s.certsUsedByLB(ctx, lb.LoadBalancerArn)
	if certsBeforeErr != nil {
		slog.ErrorContext(ctx, "CreateListener: failed to snapshot cert usage", "lbArn", lb.LoadBalancerArn, "err", certsBeforeErr)
	}

	// The target groups are marked in use before the listener names them.
	if isOVNNetworkLB(lb) {
		if err := s.store.PutDependencyKeys(ctx, listenerID, dependencyTargetGroup, listenerTargetGroupIDs(record)); err != nil {
			slog.ErrorContext(ctx, "CreateListener: failed to mark target groups in use", "listenerId", listenerID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}
	if err := s.store.PutListener(ctx, record); err != nil {
		slog.ErrorContext(ctx, "CreateListener: failed to persist record", "listenerId", listenerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.syncCertInUseIndex(ctx, lb.LoadBalancerArn, certsBefore)

	// Open the listener port on the NLB's managed front-end SG so inbound
	// traffic from the configured client CIDRs is admitted by the OVN ACL
	// (NLB ENIs would otherwise sit in the intra-SG-only default SG).
	var authorizedCIDRs []string
	if lb.Type == LoadBalancerTypeNetwork && lb.NLBManagedSGID != "" && s.VPCService != nil {
		cidrs, cidrErr := s.resolveNLBIngressCIDRs(ctx, lb)
		if cidrErr != nil {
			slog.ErrorContext(ctx, "CreateListener: resolve ingress CIDRs failed", "lbArn", lb.LoadBalancerArn, "err", cidrErr)
			s.rollbackListener(ctx, record, lb, protocol, port, nil, accountID)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		if authErr := s.authorizeNLBListenerPort(ctx, lb, protocol, port, cidrs, accountID); authErr != nil {
			slog.ErrorContext(ctx, "CreateListener: authorize listener port failed", "lbArn", lb.LoadBalancerArn, "port", port, "err", authErr)
			s.rollbackListener(ctx, record, lb, protocol, port, nil, accountID)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		authorizedCIDRs = cidrs
	}

	// Start or reload HAProxy now that a listener exists
	if err := s.updateStoredConfig(ctx, lb); err != nil {
		slog.ErrorContext(ctx, "CreateListener: failed to update config", "listenerId", listenerID, "err", err)
		s.rollbackListener(ctx, record, lb, protocol, port, authorizedCIDRs, accountID)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "CreateListener completed", "listenerArn", listenerArn, "lbArn", lb.LoadBalancerArn, "port", port, "accountID", accountID)

	return &elbv2.CreateListenerOutput{
		Listeners: []*elbv2.Listener{s.listenerRecordToSDK(record)},
	}, nil
}

// rollbackListener removes a listener persisted before post-persist wiring failed.
// authorizedCIDRs is non-empty when the NLB port was already opened — it is
// revoked first. Cleanup errors are logged but not returned.
func (s *ELBv2ServiceImpl) rollbackListener(ctx context.Context, record *ListenerRecord, lb *LoadBalancerRecord, protocol string, port int64, authorizedCIDRs []string, accountID string) {
	if len(authorizedCIDRs) > 0 {
		if err := s.revokeNLBListenerPort(ctx, lb, protocol, port, authorizedCIDRs, accountID); err != nil {
			slog.ErrorContext(ctx, "CreateListener: rollback failed to revoke listener port", "lbArn", lb.LoadBalancerArn, "port", port, "err", err)
		}
	}
	if err := s.deleteListenerCascade(ctx, record); err != nil {
		slog.ErrorContext(ctx, "CreateListener: rollback failed to delete listener", "listenerArn", record.ListenerArn, "err", err)
	}
}

// deleteListenerCascade removes a listener and all of its rules. Shared by
// DeleteListener and DeleteLoadBalancer so LB teardown never bypasses the rule
// cascade and leaves orphan rules that pin a target group as ResourceInUse.
func (s *ELBv2ServiceImpl) deleteListenerCascade(ctx context.Context, listener *ListenerRecord) error {
	// Snapshot cert usage before the listener disappears so the InUseBy index
	// can be reconciled once it's gone. Shared by DeleteListener, DeleteLoadBalancer's
	// per-listener loop, and rollbackListener, so this is the single point where
	// listener removal always keeps the index from drifting.
	certsBefore, certsBeforeErr := s.certsUsedByLB(ctx, listener.LoadBalancerArn)
	if certsBeforeErr != nil {
		slog.ErrorContext(ctx, "deleteListenerCascade: failed to snapshot cert usage", "lbArn", listener.LoadBalancerArn, "err", certsBeforeErr)
	}

	rules, err := s.store.ListRulesByListener(ctx, listener.ListenerArn)
	if err != nil {
		return fmt.Errorf("list rules for listener %s: %w", listener.ListenerArn, err)
	}
	for _, r := range rules {
		if err := s.store.DeleteRule(ctx, r.RuleID); err != nil {
			return fmt.Errorf("delete rule %s: %w", r.RuleID, err)
		}
	}
	if err := s.store.DeleteListener(ctx, listener.ListenerID); err != nil {
		return fmt.Errorf("delete listener %s: %w", listener.ListenerID, err)
	}
	// The keys go after the listener; a failed delete is left to the sweep.
	if err := s.store.deleteListenerDependencyKeys(ctx, listener); err != nil {
		slog.WarnContext(ctx, "deleteListenerCascade: failed to remove target group keys", "listenerId", listener.ListenerID, "err", err)
	}

	s.syncCertInUseIndex(ctx, listener.LoadBalancerArn, certsBefore)
	return nil
}

func (s *ELBv2ServiceImpl) DeleteListener(ctx context.Context, input *elbv2.DeleteListenerInput, accountID string) (*elbv2.DeleteListenerOutput, error) {
	if input.ListenerArn == nil || *input.ListenerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	listener, err := s.store.GetListenerByArn(ctx, *input.ListenerArn)
	if err != nil {
		slog.ErrorContext(ctx, "DeleteListener: failed to get listener", "arn", *input.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if listener == nil || listener.AccountID != accountID {
		// Idempotent: return success for absent/unowned listeners.
		return &elbv2.DeleteListenerOutput{}, nil
	}

	// Cascade-delete rules so a recreated listener doesn't inherit orphans.
	if err := s.deleteListenerCascade(ctx, listener); err != nil {
		slog.ErrorContext(ctx, "DeleteListener: failed to cascade-delete listener", "listenerArn", listener.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Reload or stop HAProxy after listener removal
	lb, lbErr := s.store.replicaReads().GetLoadBalancerByArn(ctx, listener.LoadBalancerArn)
	if lbErr == nil && lb != nil {
		// Close the listener port on the NLB's managed front-end SG.
		if lb.Type == LoadBalancerTypeNetwork && lb.NLBManagedSGID != "" && s.VPCService != nil {
			if cidrs, cidrErr := s.resolveNLBIngressCIDRs(ctx, lb); cidrErr == nil {
				if revokeErr := s.revokeNLBListenerPort(ctx, lb, listener.Protocol, listener.Port, cidrs, accountID); revokeErr != nil {
					slog.WarnContext(ctx, "DeleteListener: revoke listener port failed", "lbArn", lb.LoadBalancerArn, "port", listener.Port, "err", revokeErr)
				}
			} else {
				slog.WarnContext(ctx, "DeleteListener: resolve ingress CIDRs failed", "lbArn", lb.LoadBalancerArn, "err", cidrErr)
			}
		}
		if err := s.updateStoredConfig(ctx, lb); err != nil {
			slog.ErrorContext(ctx, "DeleteListener: failed to update config", "listenerArn", *input.ListenerArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	slog.InfoContext(ctx, "DeleteListener completed", "listenerArn", *input.ListenerArn, "accountID", accountID)

	return &elbv2.DeleteListenerOutput{}, nil
}

func (s *ELBv2ServiceImpl) ModifyListener(ctx context.Context, input *elbv2.ModifyListenerInput, accountID string) (*elbv2.ModifyListenerOutput, error) {
	if input == nil || input.ListenerArn == nil || *input.ListenerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	listener, err := s.store.GetListenerByArn(ctx, *input.ListenerArn)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyListener: failed to get listener", "arn", *input.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if listener == nil || listener.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2ListenerNotFound)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, listener.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "ModifyListener: failed to get LB", "arn", listener.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}

	// Snapshot cert usage before any mutation below so the InUseBy index can be
	// reconciled once the change is persisted.
	certsBefore, certsBeforeErr := s.certsUsedByLB(ctx, lb.LoadBalancerArn)
	if certsBeforeErr != nil {
		slog.ErrorContext(ctx, "ModifyListener: failed to snapshot cert usage", "lbArn", lb.LoadBalancerArn, "err", certsBeforeErr)
	}

	updated := *listener

	if lb.Type == LoadBalancerTypeGateway && (input.Protocol != nil || input.Port != nil) {
		return nil, errGatewayListenerPort()
	}
	if input.Protocol != nil && *input.Protocol != "" {
		proto := *input.Protocol
		switch lb.Type {
		case LoadBalancerTypeNetwork:
			switch proto {
			case ProtocolTCP, ProtocolUDP, ProtocolTLS, ProtocolTCPUDP:
			default:
				return nil, errors.New(awserrors.ErrorInvalidParameterValue)
			}
			if err := checkOVNListenerProtocol(lb, proto); err != nil {
				return nil, err
			}
		default:
			switch proto {
			case ProtocolHTTP, ProtocolHTTPS:
			default:
				return nil, errors.New(awserrors.ErrorInvalidParameterValue)
			}
		}
		updated.Protocol = proto
	}

	if input.Port != nil {
		newPort := *input.Port
		if newPort != updated.Port {
			existingListeners, listErr := s.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
			if listErr != nil {
				slog.ErrorContext(ctx, "ModifyListener: failed to list existing listeners", "lbArn", lb.LoadBalancerArn, "err", listErr)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			for _, l := range existingListeners {
				if l.ListenerID == updated.ListenerID {
					continue
				}
				if l.Port == newPort {
					return nil, awserrors.Errorf(awserrors.ErrorELBv2DuplicateListener,
						"A listener already exists on this port for this load balancer '%s'", lb.LoadBalancerArn)
				}
			}
			updated.Port = newPort
		}
	}

	if len(input.DefaultActions) > 0 {
		var actions []ListenerAction
		for _, a := range input.DefaultActions {
			action := listenerActionFromSDK(a)
			if err := validateListenerAction(action); err != nil {
				return nil, err
			}
			if action.Type == ActionTypeForward && action.TargetGroupArn != "" {
				tg, tgErr := s.store.GetTargetGroupByArn(ctx, action.TargetGroupArn)
				if tgErr != nil {
					slog.ErrorContext(ctx, "ModifyListener: failed to get target group", "arn", action.TargetGroupArn, "err", tgErr)
					return nil, errors.New(awserrors.ErrorServerInternal)
				}
				if tg == nil || tg.AccountID != accountID {
					return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
				}
				if !isCompatibleProtocol(updated.Protocol, tg.Protocol) {
					return nil, incompatibleGroupError(updated.Protocol, tg.TargetGroupArn)
				}
				if err := checkOVNListenerGroup(lb, tg); err != nil {
					return nil, err
				}
			}
			actions = append(actions, action)
		}
		updated.DefaultActions = actions
	} else if input.Protocol != nil && updated.Protocol != listener.Protocol {
		for _, a := range updated.DefaultActions {
			if a.Type != ActionTypeForward || a.TargetGroupArn == "" {
				continue
			}
			tg, tgErr := s.store.GetTargetGroupByArn(ctx, a.TargetGroupArn)
			if tgErr != nil {
				slog.ErrorContext(ctx, "ModifyListener: failed to get target group", "arn", a.TargetGroupArn, "err", tgErr)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			if tg == nil || tg.AccountID != accountID {
				return nil, errors.New(awserrors.ErrorELBv2TargetGroupNotFound)
			}
			if !isCompatibleProtocol(updated.Protocol, tg.Protocol) {
				return nil, errors.New(awserrors.ErrorInvalidParameterValue)
			}
			if err := checkOVNListenerGroup(lb, tg); err != nil {
				return nil, err
			}
		}
	}

	// Cert/policy: switching to non-secure clears material; staying/switching to secure validates it.
	if !protocolRequiresCert(updated.Protocol) {
		if len(input.Certificates) > 0 || (input.SslPolicy != nil && *input.SslPolicy != "") {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		updated.Certificates = nil
		updated.SslPolicy = ""
	} else {
		inCerts := input.Certificates
		if inCerts == nil {
			for _, c := range updated.Certificates {
				inCerts = append(inCerts, &elbv2.Certificate{
					CertificateArn: aws.String(c.CertificateArn),
					IsDefault:      aws.Bool(c.IsDefault),
				})
			}
		}
		sslPolicy := input.SslPolicy
		if sslPolicy == nil && updated.SslPolicy != "" {
			sslPolicy = aws.String(updated.SslPolicy)
		}
		certs, policy, certErr := buildListenerCertificates(updated.Protocol, inCerts, sslPolicy)
		if certErr != nil {
			return nil, certErr
		}
		if certErr := s.validateListenerCerts(ctx, certs, accountID); certErr != nil {
			return nil, certErr
		}
		updated.Certificates = certs
		updated.SslPolicy = policy
	}

	if isOVNNetworkLB(lb) {
		if err := s.store.PutDependencyKeys(ctx, updated.ListenerID, dependencyTargetGroup, listenerTargetGroupIDs(&updated)); err != nil {
			slog.ErrorContext(ctx, "ModifyListener: failed to mark target groups in use", "listenerId", updated.ListenerID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}
	if err := s.store.PutListener(ctx, &updated); err != nil {
		slog.ErrorContext(ctx, "ModifyListener: failed to persist record", "listenerId", updated.ListenerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.syncCertInUseIndex(ctx, lb.LoadBalancerArn, certsBefore)

	if err := s.updateStoredConfig(ctx, lb); err != nil {
		slog.ErrorContext(ctx, "ModifyListener: failed to update config", "listenerArn", updated.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "ModifyListener completed", "listenerArn", updated.ListenerArn, "lbArn", lb.LoadBalancerArn, "port", updated.Port, "protocol", updated.Protocol, "accountID", accountID)

	return &elbv2.ModifyListenerOutput{
		Listeners: []*elbv2.Listener{s.listenerRecordToSDK(&updated)},
	}, nil
}

func (s *ELBv2ServiceImpl) DescribeListeners(ctx context.Context, input *elbv2.DescribeListenersInput, accountID string) (*elbv2.DescribeListenersOutput, error) {
	var listeners []*ListenerRecord
	var err error

	// The listeners of a deleting load balancer stay until the intent pass
	// removes them; they are gone to the owner at once. One read per parent.
	deleting := make(map[string]bool)
	if lbArn := aws.StringValue(input.LoadBalancerArn); lbArn != "" {
		if err := s.requireLoadBalancer(ctx, lbArn, accountID); err != nil {
			return nil, err
		}
		deleting[lbArn] = false
		listeners, err = s.store.ListListenersByLB(ctx, lbArn)
	} else {
		listeners, err = s.store.ListListeners(ctx)
	}
	if err != nil {
		slog.ErrorContext(ctx, "DescribeListeners: failed to list listeners", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Filter by ARN if specified
	arnFilter := make(map[string]bool)
	missing := make(map[string]bool)
	for _, arn := range input.ListenerArns {
		if arn != nil {
			arnFilter[*arn] = true
			missing[*arn] = true
		}
	}

	result := make([]*elbv2.Listener, 0)
	for _, l := range listeners {
		if l.AccountID != accountID {
			continue
		}
		if len(arnFilter) > 0 && !arnFilter[l.ListenerArn] {
			continue
		}
		gone, seen := deleting[l.LoadBalancerArn]
		if !seen {
			lb, err := s.store.GetLoadBalancerByArn(ctx, l.LoadBalancerArn)
			if err != nil {
				slog.ErrorContext(ctx, "DescribeListeners: failed to get LB", "lbArn", l.LoadBalancerArn, "err", err)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			gone = lb != nil && lb.State == StateDeleting
			deleting[l.LoadBalancerArn] = gone
		}
		if gone {
			continue
		}
		result = append(result, s.listenerRecordToSDK(l))
		delete(missing, l.ListenerArn)
	}
	if len(missing) > 0 {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2ListenerNotFound, "One or more listeners not found")
	}

	page, nextMarker, err := PageResults("DescribeListeners", result, func(l *elbv2.Listener) string {
		return aws.StringValue(l.ListenerArn)
	}, input.Marker, input.PageSize)
	if err != nil {
		return nil, err
	}

	return &elbv2.DescribeListenersOutput{
		Listeners:  page,
		NextMarker: nextMarker,
	}, nil
}

// requireLoadBalancer fails with AWS's LoadBalancerNotFound unless lbArn names a
// load balancer of accountID. An unparseable ARN is reported as not found rather
// than reaching the KV store, which rejects some characters as an invalid key.
func (s *ELBv2ServiceImpl) requireLoadBalancer(ctx context.Context, lbArn, accountID string) error {
	var lb *LoadBalancerRecord
	if parsed, ok := resourcearn.ParseELBv2(lbArn); ok && parsed.Kind == resourcearn.ELBv2LoadBalancer {
		var err error
		if lb, err = s.store.GetLoadBalancerByArn(ctx, lbArn); err != nil {
			slog.ErrorContext(ctx, "elbv2: failed to get LB", "lbArn", lbArn, "err", err)
			return errors.New(awserrors.ErrorServerInternal)
		}
	}
	if lb == nil || lb.AccountID != accountID || lb.State == StateDeleting {
		return awserrors.Errorf(awserrors.ErrorELBv2LoadBalancerNotFound, "Load balancer '%s' not found", lbArn)
	}
	return nil
}

// --- Tag operations ---

// DescribeTags returns tags for ELBv2 resources read from the record stores.
// Cross-account or unknown ARNs return a not-found error.
func (s *ELBv2ServiceImpl) DescribeTags(ctx context.Context, input *elbv2.DescribeTagsInput, accountID string) (*elbv2.DescribeTagsOutput, error) {
	if input == nil || len(input.ResourceArns) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	descriptions := make([]*elbv2.TagDescription, 0, len(input.ResourceArns))
	for _, arnPtr := range input.ResourceArns {
		if arnPtr == nil || *arnPtr == "" {
			return nil, errors.New(awserrors.ErrorMissingParameter)
		}
		arn := *arnPtr

		h, notFoundError, found, err := s.resolveTaggable(ctx, arn)
		if err != nil {
			return nil, err
		}
		if !found {
			if lArn, isDefault := listenerArnFromDefaultRuleArn(arn); isDefault {
				// Synthetic default rule: not stored, carries no tags. Resolve via
				// its parent listener so a controller's post-create rule-tag sync
				// gets an empty TagDescription instead of an error.
				l, lErr := s.store.GetListenerByArn(ctx, lArn)
				if lErr != nil {
					slog.ErrorContext(ctx, "DescribeTags: failed to get listener", "arn", lArn, "err", lErr)
					return nil, errors.New(awserrors.ErrorServerInternal)
				}
				if l != nil {
					found = true
					h = taggable{owner: l.AccountID}
				}
			}
		}

		if !found || h.owner != accountID {
			return nil, errors.New(notFoundError)
		}

		descriptions = append(descriptions, &elbv2.TagDescription{
			ResourceArn: aws.String(arn),
			Tags:        tagsMapToSDK(h.tags),
		})
	}

	return &elbv2.DescribeTagsOutput{
		TagDescriptions: descriptions,
	}, nil
}

// maxResourceTags is AWS's per-resource tag limit for ELBv2 resources.
const maxResourceTags = 50

// tagCharsPattern is the ELBv2 model's TagKey and TagValue pattern.
var tagCharsPattern = regexp.MustCompile(`^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$`)

// tagsFromSDK validates tags against the ELBv2 model and converts them into a
// tag map, storing a missing Value as "".
func tagsFromSDK(tags []*elbv2.Tag) (map[string]string, error) {
	if tags != nil && len(tags) == 0 {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value at 'tags' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	m := make(map[string]string, len(tags))
	for i, tag := range tags {
		if tag == nil || tag.Key == nil {
			return nil, awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value null at 'tags.%d.member.key' failed to satisfy constraint: Member must not be null", i+1)
		}
		if err := validateTagString(*tag.Key, fmt.Sprintf("tags.%d.member.key", i+1), 1, 128); err != nil {
			return nil, err
		}
		v := aws.StringValue(tag.Value)
		if err := validateTagString(v, fmt.Sprintf("tags.%d.member.value", i+1), 0, 256); err != nil {
			return nil, err
		}
		if _, dup := m[*tag.Key]; dup {
			return nil, errors.New(awserrors.ErrorELBv2DuplicateTagKeys)
		}
		m[*tag.Key] = v
	}
	if len(m) > maxResourceTags {
		return nil, errTooManyTags()
	}
	return m, nil
}

func validateTagString(v, member string, minLen, maxLen int) error {
	n := utf8.RuneCountInString(v)
	if n < minLen {
		return awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value at '%s' failed to satisfy constraint: Member must have length greater than or equal to %d", member, minLen)
	}
	if n > maxLen {
		return awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value at '%s' failed to satisfy constraint: Member must have length less than or equal to %d", member, maxLen)
	}
	if !tagCharsPattern.MatchString(v) {
		return awserrors.Errorf(awserrors.ErrorValidationError, "1 validation error detected: Value at '%s' failed to satisfy constraint: Member must satisfy regular expression pattern: %s", member, tagCharsPattern.String())
	}
	return nil
}

func errTooManyTags() error {
	return awserrors.Errorf(awserrors.ErrorELBv2TooManyTags, "You've reached the limit on the number of tags for this resource.")
}

// tagsMapToSDK converts a tag map into a sorted SDK Tag slice; returns nil for empty input.
func tagsMapToSDK(tags map[string]string) []*elbv2.Tag {
	if len(tags) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(tags))
	out := make([]*elbv2.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, &elbv2.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

func (s *ELBv2ServiceImpl) lbRecordToSDK(ctx context.Context, r *LoadBalancerRecord) *elbv2.LoadBalancer {
	lb := &elbv2.LoadBalancer{
		LoadBalancerArn:  aws.String(r.LoadBalancerArn),
		LoadBalancerName: aws.String(r.Name),
		DNSName:          aws.String(r.DNSName),
		Scheme:           aws.String(r.Scheme),
		Type:             aws.String(r.Type),
		IpAddressType:    aws.String(r.IPAddressType),
		CreatedTime:      aws.Time(r.CreatedAt),
		VpcId:            aws.String(r.VpcId),
		State: &elbv2.LoadBalancerState{
			Code: aws.String(r.State),
		},
	}
	if r.Type == LoadBalancerTypeGateway {
		lb.DNSName, lb.Scheme = nil, nil
	}
	if r.StateReason != "" {
		lb.State.Reason = aws.String(r.StateReason)
	}
	if s.impairedByEvidence(ctx, r) {
		lb.State.Code = aws.String(StateActiveImpaired)
	}

	for _, sg := range r.SecurityGroups {
		lb.SecurityGroups = append(lb.SecurityGroups, aws.String(sg))
	}

	// Build subnet → private IP map so each AZ entry surfaces the ENI's private IP.
	privateIPBySubnet := map[string]string{}
	if s.VPCService != nil && len(r.ENIs) > 0 {
		eniPtrs := make([]*string, 0, len(r.ENIs))
		for _, eniID := range r.ENIs {
			eniPtrs = append(eniPtrs, aws.String(eniID))
		}
		result, err := s.VPCService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
			NetworkInterfaceIds: eniPtrs,
		}, r.AccountID)
		if err != nil {
			slog.DebugContext(ctx, "lbRecordToSDK: failed to describe ALB ENIs — private IPs omitted from response",
				"lbArn", r.LoadBalancerArn, "err", err)
		} else {
			for _, eni := range result.NetworkInterfaces {
				if eni.SubnetId != nil && eni.PrivateIpAddress != nil {
					privateIPBySubnet[*eni.SubnetId] = *eni.PrivateIpAddress
				}
			}
		}
	}

	ovnBySubnet := s.ovnVIPsBySubnet(ctx, r)
	for _, az := range r.AvailZones {
		sdkAZ := &elbv2.AvailabilityZone{
			ZoneName: aws.String(az.ZoneName),
			SubnetId: aws.String(az.SubnetId),
		}
		if privateIP, ok := privateIPBySubnet[az.SubnetId]; ok && privateIP != "" {
			sdkAZ.LoadBalancerAddresses = append(sdkAZ.LoadBalancerAddresses, &elbv2.LoadBalancerAddress{
				PrivateIPv4Address: aws.String(privateIP),
			})
		}
		if addr := ovnAddress(ovnBySubnet[az.SubnetId], r.PublicAddresses[az.SubnetId]); addr != nil {
			sdkAZ.LoadBalancerAddresses = append(sdkAZ.LoadBalancerAddresses, addr)
		}
		if az.PublicIP != "" {
			sdkAZ.LoadBalancerAddresses = append(sdkAZ.LoadBalancerAddresses, &elbv2.LoadBalancerAddress{
				IpAddress: aws.String(az.PublicIP),
			})
		}
		lb.AvailabilityZones = append(lb.AvailabilityZones, sdkAZ)
	}

	return lb
}

// ovnVIPsBySubnet returns each mapping of an OVN load balancer, with its
// addresses, from its stored intent. It is empty for any other load balancer
// and while no intent exists.
func (s *ELBv2ServiceImpl) ovnVIPsBySubnet(ctx context.Context, r *LoadBalancerRecord) map[string]networkv1.NLBMapping {
	if r.Realization != RealizationOVN || r.Type != LoadBalancerTypeNetwork || s.store == nil || s.store.intentKV == nil {
		return nil
	}
	entry, err := s.store.intentGet(ctx, r.LoadBalancerID)
	if err != nil {
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.DebugContext(ctx, "lbRecordToSDK: failed to read NLB intent; addresses omitted", "lbArn", r.LoadBalancerArn, "err", err)
		}
		return nil
	}
	intent, err := networkv1.DecodeNLBIntent(entry.Value())
	if err != nil {
		slog.DebugContext(ctx, "lbRecordToSDK: stored NLB intent unreadable; addresses omitted", "lbArn", r.LoadBalancerArn, "err", err)
		return nil
	}
	out := make(map[string]networkv1.NLBMapping, len(intent.Mappings))
	for _, m := range intent.Mappings {
		out[m.SubnetID] = m
	}
	return out
}

// ovnAddress is the one address entry of an OVN mapping, or nil when it has no
// address yet. An Elastic IP shows from the record before the first intent.
func ovnAddress(m networkv1.NLBMapping, pub PublicAddress) *elbv2.LoadBalancerAddress {
	addr := &elbv2.LoadBalancerAddress{}
	if m.PrivateVIP != "" {
		addr.PrivateIPv4Address = aws.String(m.PrivateVIP)
	}
	switch {
	case m.PublicVIP != "":
		addr.IpAddress = aws.String(m.PublicVIP)
	case pub.PublicIP != "":
		addr.IpAddress = aws.String(pub.PublicIP)
	}
	if pub.AllocationID != "" {
		addr.AllocationId = aws.String(pub.AllocationID)
	}
	if addr.PrivateIPv4Address == nil && addr.IpAddress == nil && addr.AllocationId == nil {
		return nil
	}
	return addr
}

// targetGroupLoadBalancers maps each target group ARN to the live load
// balancers whose listener default actions or rules forward to it.
func (s *ELBv2ServiceImpl) targetGroupLoadBalancers(ctx context.Context) (map[string][]string, error) {
	lbs, err := s.store.ListLoadBalancers(ctx)
	if err != nil {
		return nil, err
	}
	liveLB := make(map[string]bool, len(lbs))
	for _, lb := range lbs {
		liveLB[lb.LoadBalancerArn] = true
	}
	listeners, err := s.store.ListListeners(ctx)
	if err != nil {
		return nil, err
	}
	rules, err := s.store.ListRules(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[string][]string)
	seen := make(map[[2]string]bool)
	add := func(tgArn, lbArn string) {
		key := [2]string{tgArn, lbArn}
		if tgArn == "" || seen[key] {
			return
		}
		seen[key] = true
		result[tgArn] = append(result[tgArn], lbArn)
	}

	listenerLB := make(map[string]string, len(listeners))
	for _, l := range listeners {
		if !liveLB[l.LoadBalancerArn] {
			continue
		}
		listenerLB[l.ListenerArn] = l.LoadBalancerArn
		for _, a := range l.DefaultActions {
			add(a.TargetGroupArn, l.LoadBalancerArn)
		}
	}
	for _, r := range rules {
		lbArn, ok := listenerLB[r.ListenerArn]
		if !ok {
			continue
		}
		for _, a := range r.Actions {
			add(a.TargetGroupArn, lbArn)
		}
	}
	return result, nil
}

func (s *ELBv2ServiceImpl) tgRecordToSDK(r *TargetGroupRecord, lbArns []string) *elbv2.TargetGroup {
	tg := &elbv2.TargetGroup{
		TargetGroupArn:             aws.String(r.TargetGroupArn),
		TargetGroupName:            aws.String(r.Name),
		IpAddressType:              aws.String(IPAddressTypeIPv4),
		LoadBalancerArns:           aws.StringSlice(lbArns),
		Protocol:                   aws.String(r.Protocol),
		Port:                       aws.Int64(r.Port),
		VpcId:                      aws.String(r.VpcId),
		TargetType:                 aws.String(r.TargetType),
		HealthCheckEnabled:         aws.Bool(r.HealthCheck.Enabled),
		HealthCheckProtocol:        aws.String(r.HealthCheck.Protocol),
		HealthCheckPort:            aws.String(r.HealthCheck.Port),
		HealthCheckIntervalSeconds: aws.Int64(r.HealthCheck.IntervalSeconds),
		HealthCheckTimeoutSeconds:  aws.Int64(r.HealthCheck.TimeoutSeconds),
		HealthyThresholdCount:      aws.Int64(r.HealthCheck.HealthyThreshold),
		UnhealthyThresholdCount:    aws.Int64(r.HealthCheck.UnhealthyThreshold),
	}

	// AWS omits both keys on TCP target groups, which have no path or matcher.
	if r.HealthCheck.Path != "" {
		tg.HealthCheckPath = aws.String(r.HealthCheck.Path)
	}
	if r.HealthCheck.Matcher != "" {
		tg.Matcher = &elbv2.Matcher{HttpCode: aws.String(r.HealthCheck.Matcher)}
	}

	// Omitted for NLB (TCP/UDP/TLS) target groups, matching AWS, which returns
	// ProtocolVersion only for HTTP/HTTPS target groups.
	if r.ProtocolVersion != "" {
		tg.ProtocolVersion = aws.String(r.ProtocolVersion)
	}

	return tg
}

func (s *ELBv2ServiceImpl) listenerRecordToSDK(r *ListenerRecord) *elbv2.Listener {
	listener := &elbv2.Listener{
		ListenerArn:     aws.String(r.ListenerArn),
		LoadBalancerArn: aws.String(r.LoadBalancerArn),
	}
	// A gateway listener has no protocol and no port.
	if r.Protocol != "" {
		listener.Protocol = aws.String(r.Protocol)
		listener.Port = aws.Int64(r.Port)
	}

	for _, a := range r.DefaultActions {
		listener.DefaultActions = append(listener.DefaultActions, listenerActionToSDK(a))
	}

	if len(r.Certificates) > 0 {
		listener.Certificates = listenerCertsToSDK(r.Certificates)
	}
	if r.SslPolicy != "" {
		listener.SslPolicy = aws.String(r.SslPolicy)
	}

	return listener
}

// listenerActionToSDK converts a stored action to the AWS SDK shape.
// Shared by listeners and rules; preserves all action types for round-trip fidelity.
func listenerActionToSDK(a ListenerAction) *elbv2.Action {
	action := &elbv2.Action{Type: aws.String(a.Type)}
	if a.TargetGroupArn != "" {
		action.TargetGroupArn = aws.String(a.TargetGroupArn)
	}
	if a.FixedResponse != nil {
		fr := &elbv2.FixedResponseActionConfig{
			StatusCode: aws.String(a.FixedResponse.StatusCode),
		}
		if a.FixedResponse.ContentType != "" {
			fr.ContentType = aws.String(a.FixedResponse.ContentType)
		}
		if a.FixedResponse.MessageBody != "" {
			fr.MessageBody = aws.String(a.FixedResponse.MessageBody)
		}
		action.FixedResponseConfig = fr
	}
	if a.Redirect != nil {
		rd := &elbv2.RedirectActionConfig{
			StatusCode: aws.String(a.Redirect.StatusCode),
		}
		if a.Redirect.Protocol != "" {
			rd.Protocol = aws.String(a.Redirect.Protocol)
		}
		if a.Redirect.Host != "" {
			rd.Host = aws.String(a.Redirect.Host)
		}
		if a.Redirect.Port != "" {
			rd.Port = aws.String(a.Redirect.Port)
		}
		if a.Redirect.Path != "" {
			rd.Path = aws.String(a.Redirect.Path)
		}
		if a.Redirect.Query != "" {
			rd.Query = aws.String(a.Redirect.Query)
		}
		action.RedirectConfig = rd
	}
	return action
}
