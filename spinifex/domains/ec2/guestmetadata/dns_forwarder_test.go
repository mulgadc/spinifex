package guestmetadata

import (
	"os"
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDNSQuery is a minimal well-formed DNS query header (ID 0xABCD, RD set,
// QDCOUNT 1) plus a question for "a." IN A — enough for wire-level relay checks.
var testDNSQuery = []byte{
	0xAB, 0xCD, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x01, 'a', 0x00, 0x00, 0x01, 0x00, 0x01,
}

// fakeUDPUpstream runs a UDP backend answering with respond(query); a nil
// response means stay silent (drives the forwarder's timeout/failover path).
func fakeUDPUpstream(t *testing.T, respond func(q []byte) []byte) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, maxDNSUDPSize)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := respond(buf[:n]); resp != nil {
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}()
	return pc.LocalAddr().String()
}

// markedResponse flips the QR bit and appends a marker byte, so the test can
// tell which backend answered and that bytes passed through unmodified.
func markedResponse(marker byte) func(q []byte) []byte {
	return func(q []byte) []byte {
		resp := make([]byte, len(q), len(q)+1)
		copy(resp, q)
		resp[2] |= 0x80
		return append(resp, marker)
	}
}

func silent(_ []byte) []byte { return nil }

func TestDNSForwarder_UDPRelaysToBackend(t *testing.T) {
	t.Parallel()
	backend := fakeUDPUpstream(t, markedResponse('X'))
	f := newDNSForwarder([]string{backend})

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, nil)
	defer func() { _ = pc.Close() }()

	resp := udpQuery(t, pc.LocalAddr().String(), testDNSQuery)
	require.Len(t, resp, len(testDNSQuery)+1, "relay must pass response bytes through unmodified")
	assert.Equal(t, byte('X'), resp[len(resp)-1])
	assert.Equal(t, testDNSQuery[0:2], resp[0:2], "DNS ID must round-trip")
}

func TestDNSForwarder_UDPFailsOverOnTimeout(t *testing.T) {
	t.Parallel()
	dead := fakeUDPUpstream(t, silent)
	live := fakeUDPUpstream(t, markedResponse('Y'))
	f := newDNSForwarder([]string{dead, live})
	f.timeout = 100 * time.Millisecond

	resp, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err, "second backend must answer after the first times out")
	assert.Equal(t, byte('Y'), resp[len(resp)-1], "answer must come from the live backend")
}

func TestDNSForwarder_UDPServfailWhenAllBackendsDead(t *testing.T) {
	t.Parallel()
	dead := fakeUDPUpstream(t, silent)
	f := newDNSForwarder([]string{dead})
	f.timeout = 100 * time.Millisecond
	f.total = 300 * time.Millisecond

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, nil)
	defer func() { _ = pc.Close() }()

	start := time.Now()
	resp := udpQuery(t, pc.LocalAddr().String(), testDNSQuery)
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, f.total, "SERVFAIL must wait for the overall deadline, not one backend's timeout")
	assert.Less(t, elapsed, f.total+500*time.Millisecond)
	require.GreaterOrEqual(t, len(resp), 12)
	assert.Equal(t, testDNSQuery[0:2], resp[0:2], "SERVFAIL must echo the query ID")
	assert.NotZero(t, resp[2]&0x80, "QR bit must be set")
	assert.Equal(t, byte(2), resp[3]&0x0F, "RCODE must be SERVFAIL")
}

// delayed answers like respond, but only after d, as a slow upstream would.
func delayed(d time.Duration, respond func(q []byte) []byte) func(q []byte) []byte {
	return func(q []byte) []byte {
		time.Sleep(d)
		return respond(q)
	}
}

// A lone backend that answers after its per-backend timeout is relayed, not
// replaced with SERVFAIL, as long as it answers inside the overall bound.
func TestDNSForwarder_UDPRelaysSlowAnswerFromOnlyBackend(t *testing.T) {
	t.Parallel()
	slow := fakeUDPUpstream(t, delayed(300*time.Millisecond, markedResponse('S')))
	f := newDNSForwarder([]string{slow})
	f.timeout = 100 * time.Millisecond
	f.total = 600 * time.Millisecond

	resp, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err, "a slow answer inside the overall bound must be relayed")
	assert.Equal(t, byte('S'), resp[len(resp)-1])
}

// A slow first backend stays open while the next is tried, and its answer wins
// when the next one never answers.
func TestDNSForwarder_UDPKeepsSlowBackendOpenDuringFailover(t *testing.T) {
	t.Parallel()
	slow := fakeUDPUpstream(t, delayed(300*time.Millisecond, markedResponse('S')))
	dead := fakeUDPUpstream(t, silent)
	f := newDNSForwarder([]string{slow, dead})
	f.timeout = 100 * time.Millisecond
	f.total = 600 * time.Millisecond

	resp, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err)
	assert.Equal(t, byte('S'), resp[len(resp)-1], "the first backend's late answer must be returned")
}

// The overall bound is a boundary: just inside it is relayed, just past it fails.
func TestDNSForwarder_UDPOverallDeadlineBoundary(t *testing.T) {
	t.Parallel()
	inside := fakeUDPUpstream(t, delayed(250*time.Millisecond, markedResponse('I')))
	f := newDNSForwarder([]string{inside})
	f.timeout = 100 * time.Millisecond
	f.total = 400 * time.Millisecond
	_, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err, "an answer before the overall deadline must be relayed")

	outside := fakeUDPUpstream(t, delayed(600*time.Millisecond, markedResponse('O')))
	f = newDNSForwarder([]string{outside})
	f.timeout = 100 * time.Millisecond
	f.total = 400 * time.Millisecond
	start := time.Now()
	_, err = f.exchangeUDP(testDNSQuery)
	require.Error(t, err, "an answer after the overall deadline must not be waited for")
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, f.total, "the exchange must wait for the overall deadline")
	assert.Less(t, elapsed, 550*time.Millisecond, "the exchange must end at the overall deadline")
}

// With more silent backends than the overall bound has hops for, the last one
// still gets its own per-backend timeout, as sequential failover gave it.
func TestDNSForwarder_UDPLastBackendReachableBehindSilentOnes(t *testing.T) {
	t.Parallel()
	targets := make([]string, 0, 5)
	for range 4 {
		targets = append(targets, fakeUDPUpstream(t, silent))
	}
	targets = append(targets, fakeUDPUpstream(t, markedResponse('L')))
	f := newDNSForwarder(targets)
	f.timeout = 100 * time.Millisecond
	f.total = 250 * time.Millisecond

	resp, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err, "the fifth backend must still be tried and answer")
	assert.Equal(t, byte('L'), resp[len(resp)-1])
}

// Attempts that lost the race are closed when the exchange returns, so they do
// not hold sockets past the query and escape the per-tap in-flight cap.
func TestDNSForwarder_UDPClosesLosingAttempts(t *testing.T) {
	t.Parallel()
	dead := fakeUDPUpstream(t, silent)
	live := fakeUDPUpstream(t, markedResponse('Y'))
	f := newDNSForwarder([]string{dead, live})
	f.timeout = 100 * time.Millisecond
	f.total = 5 * time.Second

	_, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return f.inFlight.Load() == 0 },
		time.Second, 10*time.Millisecond, "the silent backend's attempt must not run to the 5s deadline")
}

// Each tap's throttle is its own: one tap's suppressed failures leave another
// tap's first Warn through, and each suppresses its own repeats in the window.
func TestWarnThrottle_PerTapWindows(t *testing.T) {
	t.Parallel()
	base := time.Now()
	now := func() time.Time { return base }
	a := &warnThrottle{every: 10 * time.Second, now: now}
	b := &warnThrottle{every: 10 * time.Second, now: now}

	assert.True(t, a.allow(), "tap A's first failure warns")
	assert.False(t, a.allow(), "tap A's repeat inside the window is suppressed")
	assert.True(t, b.allow(), "tap B's first failure warns despite tap A's window")
	assert.False(t, b.allow())

	base = base.Add(11 * time.Second)
	assert.True(t, a.allow(), "tap A warns again once its window has passed")
}

func TestDNSForwarder_TCPProxiesFramedSession(t *testing.T) {
	t.Parallel()
	// Echo backend: framed request bytes come back verbatim, proving the proxy
	// relays the length-prefixed stream untouched in both directions.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = backendLn.Close() })
	go func() {
		for {
			c, err := backendLn.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()

	f := newDNSForwarder([]string{backendLn.Addr().String()})
	shimLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveTCP(shimLn, nil)
	defer func() { _ = shimLn.Close() }()

	conn, err := net.Dial("tcp", shimLn.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

	framed := make([]byte, 2+len(testDNSQuery))
	binary.BigEndian.PutUint16(framed, uint16(len(testDNSQuery)))
	copy(framed[2:], testDNSQuery)
	_, err = conn.Write(framed)
	require.NoError(t, err)

	got := make([]byte, len(framed))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	assert.Equal(t, framed, got, "TCP session must relay bytes both ways")
}

func TestServfail_RejectsRunt(t *testing.T) {
	t.Parallel()
	assert.Nil(t, servfail([]byte{0x01, 0x02}), "a message without a DNS header has nothing to answer")
}

// ----- H3: backend health memory ----------------------------------------

// After a backend fails, it is deprioritised for the cooldown window so the next
// query hits a healthy backend first instead of eating the dead one's timeout.
func TestDNSForwarder_DownBackendDeprioritisedAfterFailure(t *testing.T) {
	t.Parallel()
	dead := fakeUDPUpstream(t, silent)
	live := fakeUDPUpstream(t, markedResponse('Y'))
	f := newDNSForwarder([]string{dead, live})
	f.timeout = 100 * time.Millisecond
	base := time.Now()
	f.now = func() time.Time { return base }

	// First query pays the dead backend's timeout, then answers via live.
	resp, err := f.exchangeUDP(testDNSQuery)
	require.NoError(t, err)
	assert.Equal(t, byte('Y'), resp[len(resp)-1])

	require.False(t, f.backends[0].healthy(base), "failed backend must be marked down")
	require.True(t, f.backends[1].healthy(base), "responding backend must stay healthy")
	order := f.ordered(base)
	assert.Equal(t, live, order[0].addr, "healthy backend must be tried first")

	// The second query must not eat the dead backend's timeout again.
	start := time.Now()
	_, err = f.exchangeUDP(testDNSQuery)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), f.timeout, "down backend must be skipped, not timed out on")
}

// A recovered backend is marked healthy again once it answers.
func TestDNSForwarder_BackendRecovers(t *testing.T) {
	t.Parallel()
	b := &dnsBackend{addr: "10.0.0.1:53"}
	now := time.Now()
	b.markDown(now, 10*time.Second)
	assert.False(t, b.healthy(now), "backend is down during cooldown")
	assert.True(t, b.healthy(now.Add(11*time.Second)), "backend recovers after cooldown")
	b.markUp()
	assert.True(t, b.healthy(now), "an explicit markUp clears the cooldown immediately")
}

// ----- H2: per-tap rate limit + concurrency cap -------------------------

// The token bucket admits a burst then sheds, and refills over elapsed time.
func TestTokenBucket_ShedsBurstThenRefills(t *testing.T) {
	t.Parallel()
	now := time.Now()
	clock := func() time.Time { return now }
	tb := newTokenBucket(100, 3, clock)

	for i := range 3 {
		assert.True(t, tb.allow(), "burst token %d must be admitted", i)
	}
	assert.False(t, tb.allow(), "query beyond the burst must be shed while the clock is frozen")

	now = now.Add(50 * time.Millisecond) // 100/s * 0.05s = 5 tokens refilled
	assert.True(t, tb.allow(), "a query must be admitted after the bucket refills")
}

// A non-positive rate disables limiting entirely.
func TestTokenBucket_ZeroRateAllowsAll(t *testing.T) {
	t.Parallel()
	tb := newTokenBucket(0, 0, time.Now)
	for range 1000 {
		require.True(t, tb.allow())
	}
}

// A flood on one tap is shed to the burst size (H2): with the clock frozen so the
// bucket never refills, only `burst` queries reach the backend and the rest drop.
func TestDNSForwarder_UDPFloodShedToBurst(t *testing.T) {
	t.Parallel()
	var received atomic.Int32
	backend := fakeUDPUpstream(t, func(q []byte) []byte {
		received.Add(1)
		return markedResponse('F')(q)
	})
	f := newDNSForwarder([]string{backend})
	base := time.Now()
	f.now = func() time.Time { return base } // freeze: no refill
	f.rate, f.burst = 100, 3

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, nil)
	defer func() { _ = pc.Close() }()

	client, err := net.Dial("udp", pc.LocalAddr().String())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	const flood = 8
	for range flood {
		_, err := client.Write(testDNSQuery)
		require.NoError(t, err)
	}

	// Count answers: only the burst allotment is relayed, the rest are shed.
	answered := 0
	buf := make([]byte, maxDNSUDPSize)
	for {
		_ = client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := client.Read(buf); err != nil {
			break
		}
		answered++
	}
	assert.Equal(t, 3, answered, "flood must be shed to the burst size")
	assert.Equal(t, int32(3), received.Load(), "backend must see only the admitted queries")
}

// ----- manager lifecycle -------------------------------------------------

// dnsSocketPair records the loopback shim sockets bound for one endpoint.
type dnsSocketPair struct {
	pc net.PacketConn
	ln net.Listener
}

func (p *dnsSocketPair) closed() bool {
	_, err := p.pc.WriteTo(nil, p.pc.LocalAddr())
	return errors.Is(err, net.ErrClosed)
}

// loopbackDNSListen returns a dnsListenFunc backed by real loopback sockets,
// recording each endpoint's pair so tests can drive and inspect them.
func loopbackDNSListen(pairs *sync.Map) dnsListenFunc {
	return func(_ context.Context, endpoint string) (net.PacketConn, net.Listener, error) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			_ = pc.Close()
			return nil, nil, err
		}
		pairs.Store(endpoint, &dnsSocketPair{pc: pc, ln: ln})
		return pc, ln, nil
	}
}

// The DNS shim follows the tap lifecycle: reconcile binds the shim with the
// responder, serves queries end-to-end through the forwarder, and closes the
// sockets when the tap goes away.
func TestTapResponder_DNSFollowsTapLifecycle(t *testing.T) {
	t.Parallel()
	backend := fakeUDPUpstream(t, markedResponse('Z'))
	table := map[string]*eniFacts{"eni-aaa11111": {eniID: "eni-aaa11111", instanceID: "i-aaaa1111"}}

	var addrs, pairs sync.Map
	m := newTapResponderManager(http.NewServeMux(), staticResolve(table), loopbackTapListen(&addrs))
	m.enableDNS(loopbackDNSListen(&pairs), newDNSForwarder([]string{backend}))
	ctx := context.Background()

	m.reconcile(ctx, map[string]string{"eni-aaa11111": "ime-aaa11111"})
	raw, ok := pairs.Load("ime-aaa11111")
	require.True(t, ok, "reconcile must bind the DNS shim with the responder")
	pair, ok := raw.(*dnsSocketPair)
	require.True(t, ok)

	resp := udpQuery(t, pair.pc.LocalAddr().String(), testDNSQuery)
	assert.Equal(t, byte('Z'), resp[len(resp)-1], "shim must relay guest queries to the backend")

	// Tap gone: the shim sockets close with the responder.
	m.reconcile(ctx, map[string]string{})
	assertNotActive(t, m, "eni-aaa11111")
	assert.True(t, pair.closed(), "DNS shim sockets must close when the tap goes away")
}

// A DNS bind failure must not block IMDS serving, and the shim must come up on
// a later reconcile once the bind succeeds — the retry-next-tick contract.
func TestTapResponder_DNSBindFailureNeverBlocksIMDS(t *testing.T) {
	t.Parallel()
	table := map[string]*eniFacts{"eni-aaa11111": {eniID: "eni-aaa11111", instanceID: "i-aaaa1111"}}

	var addrs, pairs sync.Map
	var failBind bool
	flaky := func(ctx context.Context, endpoint string) (net.PacketConn, net.Listener, error) {
		if failBind {
			return nil, nil, errors.New("bind refused")
		}
		return loopbackDNSListen(&pairs)(ctx, endpoint)
	}

	m := newTapResponderManager(http.NewServeMux(), staticResolve(table), loopbackTapListen(&addrs))
	m.enableDNS(flaky, newDNSForwarder(nil))
	ctx := context.Background()

	failBind = true
	require.NoError(t, m.start(ctx, "eni-aaa11111", "ime-aaa11111"), "DNS bind failure must not fail the responder")
	assertActive(t, m, "eni-aaa11111")
	_, bound := pairs.Load("ime-aaa11111")
	assert.False(t, bound)

	// HTTP still serves despite the failed DNS bind.
	client := http.Client{Timeout: time.Second}
	resp, err := client.Get("http://" + mustAddr(t, &addrs, "ime-aaa11111") + "/")
	require.NoError(t, err, "IMDS must serve with the DNS shim down")
	_ = resp.Body.Close()

	// Next reconcile retries the bind and brings the shim up; a further pass is
	// idempotent (no second bind).
	failBind = false
	m.reconcile(ctx, map[string]string{"eni-aaa11111": "ime-aaa11111"})
	rawFirst, bound := pairs.Load("ime-aaa11111")
	require.True(t, bound, "reconcile must retry the DNS bind")
	m.reconcile(ctx, map[string]string{"eni-aaa11111": "ime-aaa11111"})
	rawSecond, _ := pairs.Load("ime-aaa11111")
	assert.Same(t, rawFirst, rawSecond, "a bound shim must not be rebound")

	m.shutdown()
}

// udpQuery sends one datagram to addr and returns the response.
func udpQuery(t *testing.T, addr string, query []byte) []byte {
	t.Helper()
	conn, err := net.Dial("udp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = conn.Write(query)
	require.NoError(t, err)
	buf := make([]byte, maxDNSUDPSize)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	return buf[:n]
}

// latencies are reply latencies of one run, sorted.
type latencies []time.Duration

func (l latencies) pct(p int) time.Duration {
	if len(l) == 0 {
		return 0
	}
	return l[min(len(l)*p/100, len(l)-1)]
}

// assertWithinNoise bounds the logging-on percentile by the larger of two
// logging-off runs plus their spread and a floor for timer resolution.
func assertWithinNoise(t *testing.T, what string, off1, off2, on, floor time.Duration) {
	t.Helper()
	hi, lo := max(off1, off2), min(off1, off2)
	bound := hi + (hi - lo) + floor
	assert.LessOrEqualf(t, on, bound, "%s with logging on (%s) exceeds logging off %s/%s plus spread and %s floor", what, on, off1, off2, floor)
}

// saturatedQueryLogger returns a logger whose queue is full and never drains.
func saturatedQueryLogger() *QueryLogger {
	l := NewQueryLogger(&fakeQLogStore{}, "node1", "us-east-1")
	for range queryLogQueueSize {
		l.Offer(queryRecordInput{})
	}
	l.dropped.Store(0)
	return l
}

// dnsLoadResult is one paced UDP run against the shim.
type dnsLoadResult struct {
	sent, admitted, replies int
	rate                    float64 // queries per second actually sent
	lat                     latencies
}

// runDNSLoad sends total queries at the per-tap rate through a shim on
// loopback and measures the send rate, admissions and reply latency.
func runDNSLoad(t *testing.T, qlog *QueryLogger, total int) dnsLoadResult {
	t.Helper()
	var admitted atomic.Int32
	backend := fakeUDPUpstream(t, func(q []byte) []byte {
		admitted.Add(1)
		return markedResponse('L')(q)
	})
	f := newDNSForwarder([]string{backend})
	if qlog != nil {
		f.qlog = qlog
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, &eniFacts{eniID: "eni-load", instanceID: "i-load"})
	defer func() { _ = pc.Close() }()

	client, err := net.Dial("udp", pc.LocalAddr().String())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	sentAt := make([]atomic.Int64, total)
	gotAt := make([]atomic.Int64, total)
	var replies atomic.Int32
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, maxDNSUDPSize)
		for {
			_ = client.SetReadDeadline(time.Now().Add(time.Second))
			n, err := client.Read(buf)
			if err != nil {
				return
			}
			if n < 2 {
				continue
			}
			if id := int(binary.BigEndian.Uint16(buf[:n])); id < total {
				gotAt[id].Store(time.Now().UnixNano())
				if replies.Add(1) == int32(total) {
					return
				}
			}
		}
	}()

	// Pace to the configured rate: each 1 ms tick catches up to the schedule.
	tick := time.NewTicker(time.Millisecond)
	q := make([]byte, len(testDNSQuery))
	copy(q, testDNSQuery)
	start := time.Now()
	for i := 0; i < total; {
		<-tick.C
		due := min(total, int(time.Since(start).Seconds()*float64(f.rate))+1)
		for ; i < due; i++ {
			binary.BigEndian.PutUint16(q, uint16(i))
			sentAt[i].Store(time.Now().UnixNano())
			_, _ = client.Write(q)
		}
	}
	elapsed := time.Since(start)
	tick.Stop()
	<-readDone

	res := dnsLoadResult{sent: total, admitted: int(admitted.Load()), rate: float64(total) / elapsed.Seconds()}
	for i := range total {
		if g := gotAt[i].Load(); g != 0 {
			res.lat = append(res.lat, time.Duration(g-sentAt[i].Load()))
		}
	}
	slices.Sort(res.lat)
	res.replies = len(res.lat)
	return res
}

// Logging on, with a queue that is full and never drains, must not cost the
// guest: at the per-tap rate the shim admits and answers every query, reply
// latency stays within the run-to-run spread, and every record is a counted drop.
func TestDNSForwarder_QueryLogUnderLoad(t *testing.T) {
	// A paced timing run needs an idle machine, so it runs on request only.
	if os.Getenv("SPINIFEX_DNS_LOAD_TEST") != "1" {
		t.Skip("paced load run; set SPINIFEX_DNS_LOAD_TEST=1 on an idle machine")
	}
	const total = dnsQueryRatePerTap // one second at the per-tap rate
	off1 := runDNSLoad(t, nil, total)
	off2 := runDNSLoad(t, nil, total)
	qlog := saturatedQueryLogger()
	on := runDNSLoad(t, qlog, total)
	require.Eventually(t, func() bool { return qlog.dropped.Load() >= uint64(on.admitted) }, 5*time.Second, 10*time.Millisecond)

	for name, r := range map[string]dnsLoadResult{"off#1": off1, "off#2": off2, "on": on} {
		t.Logf("logging %-5s rate=%.0f/s sent=%d admitted=%d replies=%d p50=%s p99=%s",
			name, r.rate, r.sent, r.admitted, r.replies, r.lat.pct(50), r.lat.pct(99))
		assert.GreaterOrEqualf(t, r.rate, 0.9*dnsQueryRatePerTap, "%s run must reach the per-tap rate", name)
		assert.Equalf(t, total, r.admitted, "%s run: the shim must admit every query", name)
		assert.Equalf(t, total, r.replies, "%s run: every query must be answered", name)
	}
	t.Logf("log queue=%d log drops=%d", len(qlog.ch), qlog.dropped.Load())
	assert.Equal(t, uint64(on.admitted), qlog.dropped.Load(), "the queue overflows: every record is a counted drop")
	assertWithinNoise(t, "UDP p50", off1.lat.pct(50), off2.lat.pct(50), on.lat.pct(50), time.Millisecond)
	assertWithinNoise(t, "UDP p99", off1.lat.pct(99), off2.lat.pct(99), on.lat.pct(99), 10*time.Millisecond)
}

// runTCPPipelined sends bursts of pipelined queries on one TCP session and
// returns the latency of each reply.
func runTCPPipelined(t *testing.T, qlog queryOffer, bursts, perBurst int) latencies {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &dns.Server{Listener: ln, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A 192.0.2.1")
		m.Answer = []dns.RR{rr}
		_ = w.WriteMsg(m)
	}), MaxTCPQueries: -1}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })

	f := newDNSForwarder([]string{ln.Addr().String()})
	f.qlog = qlog
	shimLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveTCP(shimLn, &eniFacts{eniID: "eni-load"})
	defer func() { _ = shimLn.Close() }()
	conn, err := net.Dial("tcp", shimLn.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	rd := bufio.NewReader(conn)

	var lat latencies
	sentAt := make([]time.Time, perBurst)
	for range bursts {
		var stream []byte
		for i := range perBurst {
			m := new(dns.Msg)
			m.SetQuestion("q.example.", dns.TypeA)
			m.Id = uint16(i)
			b, err := m.Pack()
			require.NoError(t, err)
			stream = binary.BigEndian.AppendUint16(stream, uint16(len(b)))
			stream = append(stream, b...)
		}
		now := time.Now()
		for i := range sentAt {
			sentAt[i] = now
		}
		_, err := conn.Write(stream)
		require.NoError(t, err)
		for range perBurst {
			var hdr [2]byte
			_, err := io.ReadFull(rd, hdr[:])
			require.NoError(t, err)
			msg := make([]byte, binary.BigEndian.Uint16(hdr[:]))
			_, err = io.ReadFull(rd, msg)
			require.NoError(t, err)
			lat = append(lat, time.Since(sentAt[binary.BigEndian.Uint16(msg)]))
		}
	}
	slices.Sort(lat)
	return lat
}

// Pipelined TCP queries with a full log queue get their replies as fast as
// with logging off: the tee observes a reply only after it is written.
func TestDNSForwarder_TCPQueryLogUnderLoad(t *testing.T) {
	// A paced timing run needs an idle machine, so it runs on request only.
	if os.Getenv("SPINIFEX_DNS_LOAD_TEST") != "1" {
		t.Skip("pipelined load run; set SPINIFEX_DNS_LOAD_TEST=1 on an idle machine")
	}
	const bursts, perBurst = 100, 100
	off1 := runTCPPipelined(t, nil, bursts, perBurst)
	off2 := runTCPPipelined(t, nil, bursts, perBurst)
	qlog := saturatedQueryLogger()
	on := runTCPPipelined(t, qlog, bursts, perBurst)
	require.Eventually(t, func() bool { return qlog.dropped.Load() == bursts*perBurst }, 5*time.Second, 10*time.Millisecond,
		"every pipelined query is paired with its reply and offered to the full queue")
	assert.Zero(t, qlog.untracked.Load(), "a burst below the pending limit is fully tracked")

	for name, l := range map[string]latencies{"off#1": off1, "off#2": off2, "on": on} {
		t.Logf("TCP logging %-5s replies=%d p50=%s p99=%s", name, len(l), l.pct(50), l.pct(99))
	}
	assertWithinNoise(t, "TCP p50", off1.pct(50), off2.pct(50), on.pct(50), time.Millisecond)
	assertWithinNoise(t, "TCP p99", off1.pct(99), off2.pct(99), on.pct(99), 10*time.Millisecond)
}
