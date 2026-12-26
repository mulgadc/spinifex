package guestmetadata

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// maxDNSUDPSize is the largest UDP DNS message the shim relays; EDNS0 clients
// advertise up to 4096, so the relay buffer must not truncate below that.
const maxDNSUDPSize = 4096

// dnsExchangeTimeout is how long a UDP attempt runs before the next backend is
// also tried, and bounds a TCP dial, so failover stays inside a guest's ~5s retry.
const dnsExchangeTimeout = 2 * time.Second

// dnsExchangeTotalTimeout bounds a UDP query across all attempts: above northstar's
// 5s upstream read, so a slow answer is relayed, and below glibc's 10s total.
const dnsExchangeTotalTimeout = 8 * time.Second

// dnsTCPSessionTimeout bounds a proxied TCP DNS session end-to-end.
const dnsTCPSessionTimeout = 30 * time.Second

// northstarResolverPort is northstar's unprivileged wildcard listener; the shim
// forwards there rather than the privileged node-WAN :53 bind, so it does not
// depend on that exception surviving.
const northstarResolverPort = "5300"

// dnsBackendCooldown is how long a backend stays deprioritised after a failed
// exchange, so a dead backend[0] stops costing every query a full timeout (H3).
const dnsBackendCooldown = 10 * time.Second

// dnsMaxInFlightPerTap caps concurrent in-flight exchanges on one tap's shim, so
// a flooding or broken guest cannot spawn unbounded goroutines inside vpcd (H2).
const dnsMaxInFlightPerTap = 256

// dnsQueryRatePerTap / dnsQueryBurstPerTap bound a single tap's sustained and
// burst query rate; a legitimate guest never approaches these, a flood is shed.
// The rate mirrors AWS Route 53 Resolver's 10,000 UDP-QPS-per-endpoint-IP quota
// (domains/dns.DefaultResolverQPSPerIP): the per-tap .253 shim is our
// resolver-endpoint analog, so this is the AWS-parity ceiling.
const (
	dnsQueryRatePerTap  = 10_000
	dnsQueryBurstPerTap = 20_000
)

// dnsListenFunc binds the per-tap DNS shim sockets — UDP and TCP on
// 169.254.169.253:53, scoped to the tap's endpoint device via SO_BINDTODEVICE.
// Swapped in tests to avoid the privileges and address a real endpoint needs.
type dnsListenFunc func(ctx context.Context, endpoint string) (net.PacketConn, net.Listener, error)

// dnsBackend is one northstar target with failure memory: after a failed
// exchange it is marked down until downUntil, so healthy backends are tried
// first and a dead one is skipped rather than timed out on every query (H3).
type dnsBackend struct {
	addr string
	mu   sync.Mutex
	down time.Time // deprioritised until this instant; zero => healthy
}

func (b *dnsBackend) healthy(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !now.Before(b.down)
}

func (b *dnsBackend) markDown(now time.Time, cooldown time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.down = now.Add(cooldown)
}

func (b *dnsBackend) markUp() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.down = time.Time{}
}

// dnsForwarder is the per-tap VPC DNS shim: a wire-level relay from the tap's
// 169.254.169.253:53 to the northstar backends, not a resolver. Queries are
// forwarded plainly; per-VPC identity tagging is reserved for private hosted zones.
type dnsForwarder struct {
	backends    []*dnsBackend // northstar targets, health-tried healthy-first
	timeout     time.Duration
	total       time.Duration // whole-query bound; every attempt still gets timeout
	cooldown    time.Duration // backend down-marking window (H3)
	maxInFlight int           // per-tap concurrency cap (H2)
	rate, burst int           // per-tap token-bucket query rate (H2)
	now         func() time.Time
	// qlog receives each answered query; nil when query logging is off.
	qlog queryOffer

	inFlight atomic.Int32 // open UDP attempts, for tests
}

func newDNSForwarder(targets []string) *dnsForwarder {
	backends := make([]*dnsBackend, len(targets))
	for i, t := range targets {
		backends[i] = &dnsBackend{addr: t}
	}
	return &dnsForwarder{
		backends:    backends,
		timeout:     dnsExchangeTimeout,
		total:       dnsExchangeTotalTimeout,
		cooldown:    dnsBackendCooldown,
		maxInFlight: dnsMaxInFlightPerTap,
		rate:        dnsQueryRatePerTap,
		burst:       dnsQueryBurstPerTap,
		now:         time.Now,
	}
}

// ordered returns the backends healthy-first (input order preserved within each
// group), so a backend in its cooldown window is tried only after every healthy
// one — the fix for backend[0]-down eating a timeout on every query (H3).
func (f *dnsForwarder) ordered(now time.Time) []*dnsBackend {
	healthy := make([]*dnsBackend, 0, len(f.backends))
	down := make([]*dnsBackend, 0, len(f.backends))
	for _, b := range f.backends {
		if b.healthy(now) {
			healthy = append(healthy, b)
		} else {
			down = append(down, b)
		}
	}
	return append(healthy, down...)
}

// serveUDP relays each datagram to the first responsive backend and writes the
// answer back to the querying guest. A per-tap token bucket sheds flood traffic
// and an in-flight semaphore caps concurrent exchanges, so one guest cannot
// exhaust vpcd (H2). eni names the tap's guest in the query log. Exits when
// the socket is closed.
func (f *dnsForwarder) serveUDP(pc net.PacketConn, eni *eniFacts) {
	sem := make(chan struct{}, f.maxInFlight)
	limiter := newTokenBucket(f.rate, f.burst, f.now)
	warns := &warnThrottle{every: f.cooldown, now: f.now}
	buf := make([]byte, maxDNSUDPSize)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Warn("IMDS: DNS shim UDP read failed", "err", err)
			}
			return
		}
		if !limiter.allow() {
			slog.Debug("IMDS: DNS shim UDP query rate-limited", "client", addr.String())
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			slog.Debug("IMDS: DNS shim UDP in-flight cap reached, dropping", "client", addr.String())
			continue
		}
		var at time.Time
		if f.qlog != nil {
			at = f.now()
		}
		query := make([]byte, n)
		copy(query, buf[:n])
		go func() {
			defer func() { <-sem }()
			resp, err := f.exchangeUDP(query)
			if err != nil {
				f.logAllBackendsFailed(warns, err)
				resp = servfail(query)
				if resp == nil {
					return
				}
			}
			if _, err := pc.WriteTo(resp, addr); err != nil && !errors.Is(err, net.ErrClosed) {
				slog.Debug("IMDS: DNS shim UDP reply write failed", "client", addr.String(), "err", err)
			}
			if f.qlog != nil {
				f.qlog.Offer(queryRecordInput{at: at, query: query, resp: resp, eni: eni, src: addr, transport: queryLogTransportUDP})
			}
		}()
	}
}

// exchangeUDP relays one query to the backends healthy-first. A backend that has
// not answered within the per-backend timeout stays open while the next is tried,
// and the first answer wins, so a slow but valid answer is relayed, not SERVFAILed.
func (f *dnsForwarder) exchangeUDP(query []byte) ([]byte, error) {
	backends := f.ordered(f.now())
	if len(backends) == 0 {
		return nil, errors.New("no DNS backends configured")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type result struct {
		i    int
		resp []byte
		err  error
	}
	results := make(chan result, len(backends))
	overall := time.Now().Add(f.total)
	started := make([]time.Time, len(backends))
	done := make([]bool, len(backends))
	next, open := 0, 0
	launch := func() {
		i := next
		started[i] = time.Now()
		deadline := started[i].Add(f.timeout)
		if overall.After(deadline) {
			deadline = overall
		}
		next++
		open++
		f.inFlight.Add(1)
		go func() {
			defer f.inFlight.Add(-1)
			resp, err := f.exchangeUDPOnce(ctx, backends[i].addr, query, deadline)
			results <- result{i: i, resp: resp, err: err}
		}()
	}

	launch()
	hop := time.NewTimer(f.timeout)
	defer hop.Stop()
	var lastErr error
	for open > 0 {
		select {
		case r := <-results:
			open--
			done[r.i] = true
			if r.err == nil {
				backends[r.i].markUp()
				for j := range next {
					if !done[j] && time.Since(started[j]) >= f.timeout {
						backends[j].markDown(f.now(), f.cooldown)
					}
				}
				return r.resp, nil
			}
			backends[r.i].markDown(f.now(), f.cooldown)
			lastErr = r.err
			if next < len(backends) {
				launch()
				hop.Reset(f.timeout)
			}
		case <-hop.C:
			if next < len(backends) {
				launch()
				hop.Reset(f.timeout)
			}
		}
	}
	return nil, lastErr
}

// exchangeUDPOnce runs one attempt until deadline; cancelling ctx closes its
// socket, so an attempt that lost the race does not outlive the query.
func (f *dnsForwarder) exchangeUDPOnce(ctx context.Context, target string, query []byte, deadline time.Time) ([]byte, error) {
	conn, err := net.DialTimeout("udp", target, f.timeout)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stop()
		_ = conn.Close()
	}()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, maxDNSUDPSize)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// warnThrottle admits one Warn per window. Each serveUDP owns one, so one tap's
// failing guest cannot hide another tap's failures.
type warnThrottle struct {
	mu    sync.Mutex
	next  time.Time
	every time.Duration
	now   func() time.Time
}

func (w *warnThrottle) allow() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if now.Before(w.next) {
		return false
	}
	w.next = now.Add(w.every)
	return true
}

// logAllBackendsFailed reports a SERVFAIL at Warn at most once per window per tap,
// so a guest flooding a dead backend cannot flood the log; the rest stay at Debug.
func (f *dnsForwarder) logAllBackendsFailed(warns *warnThrottle, err error) {
	if warns.allow() {
		slog.Warn("IMDS: DNS shim exchange failed on all backends", "backends", len(f.backends), "err", err)
		return
	}
	slog.Debug("IMDS: DNS shim exchange failed on all backends", "backends", len(f.backends), "err", err)
}

// serveTCP accepts guest TCP DNS sessions (truncated-response retries) and
// proxies each to the first dialable backend. A per-tap token bucket and
// in-flight semaphore bound accepts the same way serveUDP bounds datagrams (H2).
// Exits when the listener is closed.
func (f *dnsForwarder) serveTCP(ln net.Listener, eni *eniFacts) {
	sem := make(chan struct{}, f.maxInFlight)
	limiter := newTokenBucket(f.rate, f.burst, f.now)
	for {
		client, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Warn("IMDS: DNS shim TCP accept failed", "err", err)
			}
			return
		}
		if !limiter.allow() {
			slog.Debug("IMDS: DNS shim TCP session rate-limited", "client", client.RemoteAddr().String())
			_ = client.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			slog.Debug("IMDS: DNS shim TCP in-flight cap reached, dropping", "client", client.RemoteAddr().String())
			_ = client.Close()
			continue
		}
		go func() {
			defer func() { <-sem }()
			f.proxyTCP(client, eni)
		}()
	}
}

// proxyTCP relays one TCP DNS session byte-for-byte (length-prefixed framing
// passes through untouched), bounded by the session deadline. Backends are
// dialed healthy-first with the same down-marking as the UDP path (H3).
func (f *dnsForwarder) proxyTCP(client net.Conn, eni *eniFacts) {
	defer func() { _ = client.Close() }()
	_ = client.SetDeadline(time.Now().Add(dnsTCPSessionTimeout))

	var upstream net.Conn
	var lastErr error
	for _, b := range f.ordered(f.now()) {
		upstream, lastErr = net.DialTimeout("tcp", b.addr, f.timeout)
		if lastErr != nil {
			b.markDown(f.now(), f.cooldown)
			continue
		}
		b.markUp()
		break
	}
	if upstream == nil {
		slog.Debug("IMDS: DNS shim TCP dial failed on all backends", "err", lastErr)
		return
	}
	defer func() { _ = upstream.Close() }()
	_ = upstream.SetDeadline(time.Now().Add(dnsTCPSessionTimeout))

	// Closing both conns on first-direction exit (via the defers) unblocks the
	// other copy, so neither goroutine outlives the session.
	var toUpstream io.Writer = upstream
	var toClient io.Writer = client
	if f.qlog != nil {
		toUpstream, toClient = newTCPQueryTee(f, eni, client.RemoteAddr()).writers(upstream, client)
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(toUpstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(toClient, upstream)
		done <- struct{}{}
	}()
	<-done
}

// writeThenFrame writes each chunk to w first and only then reads it for
// complete DNS messages, so logging never delays the bytes it observes.
type writeThenFrame struct {
	w      io.Writer
	frames dnsFrameReader
}

func (t *writeThenFrame) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	_, _ = t.frames.Write(p[:n])
	return n, err
}

// frameThenWrite registers each complete DNS query before it writes the bytes
// upstream, so a reply that comes back at once still finds its query.
type frameThenWrite struct {
	w      io.Writer
	frames dnsFrameReader
}

func (t *frameThenWrite) Write(p []byte) (int, error) {
	_, _ = t.frames.Write(p)
	return t.w.Write(p)
}

// dnsFrameReader takes a copy of a TCP DNS byte stream and calls onMessage
// with each complete length-prefixed message. It never fails the copy.
type dnsFrameReader struct {
	buf       []byte
	onMessage func(msg []byte)
}

func (r *dnsFrameReader) Write(p []byte) (int, error) {
	r.buf = append(r.buf, p...)
	for len(r.buf) >= 2 {
		n := int(binary.BigEndian.Uint16(r.buf))
		if len(r.buf) < 2+n {
			break
		}
		msg := make([]byte, n)
		copy(msg, r.buf[2:2+n])
		r.buf = r.buf[2+n:]
		r.onMessage(msg)
	}
	if len(r.buf) == 0 {
		r.buf = nil
	}
	return len(p), nil
}

// tcpQueryTee pairs each TCP query with its answer by DNS ID on one session.
// At most maxPending queries wait for an answer; the logger counts the rest.
type tcpQueryTee struct {
	f          *dnsForwarder
	eni        *eniFacts
	src        net.Addr
	maxPending int
	mu         sync.Mutex
	pending    map[uint16]pendingTCPQuery
}

// pendingTCPQuery is a TCP query waiting for its answer, with its receive time.
type pendingTCPQuery struct {
	msg []byte
	at  time.Time
}

func newTCPQueryTee(f *dnsForwarder, eni *eniFacts, src net.Addr) *tcpQueryTee {
	return &tcpQueryTee{f: f, eni: eni, src: src, maxPending: f.maxInFlight, pending: make(map[uint16]pendingTCPQuery)}
}

// writers wraps the two relay directions: a query is registered before it is
// forwarded, and an answer is logged only after the guest has it.
func (t *tcpQueryTee) writers(upstream, client io.Writer) (toUpstream, toClient io.Writer) {
	return &frameThenWrite{w: upstream, frames: dnsFrameReader{onMessage: t.query}},
		&writeThenFrame{w: client, frames: dnsFrameReader{onMessage: t.answer}}
}

func (t *tcpQueryTee) query(msg []byte) {
	if len(msg) < 12 {
		return
	}
	at := t.f.now()
	id := binary.BigEndian.Uint16(msg)
	t.mu.Lock()
	_, dup := t.pending[id]
	track := dup || len(t.pending) < t.maxPending
	if track {
		t.pending[id] = pendingTCPQuery{msg: msg, at: at}
	}
	t.mu.Unlock()
	if !track {
		t.f.qlog.SkipQuery()
	}
}

func (t *tcpQueryTee) answer(msg []byte) {
	if len(msg) < 12 {
		return
	}
	id := binary.BigEndian.Uint16(msg)
	t.mu.Lock()
	q, ok := t.pending[id]
	delete(t.pending, id)
	t.mu.Unlock()
	if ok {
		t.f.qlog.Offer(queryRecordInput{at: q.at, query: q.msg, resp: msg, eni: t.eni, src: t.src, transport: queryLogTransportTCP})
	}
}

// tokenBucket is a per-tap query rate limiter (H2). It is not shared across taps
// — each serveUDP/serveTCP invocation owns one — so the limit is inherently
// per-tap. now is injected so tests drive refill deterministically.
type tokenBucket struct {
	limiter *rate.Limiter
	now     func() time.Time
}

// newTokenBucket returns a full bucket at burst capacity refilling at rate per
// second. A non-positive rate disables limiting: rate.Inf admits everything
// regardless of burst.
func newTokenBucket(perSecond, burst int, now func() time.Time) *tokenBucket {
	limit := rate.Limit(perSecond)
	if perSecond <= 0 {
		limit = rate.Inf
	}
	return &tokenBucket{limiter: rate.NewLimiter(limit, burst), now: now}
}

// allow consumes one token, reporting whether the query may proceed.
func (tb *tokenBucket) allow() bool {
	return tb.limiter.AllowN(tb.now(), 1)
}

// tapDNSBinder opens the DNS shim sockets — UDP and TCP bindIP:53 on the tap's
// endpoint via SO_BINDTODEVICE. Like the HTTP bind, no netns is involved: the
// endpoint owns the address, and the per-tap demux flow already steers guest
// queries here, so binding it lights up the reserved co-tenant slot.
func tapDNSBinder(bindIP string) dnsListenFunc {
	return func(ctx context.Context, endpoint string) (net.PacketConn, net.Listener, error) {
		lc := net.ListenConfig{Control: bindToDeviceControl(endpoint)}
		addr := net.JoinHostPort(bindIP, "53")
		pc, err := lc.ListenPacket(ctx, "udp4", addr)
		if err != nil {
			return nil, nil, err
		}
		ln, err := lc.Listen(ctx, "tcp4", addr)
		if err != nil {
			_ = pc.Close()
			return nil, nil, err
		}
		return pc, ln, nil
	}
}

// servfail rewrites a query header in place into a minimal SERVFAIL response, so
// a guest whose backends are all unreachable fails fast instead of waiting out
// its resolver timeout. Returns nil for runts that carry no DNS header.
func servfail(query []byte) []byte {
	if len(query) < 12 {
		return nil
	}
	resp := make([]byte, len(query))
	copy(resp, query)
	resp[2] = (query[2] & 0x79) | 0x80 // QR=1, keep Opcode+RD, clear AA/TC
	resp[3] = 0x82                     // RA=1, RCODE=SERVFAIL
	return resp
}
