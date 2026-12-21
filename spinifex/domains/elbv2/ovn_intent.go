package elbv2

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// RealizationOVN names a network load balancer whose data path is OVN load
	// balancer rows, not a VM.
	RealizationOVN = "ovn"

	// AttrCrossZone is the cross-zone attribute of a load balancer and of a
	// target group.
	AttrCrossZone = "load_balancing.cross_zone.enabled"

	// crossZoneUseLB is the target group value that defers to the load balancer.
	crossZoneUseLB = "use_load_balancer_configuration"

	// targetAZAll is the zone AWS gives a target outside the VPC. Such a target
	// is served in every zone.
	targetAZAll = "all"

	nlbIntentHistory      = 10
	nlbHealthHistory      = 1
	nlbIntentPassInterval = 30 * time.Second
)

// nlbSubnetLister lists the subnets of one VPC. A failure is an error, never a
// short list.
type nlbSubnetLister interface {
	ListVPCSubnets(ctx context.Context, accountID, vpcID string) ([]*ec2vpc.SubnetRecord, error)
}

var _ nlbSubnetLister = (*ec2vpc.VPCServiceImpl)(nil)

// vipReserver reserves the private address of one load balancer mapping. A
// repeated call with the same token returns the same address.
type vipReserver interface {
	ReserveVIP(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
}

var _ vipReserver = (*ec2vpc.VPCServiceImpl)(nil)

// nlbRuleReader reads the inbound and outbound rules of one security group. A
// failure is an error, never a short list.
type nlbRuleReader interface {
	SecurityGroupIngressRules(ctx context.Context, accountID, groupID string) ([]ec2vpc.SGRule, error)
	SecurityGroupEgressRules(ctx context.Context, accountID, groupID string) ([]ec2vpc.SGRule, error)
}

var _ nlbRuleReader = (*ec2vpc.VPCServiceImpl)(nil)

// nlbSubnet is the part of a VPC subnet the compile needs.
type nlbSubnet struct {
	ID   string
	CIDR string
	AZ   string
}

// crossZoneEnabled resolves cross-zone load balancing for one target group: a
// "true" or "false" on the group wins, anything else defers to the load balancer.
func crossZoneEnabled(lb *LoadBalancerRecord, tg *TargetGroupRecord) bool {
	if v := tg.Attributes[AttrCrossZone]; v == "true" || v == "false" {
		return v == "true"
	}
	v, ok := lb.Attributes[AttrCrossZone]
	if !ok {
		v = DefaultLoadBalancerAttributes(lb.Type)[AttrCrossZone]
	}
	return v == "true"
}

// targetGroupStickiness returns the stickiness attributes of tg, with the
// protocol defaults for the ones it does not set.
func targetGroupStickiness(tg *TargetGroupRecord) networkv1.NLBStickiness {
	attr := func(key string) string {
		if v, ok := tg.Attributes[key]; ok {
			return v
		}
		return DefaultTargetGroupAttributes(tg.Protocol, tg.TargetType)[key]
	}
	return networkv1.NLBStickiness{Enabled: attr(AttrStickinessEnabled) == "true", Type: attr(AttrStickinessType)}
}

// nlbProtocols returns the intent protocols a listener protocol compiles to.
// Others (TLS, HTTP) have none.
func nlbProtocols(p string) []string {
	switch p {
	case ProtocolTCP:
		return []string{"tcp"}
	case ProtocolUDP:
		return []string{"udp"}
	case ProtocolTCPUDP:
		return []string{"tcp", "udp"}
	}
	return nil
}

// listenerTargetGroupArn is the target group a listener forwards to by default.
func listenerTargetGroupArn(l *ListenerRecord) string {
	for _, a := range l.DefaultActions {
		if a.TargetGroupArn != "" {
			return a.TargetGroupArn
		}
	}
	return ""
}

// defaultNLBHealthMatcher is the success code list of an NLB HTTP or HTTPS
// check when the target group names none.
const defaultNLBHealthMatcher = "200-399"

// nlbHealthMatcher returns the success code list of an HTTP or HTTPS check, and
// "" for any other check.
func nlbHealthMatcher(hc HealthCheckConfig) string {
	if hc.Protocol != ProtocolHTTP && hc.Protocol != ProtocolHTTPS {
		return ""
	}
	return cmp.Or(hc.Matcher, defaultNLBHealthMatcher)
}

// compileNLBIntent builds the intent of one network load balancer. It is pure:
// equal input gives equal output. Generation is left at zero. tgs holds the
// target groups by ARN; a group that is absent contributes nothing. health
// holds the inputs of the choice between OVN and the prober for each target.
func compileNLBIntent(lb *LoadBalancerRecord, listeners []*ListenerRecord, tgs map[string]*TargetGroupRecord, subnets []nlbSubnet, health nlbHealthInputs) (networkv1.NLBIntent, error) {
	type cidrAZ struct {
		prefix netip.Prefix
		az     string
	}
	var zones []cidrAZ
	for _, sn := range subnets {
		p, err := netip.ParsePrefix(sn.CIDR)
		if err != nil {
			return networkv1.NLBIntent{}, fmt.Errorf("subnet %s: bad CIDR %q: %w", sn.ID, sn.CIDR, err)
		}
		zones = append(zones, cidrAZ{prefix: p, az: sn.AZ})
	}
	targetAZ := func(ip netip.Addr) string {
		for _, z := range zones {
			if z.prefix.Contains(ip) {
				return z.az
			}
		}
		return targetAZAll
	}

	sgs := slices.Clone(lbENIGroups(lb))
	slices.Sort(sgs)
	if sgs == nil {
		sgs = []string{}
	}
	out := networkv1.NLBIntent{
		FormatVersion:    networkv1.NLBIntentFormatVersion,
		AccountID:        lb.AccountID,
		VpcID:            lb.VpcId,
		LoadBalancerID:   lb.LoadBalancerID,
		SecurityGroupIDs: sgs,
		InboundRules:     []networkv1.NLBRule{},
		Mappings:         []networkv1.NLBMapping{},
	}

	out.HealthTargets = compileHealthTargets(lb, healthCandidates(listeners, tgs, subnets), health)
	azs := slices.Clone(lb.AvailZones)
	slices.SortFunc(azs, func(a, b AvailZoneInfo) int { return cmp.Compare(a.SubnetId, b.SubnetId) })
	for _, az := range azs {
		m := networkv1.NLBMapping{SubnetID: az.SubnetId, AvailabilityZone: az.ZoneName, Listeners: []networkv1.NLBListener{}}
		for _, l := range listeners {
			protos := nlbProtocols(l.Protocol)
			tg := tgs[listenerTargetGroupArn(l)]
			if len(protos) == 0 || tg == nil {
				continue
			}
			crossZone := crossZoneEnabled(lb, tg)
			type candidate struct {
				ip       netip.Addr
				port     int64
				eligible bool
			}
			var cands []candidate
			var registered []networkv1.NLBBackend
			failOpen := true
			for _, t := range tg.Targets {
				ip, err := netip.ParseAddr(t.PrivateIP)
				if t.PrivateIP == "" || err != nil {
					continue
				}
				if zone := targetAZ(ip); !crossZone && zone != targetAZAll && zone != az.ZoneName {
					continue
				}
				port := t.Port
				if port == 0 {
					port = tg.Port
				}
				// A draining target still answers its open connections.
				registered = append(registered, networkv1.NLBBackend{IP: ip.String(), Port: int(port)})
				if t.HealthState == TargetHealthDraining {
					continue
				}
				healthy := t.HealthState == TargetHealthHealthy
				failOpen = failOpen && !healthy
				cands = append(cands, candidate{ip: ip, port: port, eligible: healthy})
			}
			// The targets this zone serves fail open when none is healthy.
			backends := []networkv1.NLBBackend{}
			for _, c := range cands {
				if failOpen || c.eligible {
					backends = append(backends, networkv1.NLBBackend{IP: c.ip.String(), Port: int(c.port)})
				}
			}
			slices.SortFunc(backends, func(a, b networkv1.NLBBackend) int {
				return cmp.Or(cmp.Compare(a.IP, b.IP), cmp.Compare(a.Port, b.Port))
			})
			backends = slices.Compact(backends)
			slices.SortFunc(registered, func(a, b networkv1.NLBBackend) int {
				return cmp.Or(cmp.Compare(a.IP, b.IP), cmp.Compare(a.Port, b.Port))
			})
			registered = slices.Compact(registered)
			hc := tg.HealthCheck
			sticky := targetGroupStickiness(tg)
			for _, proto := range protos {
				m.Listeners = append(m.Listeners, networkv1.NLBListener{
					Protocol:      proto,
					Port:          int(l.Port),
					TargetGroupID: tg.TargetGroupID,
					Stickiness:    sticky,
					Backends:      slices.Clone(backends),
					Registered:    slices.Clone(registered),
					HealthCheck: networkv1.NLBHealthCheck{
						Enabled: hc.Enabled, Protocol: hc.Protocol, Port: hc.Port, Path: hc.Path, Matcher: nlbHealthMatcher(hc),
						IntervalSeconds: int(hc.IntervalSeconds), TimeoutSeconds: int(hc.TimeoutSeconds),
						HealthyThreshold: int(hc.HealthyThreshold), UnhealthyThreshold: int(hc.UnhealthyThreshold),
					},
				})
			}
		}
		slices.SortFunc(m.Listeners, func(a, b networkv1.NLBListener) int {
			return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Protocol, b.Protocol))
		})
		out.Mappings = append(out.Mappings, m)
	}
	return out, nil
}

// nlbIntentReconciler compiles the intent of every OVN load balancer and
// stores it. Only the data-path leader runs it.
type nlbIntentReconciler struct {
	svc     *ELBv2ServiceImpl
	subnets nlbSubnetLister
	vips    nlbVIPAllocator
	rules   nlbRuleReader
	// confirm returns nil only while this node still holds the leader lease.
	confirm func(ctx context.Context) error
	// noFlushConn is set once the missing NATS connection has been logged.
	noFlushConn bool
	// unflushedDrains holds the pending flush keys already logged as having no flows.
	unflushedDrains map[string]bool
	// putFlush writes a pending flush; nil writes to the KV.
	putFlush func(ctx context.Context, key string, data []byte) error
}

// confirmLease confirms leadership at the stream leader for the current holding.
func confirmLease(lease *kvsync.Lease) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		tok, ok := lease.Current()
		if !ok {
			return errors.New("lease not held")
		}
		return lease.ConfirmHeld(ctx, tok)
	}
}

// startNLBIntentLoop runs the intent pass at each watched change and every
// nlbIntentPassInterval until ctx ends. The caller runs the election on lease.
func (s *ELBv2ServiceImpl) startNLBIntentLoop(ctx context.Context, lease *kvsync.Lease) {
	rec := &nlbIntentReconciler{svc: s, confirm: confirmLease(lease)}
	if s.VPCService != nil {
		rec.subnets = s.VPCService
		rec.vips = s.VPCService
		rec.rules = s.VPCService
	}
	w := newNLBWatcher(s.store, lease.Held)
	go func() {
		ticker := time.NewTicker(nlbIntentPassInterval)
		defer ticker.Stop()
		runNLBIntentLoop(ctx, ticker.C, w, rec.pass)
	}()
}

// pass compiles and stores the intent of each OVN network load balancer. A load
// balancer that fails keeps its stored intent and is tried again next pass.
func (r *nlbIntentReconciler) pass(ctx context.Context) {
	st := r.svc.store
	if st == nil || st.intentKV == nil {
		return
	}
	if err := r.confirm(ctx); err != nil {
		slog.DebugContext(ctx, "ELBv2 NLB intent pass skipped: leadership not confirmed", "err", err)
		return
	}
	lbs, err := st.ListLoadBalancersStrict(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list load balancers", "err", err)
		return
	}
	var ovn []string
	var deleting []*LoadBalancerRecord
	liveArns := map[string]bool{}
	for _, lb := range lbs {
		if !isOVNNetworkLB(lb) {
			continue
		}
		if lb.State == StateDeleting {
			deleting = append(deleting, lb)
		} else {
			ovn = append(ovn, lb.LoadBalancerID)
			liveArns[lb.LoadBalancerArn] = true
		}
	}
	var listeners []*ListenerRecord
	var listenersErr error
	if len(ovn) > 0 {
		listeners, listenersErr = st.ListListeners(ctx)
	}
	var keepLBs map[string]bool
	if listenersErr == nil {
		var keepTGs map[string]bool
		keepLBs, keepTGs = r.recordDrainFlushes(ctx, lbs, listeners)
		r.expireDrained(ctx, keepTGs)
	}
	live := map[string]bool{}
	for _, id := range ovn {
		live[id] = true
	}
	vpcSubnets := map[string]vpcSubnetsResult{}
	for _, lb := range deleting {
		if err := r.reapDeleting(ctx, lb, vpcSubnets); err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB delete not finished", "lbId", lb.LoadBalancerID, "err", err)
		}
	}
	r.sweepOrphanApplied(ctx)
	present := r.sweepDependencyKeys(ctx, lbs)
	if len(ovn) == 0 {
		r.publishFlushes(ctx, live)
		return
	}
	if listenersErr != nil {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list listeners", "err", listenersErr)
		return
	}
	r.backfillListenerKeys(ctx, listeners, liveArns, present)
	conflicts, err := r.buildHealthConflicts(ctx, ovn, listeners, vpcSubnets)
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to index health check endpoints", "err", err)
		return
	}
	for _, id := range ovn {
		if keepLBs[id] {
			continue
		}
		if err := r.reconcileOne(ctx, id, listeners, vpcSubnets, conflicts); err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB intent not written", "lbId", id, "err", err)
		}
	}
	r.publishFlushes(ctx, live)
}

type vpcSubnetsResult struct {
	subnets []nlbSubnet
	err     error
}

// vpcSubnetList lists the subnets of a VPC once per pass.
func (r *nlbIntentReconciler) vpcSubnetList(ctx context.Context, accountID, vpcID string, cache map[string]vpcSubnetsResult) ([]nlbSubnet, error) {
	key := accountID + "/" + vpcID
	if res, ok := cache[key]; ok {
		return res.subnets, res.err
	}
	var res vpcSubnetsResult
	if r.subnets == nil {
		res.err = errors.New("no subnet source")
	} else if recs, err := r.subnets.ListVPCSubnets(ctx, accountID, vpcID); err != nil {
		res.err = fmt.Errorf("list subnets of %s: %w", vpcID, err)
	} else {
		for _, sn := range recs {
			res.subnets = append(res.subnets, nlbSubnet{ID: sn.SubnetId, CIDR: sn.CidrBlock, AZ: sn.AvailabilityZone})
		}
	}
	cache[key] = res
	return res.subnets, res.err
}

func (r *nlbIntentReconciler) reconcileOne(ctx context.Context, lbID string, listeners []*ListenerRecord, cache map[string]vpcSubnetsResult, conflicts healthConflicts) error {
	st := r.svc.store
	lb, err := st.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return fmt.Errorf("read load balancer: %w", err)
	}
	if lb == nil || lb.Realization != RealizationOVN || lb.Type != LoadBalancerTypeNetwork || lb.State == StateDeleting {
		return nil
	}
	var mine []*ListenerRecord
	tgs := map[string]*TargetGroupRecord{}
	for _, l := range listeners {
		if l.LoadBalancerArn != lb.LoadBalancerArn {
			continue
		}
		fresh, err := st.GetListener(ctx, l.ListenerID)
		if err != nil {
			return fmt.Errorf("read listener %s: %w", l.ListenerID, err)
		}
		if fresh == nil || fresh.LoadBalancerArn != lb.LoadBalancerArn {
			continue
		}
		mine = append(mine, fresh)
		arn := listenerTargetGroupArn(fresh)
		if _, seen := tgs[arn]; arn == "" || seen || len(nlbProtocols(fresh.Protocol)) == 0 {
			continue
		}
		tg, err := st.GetTargetGroupByArn(ctx, arn)
		if err != nil {
			return fmt.Errorf("read target group %s: %w", arn, err)
		}
		tgs[arn] = tg
	}
	subnets, err := r.vpcSubnetList(ctx, lb.AccountID, lb.VpcId, cache)
	if err != nil {
		return err
	}
	egress, err := r.egressRules(ctx, lb.AccountID, lbENIGroups(lb))
	if err != nil {
		return err
	}
	inputs := nlbHealthInputs{conflicts: conflicts, egress: egress}
	intent, err := compileNLBIntent(lb, mine, tgs, subnets, inputs)
	if err != nil {
		return err
	}
	changed, err := r.applyTargetHealth(ctx, lb, intent.HealthTargets, tgs)
	if err != nil {
		return err
	}
	if changed {
		if intent, err = compileNLBIntent(lb, mine, tgs, subnets, inputs); err != nil {
			return err
		}
	}
	if err := r.reserveVIPs(ctx, &intent, subnets, lb.RequestedAddresses); err != nil {
		return err
	}
	if err := r.reservePublicVIPs(ctx, lb, &intent); err != nil {
		return err
	}
	if err := r.reserveHealthSources(ctx, &intent, subnets); err != nil {
		return err
	}
	if err := r.reserveProbeSources(ctx, &intent, subnets); err != nil {
		return err
	}
	if intent.InboundRules, err = r.inboundRules(ctx, lb.AccountID, intent.SecurityGroupIDs); err != nil {
		return err
	}
	gen, err := r.store(ctx, intent)
	if err != nil || gen == 0 {
		return err
	}
	if err := r.resolveFlushes(ctx, lb, gen, intent, tgs); err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB pending flushes not resolved", "lbId", lb.LoadBalancerID, "err", err)
	}
	return r.activate(ctx, lb, gen)
}

// reserveVIPs gives each mapping its private address, one per load balancer and
// subnet. A mapping with a requested address takes that one. When any mapping
// fails, the caller keeps the stored intent.
func (r *nlbIntentReconciler) reserveVIPs(ctx context.Context, intent *networkv1.NLBIntent, subnets []nlbSubnet, requested map[string]string) error {
	if r.vips == nil {
		return nil
	}
	for i := range intent.Mappings {
		m := &intent.Mappings[i]
		idx := slices.IndexFunc(subnets, func(sn nlbSubnet) bool { return sn.ID == m.SubnetID })
		if idx < 0 {
			return fmt.Errorf("subnet %s of the load balancer is not in VPC %s", m.SubnetID, intent.VpcID)
		}
		token := nlbVIPToken(intent.LoadBalancerID, m.SubnetID)
		var vip string
		var err error
		if want := requested[m.SubnetID]; want != "" {
			vip, err = r.vips.ReserveVIPAt(ctx, m.SubnetID, subnets[idx].CIDR, token, want)
		} else {
			vip, err = r.vips.ReserveVIP(ctx, m.SubnetID, subnets[idx].CIDR, token)
		}
		if err != nil {
			return fmt.Errorf("reserve address in %s: %w", m.SubnetID, err)
		}
		m.PrivateVIP = vip
	}
	return nil
}

// nlbRuleProtocol maps the protocol of a stored rule to the intent form. It
// returns false for a protocol that cannot admit TCP or UDP traffic.
func nlbRuleProtocol(p string) (string, bool) {
	switch p {
	case "tcp", "6":
		return "tcp", true
	case "udp", "17":
		return "udp", true
	case "-1":
		return "-1", true
	case "icmp", "1":
		return "icmp", true
	}
	return "", false
}

// inboundRules reads the inbound rules of the security groups and expands each
// into one rule for each source. IPv6 sources are left out: the OVN path
// carries IPv4 only. When any group fails, the caller keeps the stored intent.
func (r *nlbIntentReconciler) inboundRules(ctx context.Context, accountID string, sgIDs []string) ([]networkv1.NLBRule, error) {
	out := []networkv1.NLBRule{}
	if r.rules == nil {
		return out, nil
	}
	for _, id := range sgIDs {
		stored, err := r.rules.SecurityGroupIngressRules(ctx, accountID, id)
		if err != nil {
			return nil, fmt.Errorf("read rules of %s: %w", id, err)
		}
		for _, sr := range stored {
			proto, ok := nlbRuleProtocol(sr.IpProtocol)
			if !ok {
				continue
			}
			base := networkv1.NLBRule{Protocol: proto, FromPort: int(sr.FromPort), ToPort: int(sr.ToPort)}
			var sources []networkv1.NLBRule
			if sr.CidrIp != "" {
				sources = append(sources, networkv1.NLBRule{CIDR: sr.CidrIp})
			}
			if sr.SourceSG != "" {
				sources = append(sources, networkv1.NLBRule{SourceSecurityGroupID: sr.SourceSG})
			}
			if sr.PrefixListId != "" {
				sources = append(sources, networkv1.NLBRule{PrefixListID: sr.PrefixListId})
			}
			if len(sources) == 0 && sr.CidrIpv6 != "" {
				continue
			}
			if len(sources) == 0 {
				sources = []networkv1.NLBRule{{CIDR: "0.0.0.0/0"}}
			}
			for _, src := range sources {
				rule := base
				rule.CIDR, rule.SourceSecurityGroupID, rule.PrefixListID = src.CIDR, src.SourceSecurityGroupID, src.PrefixListID
				out = append(out, rule)
			}
		}
	}
	slices.SortFunc(out, func(a, b networkv1.NLBRule) int {
		return cmp.Or(
			cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.FromPort, b.FromPort), cmp.Compare(a.ToPort, b.ToPort),
			cmp.Compare(a.CIDR, b.CIDR), cmp.Compare(a.SourceSecurityGroupID, b.SourceSecurityGroupID),
			cmp.Compare(a.PrefixListID, b.PrefixListID),
		)
	})
	return slices.Compact(out), nil
}

// activate sets a provisioning load balancer active once vpcd has applied the
// current intent generation. An active load balancer stays active when a later
// generation is still being applied.
func (r *nlbIntentReconciler) activate(ctx context.Context, lb *LoadBalancerRecord, gen uint64) error {
	if lb.State != StateProvisioning {
		return nil
	}
	st := r.svc.store
	entry, err := st.appliedGet(ctx, lb.LoadBalancerID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read applied generation: %w", err)
	}
	applied, err := networkv1.DecodeNLBApplied(entry.Value())
	if err != nil {
		return fmt.Errorf("stored applied record: %w", err)
	}
	if applied.Generation != gen || applied.VpcID != lb.VpcId {
		return nil
	}
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("leadership not confirmed: %w", err)
	}
	_, err = st.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(cur *LoadBalancerRecord) (bool, error) {
		if cur.State != StateProvisioning || cur.Realization != RealizationOVN {
			return false, nil
		}
		cur.State = StateActive
		cur.StateReason = ""
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("set load balancer active: %w", err)
	}
	slog.InfoContext(ctx, "ELBv2 NLB active", "lbId", lb.LoadBalancerID, "generation", gen)
	return nil
}

// store writes intent when its content differs from the stored record, with the
// generation one above it, and returns the stored generation. It returns zero
// after a lost race, which the next pass settles.
func (r *nlbIntentReconciler) store(ctx context.Context, intent networkv1.NLBIntent) (uint64, error) {
	st := r.svc.store
	key := intent.LoadBalancerID
	if !kvstore.ValidLiteralKVKey(key) {
		return 0, fmt.Errorf("load balancer ID %q is not a KV key", key)
	}
	var rev uint64
	var prev networkv1.NLBIntent
	entry, err := st.intentGet(ctx, key)
	switch {
	case err == nil:
		if prev, err = networkv1.DecodeNLBIntent(entry.Value()); err != nil {
			return 0, fmt.Errorf("stored intent: %w", err)
		}
		rev = entry.Revision()
	case !errors.Is(err, jetstream.ErrKeyNotFound):
		return 0, fmt.Errorf("read stored intent: %w", err)
	}

	want, err := json.Marshal(intent)
	if err != nil {
		return 0, fmt.Errorf("encode intent: %w", err)
	}
	had := prev.Generation
	prev.Generation = 0
	if rev != 0 {
		if have, err := json.Marshal(prev); err == nil && bytes.Equal(have, want) {
			return had, nil
		}
	}

	intent.Generation = had + 1
	if err := r.confirm(ctx); err != nil {
		return 0, fmt.Errorf("leadership not confirmed: %w", err)
	}
	data, err := json.Marshal(intent)
	if err != nil {
		return 0, fmt.Errorf("encode intent: %w", err)
	}
	if rev == 0 {
		_, err = st.intentKV.Create(ctx, key, data)
	} else {
		_, err = st.intentKV.Update(ctx, key, data, rev)
	}
	if definiteKVConflict(err) {
		slog.DebugContext(ctx, "ELBv2 NLB intent write lost a race; retry next pass", "lbId", key)
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("write intent: %w", err)
	}
	slog.InfoContext(ctx, "ELBv2 NLB intent written", "lbId", key, "generation", intent.Generation)
	return intent.Generation, nil
}
