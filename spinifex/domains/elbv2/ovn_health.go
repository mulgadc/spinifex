package elbv2

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
)

// nlbHealthToken names the health source reservation of one load balancer in
// one subnet. It differs from the address token of the mapping.
func nlbHealthToken(lbID, subnetID string) string {
	return lbID + "/" + subnetID + "/health"
}

// healthEndpoint is one address and port that a health check probes in a VPC.
type healthEndpoint struct {
	vpcID string
	ip    string
	port  int
}

// healthUse is one use of an endpoint: the load balancer and the check settings.
// Two uses of an endpoint with equal values are not a conflict.
type healthUse struct {
	lbID      string
	interval  int64
	limit     int64
	healthy   int64
	unhealthy int64
}

// healthConflicts is the set of endpoints that more than one distinct use
// checks. OVN keeps one check for each endpoint, so such an endpoint goes to
// the prober.
type healthConflicts map[healthEndpoint]bool

// nlbHealthInputs holds what the compile needs beyond the records of one load
// balancer. A zero value sends every target to the prober.
type nlbHealthInputs struct {
	conflicts healthConflicts
	// egress holds the outbound rules of the security groups of the load balancer.
	egress []ec2vpc.SGRule
}

// healthCandidate is one target of one target group at its health check port,
// before the choice between OVN and the prober.
type healthCandidate struct {
	target   networkv1.NLBHealthTarget
	tcp      bool
	settings healthUse
}

// healthPort resolves the health check port of a target. ok is false when the
// configured port is not a port number.
func healthPort(tg *TargetGroupRecord, t Target) (int, bool) {
	hc := tg.HealthCheck
	if hc.Port == "" || hc.Port == "traffic-port" {
		port := t.Port
		if port == 0 {
			port = tg.Port
		}
		return int(port), port > 0 && port <= 65535
	}
	n, err := strconv.Atoi(hc.Port)
	return n, err == nil && n > 0 && n <= 65535
}

// healthCandidates lists the targets of the target groups that a compiled
// listener uses, one for each group and target. It skips the targets that the
// backends skip. It does not depend on the zone of the target.
func healthCandidates(listeners []*ListenerRecord, tgs map[string]*TargetGroupRecord, subnets []nlbSubnet) []healthCandidate {
	type sub struct {
		id     string
		prefix netip.Prefix
	}
	var subs []sub
	for _, sn := range subnets {
		if p, err := netip.ParsePrefix(sn.CIDR); err == nil {
			subs = append(subs, sub{id: sn.ID, prefix: p})
		}
	}
	var out []healthCandidate
	seen := map[string]bool{}
	for _, l := range listeners {
		tg := tgs[listenerTargetGroupArn(l)]
		if len(nlbProtocols(l.Protocol)) == 0 || tg == nil || seen[tg.TargetGroupID] {
			continue
		}
		seen[tg.TargetGroupID] = true
		hc := tg.HealthCheck
		tcp := hc.Enabled && strings.EqualFold(hc.Protocol, "TCP")
		for _, t := range tg.Targets {
			ip, err := netip.ParseAddr(t.PrivateIP)
			if t.HealthState == TargetHealthDraining || t.PrivateIP == "" || err != nil {
				continue
			}
			port, ok := healthPort(tg, t)
			c := healthCandidate{
				target: networkv1.NLBHealthTarget{TargetGroupID: tg.TargetGroupID, IP: ip.String(), Port: port, Prober: true},
				tcp:    tcp && ok,
				settings: healthUse{
					interval: hc.IntervalSeconds, limit: hc.TimeoutSeconds,
					healthy: hc.HealthyThreshold, unhealthy: hc.UnhealthyThreshold,
				},
			}
			if !ok {
				c.target.Port = 0
			}
			if i := slices.IndexFunc(subs, func(s sub) bool { return s.prefix.Contains(ip) }); i >= 0 {
				c.target.SubnetID = subs[i].id
			}
			out = append(out, c)
		}
	}
	return out
}

// compileHealthTargets decides, for each candidate, whether OVN or the prober
// checks it. A target is native only when the check is TCP, the target is in
// the VPC, no other use shares its endpoint, and the egress rules allow it.
func compileHealthTargets(lb *LoadBalancerRecord, cands []healthCandidate, in nlbHealthInputs) []networkv1.NLBHealthTarget {
	var out []networkv1.NLBHealthTarget
	hasGroups := len(lbENIGroups(lb)) > 0
	for _, c := range cands {
		t := c.target
		ep := healthEndpoint{vpcID: lb.VpcId, ip: t.IP, port: t.Port}
		native := c.tcp && t.SubnetID != "" && !in.conflicts[ep] &&
			(!hasGroups || egressAllows(in.egress, t.IP, t.Port))
		t.Prober = !native
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b networkv1.NLBHealthTarget) int {
		return cmp.Or(cmp.Compare(a.TargetGroupID, b.TargetGroupID), cmp.Compare(a.IP, b.IP), cmp.Compare(a.Port, b.Port))
	})
	return slices.Compact(out)
}

// egressAllows reports whether an outbound rule admits TCP to ip at port. A
// rule whose destination is a security group or a prefix list does not count:
// the prober applies the full rule set. IPv6 rules never match.
func egressAllows(rules []ec2vpc.SGRule, ip string, port int) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return false
	}
	for _, r := range rules {
		switch r.IpProtocol {
		case "tcp", "6":
			if int64(port) < r.FromPort || int64(port) > r.ToPort {
				continue
			}
		case "-1":
		default:
			continue
		}
		if r.CidrIp == "" {
			continue
		}
		if p, err := netip.ParsePrefix(r.CidrIp); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}

// buildHealthConflicts indexes the native-candidate uses of every live OVN load
// balancer by endpoint. An error means the index is partial, and the caller
// must not compile with it.
func (r *nlbIntentReconciler) buildHealthConflicts(ctx context.Context, lbIDs []string, listeners []*ListenerRecord, subnetCache map[string]vpcSubnetsResult) (healthConflicts, error) {
	st := r.svc.store
	uses := map[healthEndpoint]map[healthUse]bool{}
	tgCache := map[string]*TargetGroupRecord{}
	for _, id := range lbIDs {
		lb, err := st.GetLoadBalancer(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read load balancer %s: %w", id, err)
		}
		if lb == nil || lb.State == StateDeleting || !isOVNNetworkLB(lb) {
			continue
		}
		var mine []*ListenerRecord
		tgs := map[string]*TargetGroupRecord{}
		for _, l := range listeners {
			if l.LoadBalancerArn != lb.LoadBalancerArn {
				continue
			}
			mine = append(mine, l)
			arn := listenerTargetGroupArn(l)
			if _, seen := tgs[arn]; arn == "" || seen || len(nlbProtocols(l.Protocol)) == 0 {
				continue
			}
			tg, cached := tgCache[arn]
			if !cached {
				if tg, err = st.GetTargetGroupByArn(ctx, arn); err != nil {
					return nil, fmt.Errorf("read target group %s: %w", arn, err)
				}
				tgCache[arn] = tg
			}
			tgs[arn] = tg
		}
		subnets, err := r.vpcSubnetList(ctx, lb.AccountID, lb.VpcId, subnetCache)
		if err != nil {
			return nil, err
		}
		for _, c := range healthCandidates(mine, tgs, subnets) {
			if !c.tcp || c.target.SubnetID == "" {
				continue
			}
			ep := healthEndpoint{vpcID: lb.VpcId, ip: c.target.IP, port: c.target.Port}
			use := c.settings
			use.lbID = lb.LoadBalancerID
			if uses[ep] == nil {
				uses[ep] = map[healthUse]bool{}
			}
			uses[ep][use] = true
		}
	}
	conflicts := healthConflicts{}
	for ep, set := range uses {
		if len(set) > 1 {
			conflicts[ep] = true
		}
	}
	return conflicts, nil
}

// egressRules reads the outbound rules of the security groups. When any group
// fails, the caller keeps the stored intent.
func (r *nlbIntentReconciler) egressRules(ctx context.Context, accountID string, sgIDs []string) ([]ec2vpc.SGRule, error) {
	if r.rules == nil {
		return nil, nil
	}
	var out []ec2vpc.SGRule
	for _, id := range sgIDs {
		stored, err := r.rules.SecurityGroupEgressRules(ctx, accountID, id)
		if err != nil {
			return nil, fmt.Errorf("read egress rules of %s: %w", id, err)
		}
		out = append(out, stored...)
	}
	return out, nil
}

// reserveHealthSources gives the load balancer one health source address in
// each subnet that holds a native target. A subnet that later holds none keeps
// its address until delete. When any subnet fails, the caller keeps the stored
// intent.
func (r *nlbIntentReconciler) reserveHealthSources(ctx context.Context, intent *networkv1.NLBIntent, subnets []nlbSubnet) error {
	if r.vips == nil {
		return nil
	}
	var wanted []string
	for _, t := range intent.HealthTargets {
		if !t.Prober && !slices.Contains(wanted, t.SubnetID) {
			wanted = append(wanted, t.SubnetID)
		}
	}
	slices.Sort(wanted)
	for _, id := range wanted {
		cidr, ok := subnetCIDR(subnets, id)
		if !ok {
			return fmt.Errorf("subnet %s of a target is not in VPC %s", id, intent.VpcID)
		}
		ip, err := r.vips.ReserveHealthSource(ctx, id, cidr, nlbHealthToken(intent.LoadBalancerID, id))
		if err != nil {
			return fmt.Errorf("reserve health source in %s: %w", id, err)
		}
		intent.HealthSources = append(intent.HealthSources, networkv1.NLBHealthSource{SubnetID: id, IP: ip})
	}
	return nil
}

// releaseHealthSources frees the health source of the load balancer in every
// subnet of its VPC, then looks again. It returns true when one is still held.
// A reservation that never reached a stored intent is freed too.
func (r *nlbIntentReconciler) releaseHealthSources(ctx context.Context, lb *LoadBalancerRecord, subnets []nlbSubnet) (bool, error) {
	for _, sn := range subnets {
		token := nlbHealthToken(lb.LoadBalancerID, sn.ID)
		ip, err := r.vips.LookupHealthSource(ctx, sn.ID, sn.CIDR, token)
		if err != nil {
			return false, fmt.Errorf("look up health source in %s: %w", sn.ID, err)
		}
		if ip == "" {
			continue
		}
		if err := r.vips.ReleaseHealthSource(ctx, sn.ID, ip, token); err != nil {
			return false, fmt.Errorf("release health source in %s: %w", sn.ID, err)
		}
		slog.InfoContext(ctx, "ELBv2 NLB health source released", "lbId", lb.LoadBalancerID, "subnet", sn.ID)
	}
	for _, sn := range subnets {
		ip, err := r.vips.LookupHealthSource(ctx, sn.ID, sn.CIDR, nlbHealthToken(lb.LoadBalancerID, sn.ID))
		if err != nil {
			return false, fmt.Errorf("look up health source in %s: %w", sn.ID, err)
		}
		if ip != "" {
			return true, nil
		}
	}
	return false, nil
}
