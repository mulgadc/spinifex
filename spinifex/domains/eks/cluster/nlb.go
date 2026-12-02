package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
)

// nlbProvisioner is the narrow ELBv2 surface needed by cluster NLB helpers.
type nlbProvisioner interface {
	CreateLoadBalancer(ctx context.Context, input *elbv2.CreateLoadBalancerInput, accountID string) (*elbv2.CreateLoadBalancerOutput, error)
	CreateLoadBalancerSync(input *elbv2.CreateLoadBalancerInput, accountID string) (*elbv2.CreateLoadBalancerOutput, error)
	// CreateClusterNLBSync is CreateLoadBalancerSync plus cross-account ENIs threaded
	// onto the LB VM at launch (the customer-VPC Set A private-endpoint NIC).
	CreateClusterNLBSync(input *elbv2.CreateLoadBalancerInput, accountID string, crossAccountENIs []systeminstance.ExtraENIInput) (*elbv2.CreateLoadBalancerOutput, error)
	DescribeLoadBalancers(ctx context.Context, input *elbv2.DescribeLoadBalancersInput, accountID string) (*elbv2.DescribeLoadBalancersOutput, error)
	DeleteLoadBalancer(ctx context.Context, input *elbv2.DeleteLoadBalancerInput, accountID string) (*elbv2.DeleteLoadBalancerOutput, error)
	DescribeTags(ctx context.Context, input *elbv2.DescribeTagsInput, accountID string) (*elbv2.DescribeTagsOutput, error)

	CreateTargetGroup(ctx context.Context, input *elbv2.CreateTargetGroupInput, accountID string) (*elbv2.CreateTargetGroupOutput, error)
	DescribeTargetGroups(ctx context.Context, input *elbv2.DescribeTargetGroupsInput, accountID string) (*elbv2.DescribeTargetGroupsOutput, error)
	DeleteTargetGroup(ctx context.Context, input *elbv2.DeleteTargetGroupInput, accountID string) (*elbv2.DeleteTargetGroupOutput, error)

	CreateListener(ctx context.Context, input *elbv2.CreateListenerInput, accountID string) (*elbv2.CreateListenerOutput, error)
	DescribeListeners(ctx context.Context, input *elbv2.DescribeListenersInput, accountID string) (*elbv2.DescribeListenersOutput, error)

	RegisterTargets(ctx context.Context, input *elbv2.RegisterTargetsInput, accountID string) (*elbv2.RegisterTargetsOutput, error)
	DeregisterTargets(ctx context.Context, input *elbv2.DeregisterTargetsInput, accountID string) (*elbv2.DeregisterTargetsOutput, error)

	SetLoadBalancerIngressCIDRs(lbArn string, cidrs []string, accountID string) error
}

// maxELBv2NameLen is the AWS limit on LB/TG names (alphanumeric + hyphens).
const maxELBv2NameLen = 32

// k3sAPIServerPort is the K3s apiserver port; NLB target group forwards here.
const k3sAPIServerPort int64 = 6443

// clusterNLBListenPort is the customer-facing port the cluster NLB exposes.
// kubectl + the AWS SDK both expect TLS on 443.
const clusterNLBListenPort int64 = 443

// lbcClusterOwnershipTagKey is the AWS-standard ownership tag the in-cluster AWS
// LoadBalancer Controller stamps on every ALB and SG it provisions. Spinifex
// passes it through verbatim, so it reliably discriminates LBC-orphaned
// resources from spinifex-owned ones (which use spinifex:eks-cluster).
const lbcClusterOwnershipTagKey = "elbv2.k8s.aws/cluster"

// konnectivityAgentPort is the konnectivity-server agent listen port. The NLB
// fronts it so worker konnectivity-agents reach the 3 CP konnectivity-servers
// through one VIP; server-count fan-out gives each apiserver a tunnel to every
// agent (HA apiserver->pod/kubelet/webhook egress, EKS-parity).
const konnectivityAgentPort int64 = 8132

// webhookReadyPort is the plain-HTTP port on which the control-plane VM's token
// webhook serves only /readyz, so the NLB can tell whether the VM can authenticate.
const webhookReadyPort int64 = 8444

// Health check of the apiserver target group: the control-plane token webhook's
// /readyz, which also requires the local apiserver, so a CP that cannot
// authenticate leaves rotation. Timeout stays below the interval.
const (
	cpHealthCheckPath      = "/readyz"
	cpHealthCheckInterval  = 5
	cpHealthCheckTimeout   = 3
	cpHealthCheckThreshold = 2
)

// cpReadinessHealthCheck applies the readiness health check to a TG create.
func cpReadinessHealthCheck(in *elbv2.CreateTargetGroupInput) {
	in.HealthCheckProtocol = aws.String(elbv2.ProtocolEnumHttp)
	in.HealthCheckPort = aws.String(strconv.FormatInt(webhookReadyPort, 10))
	in.HealthCheckPath = aws.String(cpHealthCheckPath)
	in.HealthCheckIntervalSeconds = aws.Int64(cpHealthCheckInterval)
	in.HealthCheckTimeoutSeconds = aws.Int64(cpHealthCheckTimeout)
	in.HealthyThresholdCount = aws.Int64(cpHealthCheckThreshold)
	in.UnhealthyThresholdCount = aws.Int64(cpHealthCheckThreshold)
}

// ClusterNLB is the NLB resource tuple produced by EnsureClusterNLB; ARNs are persisted to ClusterMeta.
type ClusterNLB struct {
	LoadBalancerArn string
	TargetGroupArn  string
	// KonnTargetGroupArn is the konnectivity-server target group (:8132 → 3 CP
	// servers). Empty until the konnectivity listener is provisioned.
	KonnTargetGroupArn string
	ListenerArn        string
	DNSName            string
	// FrontendIP is the public IP (internet-facing) or VPC IP (internal) of the NLB front-end.
	// Used as the kubeconfig endpoint host and apiserver cert SAN; empty if not yet provisioned.
	FrontendIP string
}

// ClusterNLBName returns the NLB name for a cluster. The name carries a hash of
// the owner account and cluster name, so same-name clusters in different
// accounts never share it, and stays within the ELBv2 32-char limit.
func ClusterNLBName(ownerAccountID, clusterName string) string {
	return safeELBv2Name("eks-", ownerAccountID, clusterName, "")
}

// ClusterTargetGroupName returns the control-plane target-group name for a
// cluster, qualified by the owner account like ClusterNLBName.
func ClusterTargetGroupName(ownerAccountID, clusterName string) string {
	return safeELBv2Name("eks-", ownerAccountID, clusterName, "-cp")
}

// ClusterKonnTargetGroupName returns the konnectivity target-group name for a
// cluster (:8132 → 3 CP servers), qualified by the owner account.
func ClusterKonnTargetGroupName(ownerAccountID, clusterName string) string {
	return safeELBv2Name("eks-", ownerAccountID, clusterName, "-konn")
}

// safeELBv2Name derives prefix+clusterName+"-"+hash+suffix, where hash is a
// short stable hash of the owner account and the FULL cluster name. clusterName
// is truncated so the result never exceeds the ELBv2 32-char name limit.
func safeELBv2Name(prefix, ownerAccountID, clusterName, suffix string) string {
	sum := sha256.Sum256([]byte(ownerAccountID + "/" + clusterName))
	hash := hex.EncodeToString(sum[:])[:8]
	// "-" + hash separates the (possibly truncated) name from the hash.
	budget := max(maxELBv2NameLen-len(prefix)-len(suffix)-len(hash)-1, 0)
	truncated := clusterName
	if len(truncated) > budget {
		truncated = truncated[:budget]
	}
	return prefix + truncated + "-" + hash + suffix
}

// EnsureClusterNLB provisions (or returns) the cluster's NLB + target group +
// two TCP listeners (:443 and :6443), both forwarding to the CP target group.
// :443 serves kubectl/SDK; :6443 serves the in-cluster `kubernetes` Service
// Endpoints path (worker pods reach PrivateEndpointIP:6443). Idempotent on
// (ownerAccountID, clusterName): existing resources are reused so DeleteCluster
// failure-retry and reconciler crash-recovery both converge without duplicate
// creates. accountID owns the ELBv2 resources; ownerAccountID owns the cluster.
// A resource found by name is reused only when its tags name this cluster and
// owner account, so a cluster never adopts another cluster's NLB or TG.
//
// The K3s server VM ENI IP is NOT registered here — Stage 4
// (k3s_server_vm.go) calls RegisterClusterTarget once the VM has its ENI IP.
//
// internetFacing selects the NLB scheme: true ⇒ internet-facing (external-pool
// front-end IP, LAN-reachable, for a public cluster endpoint); false ⇒ internal
// (VPC-only). The LB is created synchronously (CreateLoadBalancerSync), so its
// reachable FrontendIP is known on return and used as the endpoint host + cert
// SAN. A cluster whose NLB yields no front-end IP has no usable apiserver
// endpoint, so EnsureClusterNLB fails loud with ErrClusterNLBFrontendIPUnavailable
// rather than ship the unresolvable DNS-name fallback.
//
// publicAccessCidrs narrows who may reach an internet-facing front-end below the
// scheme default (0.0.0.0/0). It maps the cluster's publicAccessCidrs onto the
// NLB managed-SG ingress; ignored for an internal NLB (its ingress already
// tracks the VPC CIDR) and for the wide-open default, which the LB carries out
// of the box.
func EnsureClusterNLB(ctx context.Context, nlbp nlbProvisioner, accountID, ownerAccountID, clusterName string, subnetIDs []string, internetFacing bool, publicAccessCidrs []string, crossAccountENIs []systeminstance.ExtraENIInput) (*ClusterNLB, error) {
	if clusterName == "" {
		return nil, errors.New("eks: EnsureClusterNLB empty cluster name")
	}
	if ownerAccountID == "" {
		return nil, errors.New("eks: EnsureClusterNLB empty owner account")
	}
	if len(subnetIDs) == 0 {
		return nil, errors.New("eks: EnsureClusterNLB empty subnet list")
	}
	lbName := ClusterNLBName(ownerAccountID, clusterName)
	tgName := ClusterTargetGroupName(ownerAccountID, clusterName)
	konnTGName := ClusterKonnTargetGroupName(ownerAccountID, clusterName)
	for _, n := range []string{lbName, tgName, konnTGName} {
		if len(n) > maxELBv2NameLen {
			return nil, fmt.Errorf("eks: ELBv2 name %q exceeds %d chars (cluster name too long)", n, maxELBv2NameLen)
		}
	}

	out := &ClusterNLB{}

	if err := ensureClusterLB(ctx, nlbp, accountID, ownerAccountID, clusterName, lbName, subnetIDs, internetFacing, crossAccountENIs, out); err != nil {
		return nil, err
	}
	var err error
	if out.TargetGroupArn, err = ensureClusterTG(ctx, nlbp, accountID, ownerAccountID, clusterName, tgName, k3sAPIServerPort, cpReadinessHealthCheck); err != nil {
		return nil, err
	}
	if out.ListenerArn, err = ensureClusterListener(ctx, nlbp, accountID, lbName, out.LoadBalancerArn, out.TargetGroupArn, clusterNLBListenPort); err != nil {
		return nil, err
	}
	// Second listener :6443 → same CP target group. The apiserver advertises itself
	// on :6443 in the in-cluster `kubernetes` Endpoints; worker pods reach it only if
	// the NLB serves :6443. Arn not persisted — teardown cascades via DeleteLoadBalancer.
	if _, err = ensureClusterListener(ctx, nlbp, accountID, lbName, out.LoadBalancerArn, out.TargetGroupArn, k3sAPIServerPort); err != nil {
		return nil, err
	}
	// Konnectivity TG + listener :8132 → the 3 CP konnectivity-servers. Worker
	// konnectivity-agents dial this VIP; server-count fan-out reaches all 3 servers.
	if out.KonnTargetGroupArn, err = ensureClusterTG(ctx, nlbp, accountID, ownerAccountID, clusterName, konnTGName, konnectivityAgentPort, nil); err != nil {
		return nil, err
	}
	if _, err = ensureClusterListener(ctx, nlbp, accountID, lbName, out.LoadBalancerArn, out.KonnTargetGroupArn, konnectivityAgentPort); err != nil {
		return nil, err
	}
	if internetFacing && narrowsPublicAccess(publicAccessCidrs) {
		if err := nlbp.SetLoadBalancerIngressCIDRs(out.LoadBalancerArn, publicAccessCidrs, accountID); err != nil {
			return nil, fmt.Errorf("eks: set NLB ingress CIDRs for %s: %w", lbName, err)
		}
	}
	// FrontendIP is set synchronously by ensureClusterLB. An empty value means the
	// backing LB never got a reachable address (e.g. no external IP pool), which
	// would leave the apiserver cert SANed only to the unresolvable DNS name —
	// fail the launch loud instead.
	if out.FrontendIP == "" {
		return nil, fmt.Errorf("eks: NLB %s: %w", lbName, ErrClusterNLBFrontendIPUnavailable)
	}
	return out, nil
}

// ErrClusterNLBFrontendIPUnavailable is returned by EnsureClusterNLB when the
// cluster's NLB came up without a reachable front-end IP, so no usable apiserver
// endpoint (with a matching cert SAN) can be published.
var ErrClusterNLBFrontendIPUnavailable = errors.New("eks: cluster NLB has no reachable front-end IP")

// narrowsPublicAccess reports whether publicAccessCidrs restrict the front-end
// below the wide-open default an internet-facing NLB already carries. Empty (no
// override) or the lone 0.0.0.0/0 default are no-ops and skip the extra ELBv2
// round-trip.
func narrowsPublicAccess(cidrs []string) bool {
	if len(cidrs) == 0 {
		return false
	}
	if len(cidrs) == 1 && cidrs[0] == defaultPublicAccessCidr {
		return false
	}
	return true
}

// frontendIPFromLB returns the public IpAddress (internet-facing) or PrivateIPv4Address (internal)
// from the described LB; first non-empty match across AZs.
func frontendIPFromLB(lb *elbv2.LoadBalancer, internetFacing bool) string {
	for _, az := range lb.AvailabilityZones {
		for _, addr := range az.LoadBalancerAddresses {
			if addr == nil {
				continue
			}
			if internetFacing {
				if ip := aws.StringValue(addr.IpAddress); ip != "" {
					return ip
				}
				continue
			}
			if ip := aws.StringValue(addr.PrivateIPv4Address); ip != "" {
				return ip
			}
		}
	}
	return ""
}

// RegisterClusterTarget attaches one ENI IP to the cluster TG on port.
func RegisterClusterTarget(ctx context.Context, nlbp nlbProvisioner, accountID, tgArn, eniIP string, port int64) error {
	if eniIP == "" {
		return errors.New("eks: RegisterClusterTarget empty ENI IP")
	}
	return RegisterClusterTargets(ctx, nlbp, accountID, tgArn, []string{eniIP}, port)
}

// RegisterClusterTargets attaches all CP ENI IPs to the cluster TG on port. Empty
// IPs are skipped; RegisterTargets deduplicates on (id, port) so re-invocation is
// idempotent.
func RegisterClusterTargets(ctx context.Context, nlbp nlbProvisioner, accountID, tgArn string, eniIPs []string, port int64) error {
	if tgArn == "" {
		return errors.New("eks: RegisterClusterTargets empty TG arn")
	}
	targets := make([]*elbv2.TargetDescription, 0, len(eniIPs))
	for _, ip := range eniIPs {
		if ip == "" {
			continue
		}
		targets = append(targets, &elbv2.TargetDescription{
			Id:   aws.String(ip),
			Port: aws.Int64(port),
		})
	}
	if len(targets) == 0 {
		return errors.New("eks: RegisterClusterTargets no non-empty ENI IPs")
	}
	if _, err := nlbp.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(tgArn),
		Targets:        targets,
	}, accountID); err != nil {
		return fmt.Errorf("register %d targets on TG %s: %w", len(targets), tgArn, err)
	}
	return nil
}

// DeregisterClusterTarget removes an ENI IP from the cluster TG (on port) before VM termination.
func DeregisterClusterTarget(ctx context.Context, nlbp nlbProvisioner, accountID, tgArn, eniIP string, port int64) error {
	if tgArn == "" {
		return errors.New("eks: DeregisterClusterTarget empty TG arn")
	}
	if eniIP == "" {
		return errors.New("eks: DeregisterClusterTarget empty ENI IP")
	}
	if _, err := nlbp.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{
		TargetGroupArn: aws.String(tgArn),
		Targets: []*elbv2.TargetDescription{{
			Id:   aws.String(eniIP),
			Port: aws.Int64(port),
		}},
	}, accountID); err != nil {
		return fmt.Errorf("deregister target %s on TG %s: %w", eniIP, tgArn, err)
	}
	return nil
}

// DeleteClusterNLB tears down the cluster NLB and target groups by the ARNs
// recorded at create, never by name, so it cannot reach another cluster's
// resources. DeleteLoadBalancer cascades listeners. Empty ARNs and missing
// resources are no-ops; the LB error takes precedence if several fail.
func DeleteClusterNLB(ctx context.Context, nlbp nlbProvisioner, accountID string, recorded ClusterNLB) error {
	var lbErr error
	if recorded.LoadBalancerArn != "" {
		if _, err := nlbp.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(recorded.LoadBalancerArn)}, accountID); err != nil {
			slog.WarnContext(ctx, "DeleteClusterNLB: delete NLB failed", "arn", recorded.LoadBalancerArn, "err", err)
			lbErr = fmt.Errorf("delete NLB %s: %w", recorded.LoadBalancerArn, err)
		}
	}
	tgErr := deleteClusterTG(ctx, nlbp, accountID, recorded.TargetGroupArn)
	// The konnectivity TG ARN is empty for clusters created before this topology.
	konnErr := deleteClusterTG(ctx, nlbp, accountID, recorded.KonnTargetGroupArn)
	switch {
	case lbErr != nil:
		return lbErr
	case tgErr != nil:
		return tgErr
	default:
		return konnErr
	}
}

func deleteClusterTG(ctx context.Context, nlbp nlbProvisioner, accountID, tgArn string) error {
	if tgArn == "" {
		return nil
	}
	if _, err := nlbp.DeleteTargetGroup(ctx, &elbv2.DeleteTargetGroupInput{TargetGroupArn: aws.String(tgArn)}, accountID); err != nil {
		slog.WarnContext(ctx, "DeleteClusterNLB: delete TG failed", "arn", tgArn, "err", err)
		return fmt.Errorf("delete TG %s: %w", tgArn, err)
	}
	return nil
}

// checkClusterOwns fails unless the ELBv2 resource at arn carries the cluster
// and owner-account tags of this cluster. It guards reuse of a resource found by
// name, which would otherwise hand one cluster's endpoint to another.
func checkClusterOwns(ctx context.Context, nlbp nlbProvisioner, accountID, arn, ownerAccountID, clusterName string) error {
	out, err := nlbp.DescribeTags(ctx, &elbv2.DescribeTagsInput{ResourceArns: aws.StringSlice([]string{arn})}, accountID)
	if err != nil {
		return fmt.Errorf("describe tags for %s: %w", arn, err)
	}
	got := map[string]string{}
	for _, desc := range out.TagDescriptions {
		if desc == nil {
			continue
		}
		for _, tag := range desc.Tags {
			if tag != nil {
				got[aws.StringValue(tag.Key)] = aws.StringValue(tag.Value)
			}
		}
	}
	if got[clusterEKSClusterTagKey] != clusterName || got[clusterEKSAccountTagKey] != ownerAccountID {
		return fmt.Errorf("%w: %s", ErrClusterNLBOwnedByOther, arn)
	}
	return nil
}

// ErrClusterNLBOwnedByOther is returned by EnsureClusterNLB when an NLB or
// target group with the cluster's derived name belongs to another cluster.
var ErrClusterNLBOwnedByOther = errors.New("eks: ELBv2 resource with the cluster's name is owned by another cluster")

// clusterELBv2Tags are the ownership tags on every cluster NLB and TG.
func clusterELBv2Tags(ownerAccountID, clusterName string) []*elbv2.Tag {
	return []*elbv2.Tag{
		{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByEKS)},
		{Key: aws.String(clusterEKSClusterTagKey), Value: aws.String(clusterName)},
		{Key: aws.String(clusterEKSAccountTagKey), Value: aws.String(ownerAccountID)},
	}
}

func ensureClusterLB(ctx context.Context, nlbp nlbProvisioner, accountID, ownerAccountID, clusterName, lbName string, subnetIDs []string, internetFacing bool, crossAccountENIs []systeminstance.ExtraENIInput, out *ClusterNLB) error {
	if lb, err := lookupLBByName(ctx, nlbp, accountID, lbName); err != nil {
		return err
	} else if lb != nil {
		// Idempotent re-entry: the LB already exists (and, since creation is
		// synchronous, has already been launched), so its address is on the record.
		out.LoadBalancerArn = aws.StringValue(lb.LoadBalancerArn)
		out.DNSName = aws.StringValue(lb.DNSName)
		out.FrontendIP = frontendIPFromLB(lb, internetFacing)
		if out.LoadBalancerArn == "" || out.DNSName == "" {
			return fmt.Errorf("eks: existing NLB %s missing arn or DNS name", lbName)
		}
		return checkClusterOwns(ctx, nlbp, accountID, out.LoadBalancerArn, ownerAccountID, clusterName)
	}

	scheme := elbv2.LoadBalancerSchemeEnumInternal
	if internetFacing {
		scheme = elbv2.LoadBalancerSchemeEnumInternetFacing
	}
	// Synchronous create: the cluster launch runs off the gateway responder, so it
	// awaits the data-plane launch and gets back an LB carrying its front-end IP —
	// which must be baked into the apiserver cert SAN before the control-plane VM
	// boots (the async CreateLoadBalancer would return before the IP is allocated).
	// Cross-account ENIs (the Set A private-endpoint NIC) are threaded onto the LB
	// VM at launch, so the create must carry them when present.
	in := &elbv2.CreateLoadBalancerInput{
		Name:    aws.String(lbName),
		Type:    aws.String(elbv2.LoadBalancerTypeEnumNetwork),
		Scheme:  aws.String(scheme),
		Subnets: aws.StringSlice(subnetIDs),
		Tags:    clusterELBv2Tags(ownerAccountID, clusterName),
	}
	var created *elbv2.CreateLoadBalancerOutput
	var err error
	if len(crossAccountENIs) > 0 {
		created, err = nlbp.CreateClusterNLBSync(in, accountID, crossAccountENIs)
	} else {
		created, err = nlbp.CreateLoadBalancerSync(in, accountID)
	}
	if err != nil {
		return fmt.Errorf("create NLB %s: %w", lbName, err)
	}
	if created == nil || len(created.LoadBalancers) == 0 || created.LoadBalancers[0] == nil {
		return fmt.Errorf("eks: CreateLoadBalancer returned no LB for %s", lbName)
	}
	lb := created.LoadBalancers[0]
	out.LoadBalancerArn = aws.StringValue(lb.LoadBalancerArn)
	out.DNSName = aws.StringValue(lb.DNSName)
	out.FrontendIP = frontendIPFromLB(lb, internetFacing)
	if out.LoadBalancerArn == "" || out.DNSName == "" {
		return fmt.Errorf("eks: CreateLoadBalancer returned empty arn or DNS name for %s", lbName)
	}
	return nil
}

// ensureClusterTG creates (or reuses) a TCP target group of the given name
// forwarding to port, returning its ARN. Idempotent on name; a reused group must
// carry this cluster's ownership tags. configure, if set,
// adjusts the create input; an existing group is returned as is, unmodified.
func ensureClusterTG(ctx context.Context, nlbp nlbProvisioner, accountID, ownerAccountID, clusterName, tgName string, port int64, configure func(*elbv2.CreateTargetGroupInput)) (string, error) {
	if tg, err := lookupTGByName(ctx, nlbp, accountID, tgName); err != nil {
		return "", err
	} else if tg != nil {
		arn := aws.StringValue(tg.TargetGroupArn)
		if arn == "" {
			return "", fmt.Errorf("eks: existing TG %s missing arn", tgName)
		}
		if err := checkClusterOwns(ctx, nlbp, accountID, arn, ownerAccountID, clusterName); err != nil {
			return "", err
		}
		return arn, nil
	}

	in := &elbv2.CreateTargetGroupInput{
		Name:       aws.String(tgName),
		Protocol:   aws.String(elbv2.ProtocolEnumTcp),
		Port:       aws.Int64(port),
		TargetType: aws.String(elbv2.TargetTypeEnumIp),
		Tags:       clusterELBv2Tags(ownerAccountID, clusterName),
	}
	if configure != nil {
		configure(in)
	}
	created, err := nlbp.CreateTargetGroup(ctx, in, accountID)
	if err != nil {
		return "", fmt.Errorf("create TG %s: %w", tgName, err)
	}
	if created == nil || len(created.TargetGroups) == 0 || created.TargetGroups[0] == nil {
		return "", fmt.Errorf("eks: CreateTargetGroup returned no TG for %s", tgName)
	}
	arn := aws.StringValue(created.TargetGroups[0].TargetGroupArn)
	if arn == "" {
		return "", fmt.Errorf("eks: CreateTargetGroup returned empty arn for %s", tgName)
	}
	return arn, nil
}

// ensureClusterListener creates (or reuses) one TCP listener on the LB at the
// given port forwarding to tgArn, returning its ARN. Idempotent: an existing
// listener on the port is reused.
func ensureClusterListener(ctx context.Context, nlbp nlbProvisioner, accountID, lbName, lbArn, tgArn string, port int64) (string, error) {
	if l, err := lookupListenerByPort(ctx, nlbp, accountID, lbArn, port); err != nil {
		return "", err
	} else if l != nil {
		arn := aws.StringValue(l.ListenerArn)
		if arn == "" {
			return "", fmt.Errorf("eks: existing listener for %s:%d missing arn", lbName, port)
		}
		return arn, nil
	}

	created, err := nlbp.CreateListener(ctx, &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(elbv2.ProtocolEnumTcp),
		Port:            aws.Int64(port),
		DefaultActions: []*elbv2.Action{{
			Type:           aws.String(elbv2.ActionTypeEnumForward),
			TargetGroupArn: aws.String(tgArn),
		}},
	}, accountID)
	if err != nil {
		return "", fmt.Errorf("create listener %s:%d: %w", lbName, port, err)
	}
	if created == nil || len(created.Listeners) == 0 || created.Listeners[0] == nil {
		return "", fmt.Errorf("eks: CreateListener returned no listener for %s:%d", lbName, port)
	}
	arn := aws.StringValue(created.Listeners[0].ListenerArn)
	if arn == "" {
		return "", fmt.Errorf("eks: CreateListener returned empty arn for %s:%d", lbName, port)
	}
	return arn, nil
}

func lookupLBByName(ctx context.Context, nlbp nlbProvisioner, accountID, name string) (*elbv2.LoadBalancer, error) {
	out, err := nlbp.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{
		Names: aws.StringSlice([]string{name}),
	}, accountID)
	if err != nil {
		if strings.Contains(err.Error(), awserrors.ErrorELBv2LoadBalancerNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("describe NLB %s: %w", name, err)
	}
	for _, lb := range out.LoadBalancers {
		if lb != nil {
			return lb, nil
		}
	}
	return nil, nil
}

func lookupTGByName(ctx context.Context, nlbp nlbProvisioner, accountID, name string) (*elbv2.TargetGroup, error) {
	out, err := nlbp.DescribeTargetGroups(ctx, &elbv2.DescribeTargetGroupsInput{
		Names: aws.StringSlice([]string{name}),
	}, accountID)
	if err != nil {
		if strings.Contains(err.Error(), awserrors.ErrorELBv2TargetGroupNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("describe TG %s: %w", name, err)
	}
	for _, tg := range out.TargetGroups {
		if tg != nil {
			return tg, nil
		}
	}
	return nil, nil
}

// ReapLBCLoadBalancers deletes ALBs the in-cluster AWS LoadBalancer Controller
// provisioned in the customer VPC (k8s-toc-*) but spinifex never tracked, so the
// cluster's own teardown would otherwise leave them pinning the VPC undeletable
// on DependencyViolation. Match is by AWS-standard ownership tag scoped to this
// cluster + VPC; the cluster's own NLB is already torn down before this runs, so
// it is not re-matched. A raced-away LB (NotFound) is skipped. Errors are joined
// so a failed reap keeps the cluster in DELETING for a retry rather than
// completing with a leaked ALB.
func ReapLBCLoadBalancers(ctx context.Context, nlbp nlbProvisioner, accountID, clusterName, vpcID string) error {
	if clusterName == "" || vpcID == "" {
		return nil
	}
	out, err := nlbp.DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{}, accountID)
	if err != nil {
		return fmt.Errorf("describe LBs for LBC reap: %w", err)
	}
	var errs []error
	for _, lb := range out.LoadBalancers {
		if lb == nil || lb.LoadBalancerArn == nil || aws.StringValue(lb.VpcId) != vpcID {
			continue
		}
		arn := aws.StringValue(lb.LoadBalancerArn)
		owned, ownErr := lbOwnedByCluster(ctx, nlbp, accountID, arn, clusterName)
		if ownErr != nil {
			errs = append(errs, ownErr)
			continue
		}
		if !owned {
			continue
		}
		if _, err := nlbp.DeleteLoadBalancer(ctx, &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: lb.LoadBalancerArn}, accountID); err != nil && !awserrors.IsNotFound(err) {
			slog.WarnContext(ctx, "ReapLBCLoadBalancers: delete LBC ALB failed", "arn", arn, "err", err)
			errs = append(errs, fmt.Errorf("delete LBC ALB %s: %w", arn, err))
			continue
		}
		slog.InfoContext(ctx, "ReapLBCLoadBalancers: reaped orphan LBC ALB", "arn", arn, "cluster", clusterName)
	}
	return errors.Join(errs...)
}

// lbOwnedByCluster reports whether the LB carries the LBC ownership tag for this
// cluster. A NotFound (raced-away LB) is treated as not-owned so the reap skips it.
func lbOwnedByCluster(ctx context.Context, nlbp nlbProvisioner, accountID, arn, clusterName string) (bool, error) {
	out, err := nlbp.DescribeTags(ctx, &elbv2.DescribeTagsInput{ResourceArns: aws.StringSlice([]string{arn})}, accountID)
	if err != nil {
		if awserrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("describe tags for %s: %w", arn, err)
	}
	for _, desc := range out.TagDescriptions {
		if desc == nil {
			continue
		}
		for _, tag := range desc.Tags {
			if tag != nil && aws.StringValue(tag.Key) == lbcClusterOwnershipTagKey && aws.StringValue(tag.Value) == clusterName {
				return true, nil
			}
		}
	}
	return false, nil
}

func lookupListenerByPort(ctx context.Context, nlbp nlbProvisioner, accountID, lbArn string, port int64) (*elbv2.Listener, error) {
	if lbArn == "" {
		return nil, errors.New("eks: lookupListenerByPort empty LB arn")
	}
	out, err := nlbp.DescribeListeners(ctx, &elbv2.DescribeListenersInput{
		LoadBalancerArn: aws.String(lbArn),
	}, accountID)
	if err != nil {
		return nil, fmt.Errorf("describe listeners on %s: %w", lbArn, err)
	}
	for _, l := range out.Listeners {
		if l == nil || l.Port == nil {
			continue
		}
		if *l.Port == port {
			return l, nil
		}
	}
	return nil, nil
}
