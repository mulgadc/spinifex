package vpcd

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/elbv2/healthrule"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
)

// plainDial dials without a VRF and records what the prober asked for.
type plainDial struct {
	mu   sync.Mutex
	vrfs []string
	srcs []netip.Addr
}

func (d *plainDial) dial(ctx context.Context, vrf string, src netip.Addr, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.vrfs = append(d.vrfs, vrf)
	d.srcs = append(d.srcs, src)
	d.mu.Unlock()
	var nd net.Dialer
	return nd.DialContext(ctx, "tcp", addr)
}

func serverTarget(t *testing.T, srv *httptest.Server, protocol, path, matcher string) proberTarget {
	t.Helper()
	ap := netip.MustParseAddrPort(srv.Listener.Addr().String())
	m, err := healthrule.ParseMatcher(matcher)
	require.NoError(t, err)
	return proberTarget{
		key: proberKey{"lb1", "tg-1", ap.Addr().String(), int(ap.Port())}, vrf: "nlbv-x", src: netip.MustParseAddr("10.0.1.200"),
		check:   networkv1.NLBHealthCheck{Enabled: true, Protocol: protocol, Path: path, Matcher: matcher, TimeoutSeconds: 2},
		matcher: m,
	}
}

func TestCheckTarget_HTTPPassesOnlyOnAMatchedCodeAtThePath(t *testing.T) {
	var agent, hostHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent, hostHeader = r.UserAgent(), r.Host
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/moved":
			http.Redirect(w, r, "/health", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	d := &plainDial{}

	tgt := serverTarget(t, srv, "HTTP", "/health", "200")
	tgt.host = "10.0.1.4:443"
	require.NoError(t, checkTarget(t.Context(), d.dial, tgt))
	assert.Equal(t, nlbProbeUserAgent, agent)
	assert.Equal(t, "10.0.1.4:443", hostHeader, "the Host header names the VIP and the listener port")
	assert.Equal(t, "nlbv-x", d.vrfs[0])
	assert.Equal(t, netip.MustParseAddr("10.0.1.200"), d.srcs[0])

	require.ErrorIs(t, checkTarget(t.Context(), d.dial, serverTarget(t, srv, "HTTP", "/wrong", "200")), errProbeMismatch)
	require.ErrorIs(t, checkTarget(t.Context(), d.dial, serverTarget(t, srv, "HTTP", "/moved", "200")), errProbeMismatch, "a redirect is not followed")
	require.NoError(t, checkTarget(t.Context(), d.dial, serverTarget(t, srv, "HTTP", "/moved", "200-399")))
}

func TestCheckTarget_HTTPSDoesNotVerifyTheCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	d := &plainDial{}
	require.NoError(t, checkTarget(t.Context(), d.dial, serverTarget(t, srv, "HTTPS", "/", "200")))
}

func TestCheckTarget_HTTPSAcceptsATLS12OnlyTarget(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	d := &plainDial{}
	require.NoError(t, checkTarget(t.Context(), d.dial, serverTarget(t, srv, "HTTPS", "/", "200")))
}

func TestCheckTarget_TimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	target := serverTarget(t, srv, "HTTP", "/", "200")
	target.check.TimeoutSeconds = 1
	d := &plainDial{}
	start := time.Now()
	require.Error(t, checkTarget(t.Context(), d.dial, target))
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestCheckTarget_TCPPassesWhenTheConnectionOpens(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ap := netip.MustParseAddrPort(ln.Addr().String())
	target := proberTarget{key: proberKey{"lb1", "tg-1", "127.0.0.1", int(ap.Port())}, check: networkv1.NLBHealthCheck{Protocol: "TCP", TimeoutSeconds: 2}}
	d := &plainDial{}
	require.NoError(t, checkTarget(t.Context(), d.dial, target))

	require.NoError(t, ln.Close())
	require.Error(t, checkTarget(t.Context(), d.dial, target))
}

// scriptedProber runs a prober whose checks return the next result of results.
func scriptedProber(t *testing.T, results ...bool) (*nlbProber, *time.Time, *int) {
	t.Helper()
	now := time.Unix(1000, 0)
	changes := 0
	p := newNLBProber(func() { changes++ })
	p.now = func() time.Time { return now }
	i := 0
	p.dial = func(context.Context, string, netip.Addr, string) (net.Conn, error) {
		ok := results[i]
		i++
		if !ok {
			return nil, errors.New("refused")
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	return p, &now, &changes
}

func tcpTarget(ip string, healthy, unhealthy int) proberTarget {
	return proberTarget{
		key:   proberKey{"lb1", "tg-1", ip, 80},
		check: networkv1.NLBHealthCheck{Enabled: true, Protocol: "TCP", IntervalSeconds: 10, TimeoutSeconds: 2, HealthyThreshold: healthy, UnhealthyThreshold: unhealthy},
	}
}

// step runs every due check to its end and then moves the clock one interval.
func step(t *testing.T, p *nlbProber, now *time.Time) {
	t.Helper()
	p.startDue(t.Context())
	p.wg.Wait()
	*now = now.Add(10 * time.Second)
}

func TestNLBProber_FollowsTheELBv2ThresholdRule(t *testing.T) {
	p, now, changes := scriptedProber(t, true, false, false, true, true, true)
	tgt := tcpTarget("10.0.1.5", 3, 2)
	k := tgt.key
	p.set([]proberTarget{tgt})
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(k), "initial is unknown")

	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOnline, p.status(k), "one pass from initial is healthy")
	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOnline, p.status(k))
	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOffline, p.status(k), "two failures make it unhealthy")
	step(t, p, now)
	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOffline, p.status(k))
	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOnline, p.status(k), "three passes make it healthy again")
	assert.Equal(t, 3, *changes)
}

// A probe that gets no answer within the timeout, as when the NLB group
// blocks the egress, is a failed check: the target becomes unhealthy, never unknown.
func TestNLBProber_UnansweredProbeIsAFailedCheck(t *testing.T) {
	p, now, _ := scriptedProber(t)
	p.dial = func(ctx context.Context, _ string, _ netip.Addr, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	tgt := tcpTarget("10.0.1.5", 3, 2)
	tgt.check.TimeoutSeconds = 1
	p.set([]proberTarget{tgt})

	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(tgt.key), "one failure is below the threshold")
	step(t, p, now)
	assert.Equal(t, networkv1.NLBTargetOffline, p.status(tgt.key))
}

func TestNLBProber_ChecksOnlyWhenDue(t *testing.T) {
	p, now, _ := scriptedProber(t, true)
	p.set([]proberTarget{tcpTarget("10.0.1.5", 3, 2)})
	p.startDue(t.Context())
	p.wg.Wait()
	*now = now.Add(9 * time.Second)
	p.startDue(t.Context())
	p.wg.Wait()
	assert.Equal(t, networkv1.NLBTargetOnline, p.status(proberKey{"lb1", "tg-1", "10.0.1.5", 80}), "one check only; a second would index past the script")
}

func TestNLBProber_ChangedOrRemovedTargetStartsFresh(t *testing.T) {
	p, now, _ := scriptedProber(t, true, true, true)
	tgt := tcpTarget("10.0.1.5", 3, 2)
	p.set([]proberTarget{tgt})
	step(t, p, now)
	require.Equal(t, networkv1.NLBTargetOnline, p.status(tgt.key))

	p.set([]proberTarget{tgt})
	assert.Equal(t, networkv1.NLBTargetOnline, p.status(tgt.key), "an unchanged target keeps its state")

	changed := tgt
	changed.check.Path = "/other"
	p.set([]proberTarget{changed})
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(tgt.key), "a changed check starts again")
	p.record(tgt.key, tgt, nil)
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(tgt.key), "a result of the old check is dropped")

	step(t, p, now)
	require.Equal(t, networkv1.NLBTargetOnline, p.status(tgt.key))
	again := changed
	again.registeredAt = time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	p.set([]proberTarget{again})
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(tgt.key), "a target registered again starts again")

	step(t, p, now)
	require.Equal(t, networkv1.NLBTargetOnline, p.status(tgt.key))
	p.reset()
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(tgt.key), "a reset forgets every target")
}

func TestNLBProber_NilIsUnknown(t *testing.T) {
	var p *nlbProber
	p.set([]proberTarget{tcpTarget("10.0.1.5", 3, 2)})
	assert.Equal(t, networkv1.NLBTargetUnknown, p.status(proberKey{}))
}

func TestProberTargets_UsesThePluggedProbePortOfTheTargetSubnet(t *testing.T) {
	in := nlbIntentFor("lb1", "vpc-a", "subnet-a", "10.0.0.10", 1)
	hc := networkv1.NLBHealthCheck{Enabled: true, Protocol: "HTTP", Path: "/h", IntervalSeconds: 10, TimeoutSeconds: 5}
	in.Mappings[0].Listeners[0].HealthCheck = hc
	in.Mappings[0].Listeners = append(in.Mappings[0].Listeners,
		networkv1.NLBListener{Protocol: "udp", Port: 53, TargetGroupID: "tg-udp", HealthCheck: networkv1.NLBHealthCheck{Enabled: true, Protocol: "UDP"}},
		networkv1.NLBListener{Protocol: "tcp", Port: 81, TargetGroupID: "tg-bad", HealthCheck: networkv1.NLBHealthCheck{Enabled: true, Protocol: "HTTP", Matcher: "999"}},
		networkv1.NLBListener{Protocol: "tcp", Port: 82, TargetGroupID: "tg-off", HealthCheck: networkv1.NLBHealthCheck{Protocol: "TCP"}},
	)
	in.HealthTargets = []networkv1.NLBHealthTarget{
		{TargetGroupID: "tg-1", IP: "10.0.0.5", Port: 80, SubnetID: "subnet-a", Prober: true},
		{TargetGroupID: "tg-1", IP: "192.168.9.9", Port: 80, Prober: true}, // outside the VPC: first mapping subnet
		{TargetGroupID: "tg-1", IP: "10.0.2.5", Port: 80, SubnetID: "subnet-b", Prober: true},
		{TargetGroupID: "tg-1", IP: "10.0.0.6", Port: 80, SubnetID: "subnet-a"},
		{TargetGroupID: "tg-1", IP: "10.0.0.7", Port: 0, SubnetID: "subnet-a", Prober: true},
		{TargetGroupID: "tg-udp", IP: "10.0.0.8", Port: 53, SubnetID: "subnet-a", Prober: true},
		{TargetGroupID: "tg-bad", IP: "10.0.0.9", Port: 81, SubnetID: "subnet-a", Prober: true},
		{TargetGroupID: "tg-off", IP: "10.0.0.10", Port: 82, SubnetID: "subnet-a", Prober: true},
	}
	port := ovn.NLBProbePortName("lb1", "subnet-a")
	plugged := map[string]host.NLBProbePort{port: {Port: port, Addr: netip.MustParsePrefix("10.0.0.200/24")}}

	got := proberTargets([]networkv1.NLBIntent{in}, plugged)
	m, err := healthrule.ParseMatcher("200-399")
	require.NoError(t, err)
	want := func(ip string) proberTarget {
		return proberTarget{
			key: proberKey{"lb1", "tg-1", ip, 80}, vrf: host.NLBProbeVRF(port), src: netip.MustParseAddr("10.0.0.200"), check: hc, matcher: m,
			host: "10.0.0.10:" + strconv.Itoa(in.Mappings[0].Listeners[0].Port),
		}
	}
	assert.Equal(t, []proberTarget{want("10.0.0.5"), want("192.168.9.9")}, got,
		"no port in subnet-b here, native, no port number, UDP, bad matcher and disabled checks are left out")
}

// Verifies: ADR-0020:S9
// The health record carries the prober's decision for a prober target.
func TestADR0020S9_HealthRecordCarriesTheProberResult(t *testing.T) {
	h := newHealthEnv(t)
	in := healthIntent("nlb-h1", 1)
	in.HealthTargets[1].Prober = true
	putIntent(t, h.createIntentBucket(t), in)
	h.addMonitor(t, "10.0.0.5", "port-5", 80, "online", "tcp")

	p, now, _ := scriptedProber(t, false, false)
	tgt := tcpTarget("10.0.0.6", 3, 2)
	tgt.key.lb = "nlb-h1"
	p.set([]proberTarget{tgt})
	step(t, p, now)
	step(t, p, now)
	h.runner.prober = p

	h.passUntilHealth(t, "nlb-h1", map[string]string{"tg-1/10.0.0.5": "online", "tg-1/10.0.0.6": "offline"})
}

func TestProbeDefaults(t *testing.T) {
	assert.Equal(t, nlbProbeDefaultInterval, probeInterval(networkv1.NLBHealthCheck{}))
	assert.Equal(t, nlbProbeDefaultTimeout, probeLimit(networkv1.NLBHealthCheck{}))
	assert.Equal(t, 7*time.Second, probeLimit(networkv1.NLBHealthCheck{TimeoutSeconds: 7}))
}
