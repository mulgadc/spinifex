package vpcd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/elbv2/healthrule"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
)

const (
	// The defaults of an NLB target group, used when the intent carries zero.
	nlbProbeDefaultInterval = 30 * time.Second
	nlbProbeDefaultTimeout  = 10 * time.Second

	// nlbProbeWorkers bounds the checks in flight on one node.
	nlbProbeWorkers = 32
	// nlbProbeTick is how often the prober looks for checks that are due.
	nlbProbeTick = time.Second
	// nlbProbeBodyLimit bounds the response body read before the connection closes.
	nlbProbeBodyLimit = 4096

	nlbProbeUserAgent = "ELB-HealthChecker/2.0"
)

// proberKey names one prober target of one load balancer.
type proberKey struct {
	lb, tg, ip string
	port       int
}

// proberTarget is one target that this node checks, through the VRF of its
// probe port. host is the Host header of an HTTP check: the VIP of the
// mapping and the listener port.
type proberTarget struct {
	key          proberKey
	vrf          string
	src          netip.Addr
	check        networkv1.NLBHealthCheck
	matcher      healthrule.Matcher
	host         string
	registeredAt time.Time
}

// same reports whether two targets are checked in the same way, for the same
// registration.
func (t proberTarget) same(o proberTarget) bool {
	return t.vrf == o.vrf && t.src == o.src && t.check == o.check && t.host == o.host && t.registeredAt.Equal(o.registeredAt)
}

type proberState struct {
	target   proberTarget
	ctr      healthrule.Counter
	state    string
	due      time.Time
	inflight bool
}

// proberDialer opens a connection from src through the VRF device vrf.
type proberDialer func(ctx context.Context, vrf string, src netip.Addr, addr string) (net.Conn, error)

// nlbProber checks the prober targets of the load balancers whose probe ports
// are plugged in on this node. Each check result goes through the same
// threshold rule as the ELBv2 checker.
type nlbProber struct {
	dial     proberDialer
	now      func() time.Time
	onChange func()
	sem      chan struct{}

	mu      sync.Mutex
	targets map[proberKey]*proberState
	wg      sync.WaitGroup
}

func newNLBProber(onChange func()) *nlbProber {
	return &nlbProber{
		dial: vrfDial, now: time.Now, onChange: onChange,
		sem: make(chan struct{}, nlbProbeWorkers), targets: make(map[proberKey]*proberState),
	}
}

// vrfDial binds the socket to the VRF device, so the VRF table routes it, and
// to the probe address as its source.
func vrfDial(ctx context.Context, vrf string, src netip.Addr, addr string) (net.Conn, error) {
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: src.AsSlice()},
		Control: func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, vrf)
			}); err != nil {
				return err
			}
			return serr
		},
	}
	return d.DialContext(ctx, "tcp", addr)
}

// proberTargets returns the prober targets of the applied intents that this
// node can check: the probe port of the target subnet is plugged in here.
func proberTargets(intents []networkv1.NLBIntent, plugged map[string]host.NLBProbePort) []proberTarget {
	var out []proberTarget
	for _, in := range intents {
		checks := make(map[string]networkv1.NLBHealthCheck)
		hosts := make(map[[2]string]string)
		for _, m := range in.Mappings {
			for _, l := range m.Listeners {
				if _, ok := checks[l.TargetGroupID]; !ok {
					checks[l.TargetGroupID] = l.HealthCheck
				}
				if k := [2]string{m.SubnetID, l.TargetGroupID}; hosts[k] == "" && m.PrivateVIP != "" {
					hosts[k] = net.JoinHostPort(m.PrivateVIP, strconv.Itoa(l.Port))
				}
			}
		}
		for _, t := range in.HealthTargets {
			hc, ok := checks[t.TargetGroupID]
			if !t.Prober || !ok || !hc.Enabled || t.Port <= 0 {
				continue
			}
			subnet := t.SubnetID
			if subnet == "" && len(in.Mappings) > 0 {
				subnet = in.Mappings[0].SubnetID
			}
			port := ovn.NLBProbePortName(in.LoadBalancerID, subnet)
			p, ok := plugged[port]
			if !ok {
				continue
			}
			var m healthrule.Matcher
			if isHTTPCheck(hc.Protocol) {
				matcher := hc.Matcher
				if matcher == "" {
					matcher = "200-399"
				}
				var err error
				if m, err = healthrule.ParseMatcher(matcher); err != nil {
					slog.Warn("vpcd NLB: health check matcher invalid, target not checked", "lbId", in.LoadBalancerID, "tg", t.TargetGroupID, "matcher", matcher, "err", err)
					continue
				}
			} else if !strings.EqualFold(hc.Protocol, "TCP") {
				continue
			}
			hostHeader := hosts[[2]string{subnet, t.TargetGroupID}]
			for i := 0; hostHeader == "" && i < len(in.Mappings); i++ {
				hostHeader = hosts[[2]string{in.Mappings[i].SubnetID, t.TargetGroupID}]
			}
			out = append(out, proberTarget{
				key: proberKey{in.LoadBalancerID, t.TargetGroupID, t.IP, t.Port},
				vrf: host.NLBProbeVRF(port), src: p.Addr.Addr(), check: hc, matcher: m,
				host: hostHeader, registeredAt: t.RegisteredAt,
			})
		}
	}
	return out
}

func isHTTPCheck(protocol string) bool {
	return strings.EqualFold(protocol, "HTTP") || strings.EqualFold(protocol, "HTTPS")
}

// set replaces the targets. A new target, one whose check changed, and one
// registered again start from the initial state; a target that stays keeps
// its counters.
func (p *nlbProber) set(targets []proberTarget) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	keep := make(map[proberKey]bool, len(targets))
	now := p.now()
	for _, t := range targets {
		keep[t.key] = true
		if s, ok := p.targets[t.key]; ok && s.target.same(t) {
			s.target = t
			continue
		}
		p.targets[t.key] = &proberState{target: t, state: healthrule.StateInitial, due: now}
	}
	for k := range p.targets {
		if !keep[k] {
			delete(p.targets, k)
		}
	}
}

// reset forgets every target, so a later holder of this node starts fresh.
func (p *nlbProber) reset() { p.set(nil) }

// status maps the state of a target to a health record status. A target that
// has not reached a threshold, or that this node does not check, is unknown.
func (p *nlbProber) status(k proberKey) string {
	if p == nil {
		return networkv1.NLBTargetUnknown
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.targets[k]
	if !ok {
		return networkv1.NLBTargetUnknown
	}
	switch s.state {
	case healthrule.StateHealthy:
		return networkv1.NLBTargetOnline
	case healthrule.StateUnhealthy:
		return networkv1.NLBTargetOffline
	}
	return networkv1.NLBTargetUnknown
}

// run starts the checks that are due until ctx ends, then waits for the
// checks in flight.
func (p *nlbProber) run(ctx context.Context, ticks <-chan time.Time) {
	defer p.wg.Wait()
	for {
		p.startDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// startDue starts one check for each due target that has none in flight.
func (p *nlbProber) startDue(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, s := range p.targets {
		if s.inflight || now.Before(s.due) {
			continue
		}
		select {
		case p.sem <- struct{}{}:
		default:
			return
		}
		s.inflight = true
		s.due = now.Add(probeInterval(s.target.check))
		t := s.target
		p.wg.Go(func() {
			defer func() { <-p.sem }()
			err := checkTarget(ctx, p.dial, t)
			p.record(k, t, err)
		})
	}
}

// record applies one result to the target, unless the target left or changed
// while the check ran.
func (p *nlbProber) record(k proberKey, t proberTarget, err error) {
	p.mu.Lock()
	s, ok := p.targets[k]
	if !ok || !s.target.same(t) {
		p.mu.Unlock()
		return
	}
	s.inflight = false
	s.ctr.Record(err == nil)
	before := s.state
	s.state, _ = healthrule.Evaluate(s.state, &s.ctr, int64(t.check.HealthyThreshold), int64(t.check.UnhealthyThreshold))
	after := s.state
	p.mu.Unlock()
	if before != after {
		slog.Info("vpcd NLB: prober target state changed", "lbId", k.lb, "tg", k.tg, "ip", k.ip, "port", k.port, "from", before, "to", after, "err", err)
		if p.onChange != nil {
			p.onChange()
		}
	}
}

func probeInterval(hc networkv1.NLBHealthCheck) time.Duration {
	if hc.IntervalSeconds > 0 {
		return time.Duration(hc.IntervalSeconds) * time.Second
	}
	return nlbProbeDefaultInterval
}

func probeLimit(hc networkv1.NLBHealthCheck) time.Duration {
	if hc.TimeoutSeconds > 0 {
		return time.Duration(hc.TimeoutSeconds) * time.Second
	}
	return nlbProbeDefaultTimeout
}

// checkTarget runs one check. A TCP check passes when the connection opens.
// An HTTP or HTTPS check passes when the status code is in the matcher; it
// follows no redirect and, as AWS does, does not verify the certificate.
func checkTarget(ctx context.Context, dial proberDialer, t proberTarget) error {
	ctx, cancel := context.WithTimeout(ctx, probeLimit(t.check))
	defer cancel()
	addr := net.JoinHostPort(t.key.ip, strconv.Itoa(t.key.port))
	if !isHTTPCheck(t.check.Protocol) {
		conn, err := dial(ctx, t.vrf, t.src, addr)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	scheme := "http"
	tr := &http.Transport{
		DialContext:       func(ctx context.Context, _, a string) (net.Conn, error) { return dial(ctx, t.vrf, t.src, a) },
		DisableKeepAlives: true,
	}
	if strings.EqualFold(t.check.Protocol, "HTTPS") {
		scheme = "https"
		// A target is customer code: accept TLS 1.2, as AWS health checks do.
		tr.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // AWS health checks do not verify target certificates.
		}
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	path := t.check.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", nlbProbeUserAgent)
	if t.host != "" {
		req.Host = t.host
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, nlbProbeBodyLimit))
	_ = resp.Body.Close()
	if !t.matcher.Match(resp.StatusCode) {
		return fmt.Errorf("%w: status %d", errProbeMismatch, resp.StatusCode)
	}
	return nil
}

var errProbeMismatch = errors.New("health check status code not matched")
