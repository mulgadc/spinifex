package dhcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external/backoff"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/singleflight"
)

// renewJitter is the ± window applied to renewal timers to spread cluster-wide
// wake-ups and avoid piling DORA traffic on the upstream server.
const renewJitter = time.Second

// postExpiryBackoff is the cool-off applied after a re-DORA fails post
// lease expiry. Bounded — the manager keeps re-DORAing in the
// background until the server comes back.
const postExpiryBackoff = 30 * time.Second

// defaultAcquireSchedule is the per-attempt timeout schedule for the outer DORA
// backoff. Four attempts still ride out STP convergence on a freshly-up bridge,
// but the total is held under an AWS client's read timeout: botocore defaults to
// 60s and sends no retry token, so a ladder that outlasts it turns one
// AllocateAddress into two leases with no way to tell them apart.
var defaultAcquireSchedule = []time.Duration{4 * time.Second, 8 * time.Second, 12 * time.Second, 16 * time.Second}

// defaultAcquireBudget caps the wallclock for the full DORA loop. Sized to leave
// the daemon room to answer inside a 60s client read timeout, per the schedule.
const defaultAcquireBudget = 45 * time.Second

// gwLRPAcquireSchedule is the per-attempt ladder for purpose=gw-lrp. Longer than
// the default because no client is timing this DORA: AttachInternetGateway
// publishes vpc.igw-attach fire-and-forget and the allocator calls the manager
// in-process, so the read-timeout ceiling that bounds the EIP path does not
// apply. The two purposes split on that constraint, not only on cost of failure.
var gwLRPAcquireSchedule = []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second}

// gwLRPAcquireBudget caps the wallclock for a gw-lrp DORA loop, with room over
// the ladder for jitter. A lost gw-lrp lease costs the whole VPC its external
// gateway until a reconcile pass returns, so it is worth waiting out a stall an
// ENI or EIP acquire would rightly abandon.
const gwLRPAcquireBudget = 90 * time.Second

// acquireAttemptJitter is the ± window applied to each per-attempt
// timeout so concurrent acquires across vpcds don't synchronise.
const acquireAttemptJitter = time.Second

// ManagerConfig configures NewManager. Client and Store are required; Now is
// for tests. AcquireSchedule/AcquireBudget control the outer DORA backoff;
// zero values fall back to defaults.
type ManagerConfig struct {
	Client          Client
	Store           *Store
	Now             func() time.Time
	AcquireSchedule []time.Duration
	AcquireBudget   time.Duration
	// GatewayLRPAcquireSchedule/Budget override the outer DORA backoff for
	// purpose=gw-lrp only; zero values fall back to the gw-lrp defaults.
	GatewayLRPAcquireSchedule []time.Duration
	GatewayLRPAcquireBudget   time.Duration
	// IfaceIPs lists the IPs bound to a named interface; tests override.
	// Used to detect MAC-keyed upstream routers on interface-MAC pools.
	IfaceIPs func(iface string) ([]net.IP, error)
	// NodeName labels outbound option 12 so upstream lease tables group by the
	// host that took the lease. Defaults to the OS hostname.
	NodeName string
}

// Manager owns active DHCP leases in vpcd: one renewal goroutine per
// BOUND lease, KV persistence, and request/reply NATS subscribers for
// daemon-side acquire/release calls.
type Manager struct {
	client          Client
	store           *Store
	now             func() time.Time
	acquireSchedule []time.Duration
	acquireBudget   time.Duration
	gwLRPSchedule   []time.Duration
	gwLRPBudget     time.Duration
	ifaceIPs        func(iface string) ([]net.IP, error)
	nodeName        string

	sf singleflight.Group

	mu           sync.Mutex
	loops        map[string]*leaseLoop
	closed       bool
	parentCtx    context.Context
	parentCancel context.CancelFunc
	ipChangeHook IPChangeHook
	leaseOwner   LeaseOwner

	wg sync.WaitGroup
}

// IPChangeHook rebinds whatever the caller bound to a lease's old address
// after the lease came back on a different IP. A re-DORA following a NAK or an
// expiry is free to land anywhere in the server's pool, and the manager owns
// only the lease — not the datapath configured from it.
type IPChangeHook func(ctx context.Context, e Entry, oldIP net.IP) error

// leaseLoop is the handle stored in Manager.loops. Pointer-identity lets
// run() distinguish its own loop from a successor (e.g. re-acquired lease
// with the same client-id). done closes when run() exits so release can
// wait for an in-flight renewal Put to quiesce before deleting the KV entry.
type leaseLoop struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager constructs a Manager. Start must be called before
// adopt-style work fires; Subscribe must be called before NATS RPCs are
// answered.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	switch {
	case cfg.Client == nil:
		return nil, errors.New("dhcp manager: Client required")
	case cfg.Store == nil:
		return nil, errors.New("dhcp manager: Store required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	schedule := cfg.AcquireSchedule
	if len(schedule) == 0 {
		schedule = defaultAcquireSchedule
	}
	budget := cfg.AcquireBudget
	if budget <= 0 {
		budget = defaultAcquireBudget
	}
	gwSchedule := cfg.GatewayLRPAcquireSchedule
	if len(gwSchedule) == 0 {
		gwSchedule = gwLRPAcquireSchedule
	}
	gwBudget := cfg.GatewayLRPAcquireBudget
	if gwBudget <= 0 {
		gwBudget = gwLRPAcquireBudget
	}
	ifaceIPs := cfg.IfaceIPs
	if ifaceIPs == nil {
		ifaceIPs = defaultIfaceIPs
	}
	nodeName := cfg.NodeName
	if nodeName == "" {
		// A missing hostname only costs attribution, so it is not fatal.
		nodeName, _ = os.Hostname()
	}
	return &Manager{
		client:          cfg.Client,
		store:           cfg.Store,
		now:             now,
		acquireSchedule: schedule,
		acquireBudget:   budget,
		gwLRPSchedule:   gwSchedule,
		gwLRPBudget:     gwBudget,
		ifaceIPs:        ifaceIPs,
		nodeName:        nodeName,
		loops:           map[string]*leaseLoop{},
	}, nil
}

// SetIPChangeHook registers the datapath rebind callback. It is a setter rather
// than a ManagerConfig field because the managers that own the datapath are
// constructed after the DHCP manager is already running.
func (m *Manager) SetIPChangeHook(h IPChangeHook) {
	m.mu.Lock()
	m.ipChangeHook = h
	m.mu.Unlock()
}

// ipChange copies the hook under the lock so lease loops never invoke it while
// holding m.mu — a hook that calls back into the manager would deadlock.
func (m *Manager) ipChange() IPChangeHook {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ipChangeHook
}

// leaseHostname composes option 12 as "<node>-<client-id>". chaddr is a derived
// HashMAC and option 61 carries that same MAC, so without this the upstream
// lease table has no field identifying which physical host took the lease.
func (m *Manager) leaseHostname(clientID string) string {
	if m.nodeName == "" {
		return clientID
	}
	return m.nodeName + "-" + clientID
}

// leaseVendorClass tags option 60 with the node. Option 12 already carries the
// node, but it is unique per lease; this keeps one value per host so an upstream
// lease table can group on it directly.
func (m *Manager) leaseVendorClass() string {
	if m.nodeName == "" {
		return defaultVendorClass
	}
	return defaultVendorClass + "/" + m.nodeName
}

// Start scans the KV bucket and spawns a renewal goroutine per lease, re-issuing
// a RENEW to confirm the upstream binding (RFC 2131 INIT-REBOOT). Leases that
// expired while the manager was down get a loop too, which re-DORAs immediately.
// Repeated calls return an error.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("dhcp manager: closed")
	}
	if m.parentCtx != nil {
		m.mu.Unlock()
		return errors.New("dhcp manager: already started")
	}
	base, cancel := context.WithCancel(ctx)
	m.parentCtx = base
	m.parentCancel = cancel
	m.mu.Unlock()

	entries, err := m.store.List(ctx)
	if err != nil {
		return fmt.Errorf("list dhcp leases: %w", err)
	}
	now := m.now()
	for _, e := range entries {
		if e.Lease == nil {
			continue
		}
		expired := !e.Lease.ExpiresAt().After(now)
		if expired {
			// Deleting the entry here would strand whatever was configured from
			// it: the caller still holds the resource, so the datapath keeps
			// forwarding on an address nothing renews. The loop re-DORAs on its
			// first pass instead, and the IP change hook rebinds from there.
			slog.Warn("dhcp manager: lease expired while stopped; re-acquiring",
				"client_id", e.Lease.ClientID, "purpose", e.Purpose, "ip", e.Lease.IP)
		}
		// A reaffirm RENEW is pointless on a lease the server has already aged
		// out, and would only delay the re-DORA behind its timeout.
		m.spawnLoop(e, !expired)
	}
	return nil
}

// staleReleaseTimeout bounds the best-effort RELEASE sent for a lease this
// manager has stopped tracking. Adoption and renewal must not stall behind an
// unreachable server, so this is deliberately short.
const staleReleaseTimeout = 5 * time.Second

// releaseStaleUpstream returns a lease the manager no longer holds — expired, or
// superseded by a re-DORA onto a different address — to the server on a
// best-effort basis. Failure is logged and swallowed: the local entry is gone
// either way, and a lease persisted without raw offer/ack bytes cannot be
// reconstructed, so it is skipped rather than attempted and logged as an error.
// The server may already have rebound the address to someone else, in which case
// a conformant one drops a RELEASE whose chaddr does not match the binding.
func (m *Manager) releaseStaleUpstream(ctx context.Context, l *Lease) {
	if l == nil {
		return
	}
	if len(l.RawOffer) == 0 || len(l.RawACK) == 0 {
		slog.Warn("dhcp manager: stale lease has no raw offer/ack; cannot release, address stays bound upstream",
			"client_id", l.ClientID, "ip", l.IP)
		return
	}
	relCtx, cancel := context.WithTimeout(ctx, staleReleaseTimeout)
	defer cancel()
	if err := m.client.Release(relCtx, l); err != nil {
		slog.Warn("dhcp manager: release of stale lease failed; address may be stranded upstream",
			"client_id", l.ClientID, "ip", l.IP, "err", err)
		return
	}
	// A server drops a RELEASE whose chaddr does not match its binding, and says
	// nothing. The chaddr is logged so a still-bound address can be traced to a
	// mismatch rather than to a RELEASE that was never sent.
	slog.Info("dhcp manager: released stale lease upstream",
		"client_id", l.ClientID, "ip", l.IP, "chaddr", l.HWAddr.String())
}

// Stop cancels every renewal goroutine and waits for them to exit.
// Lease state stays in KV so the next vpcd boot adopts it.
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancel := m.parentCancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

// Subscribe registers NATS handlers under a per-AZ queue group so exactly
// one vpcd answers each request. Without a queue group all vpcds would DORA
// in parallel with the same chaddr, causing NAKs and lease leaks.
func (m *Manager) Subscribe(nc *nats.Conn) ([]*nats.Subscription, error) {
	if nc == nil {
		return nil, errors.New("dhcp manager: nats conn required")
	}
	queue := "vpcd-dhcp-workers"
	if az := m.store.AZ(); az != "" {
		queue = queue + "-" + az
	}
	type sub struct {
		topic   string
		handler nats.MsgHandler
	}
	subs := []sub{
		{TopicAcquire, m.handleAcquireMsg},
		{TopicRelease, m.handleReleaseMsg},
		{TopicDrain, m.handleDrainMsg},
	}
	var out []*nats.Subscription
	for _, s := range subs {
		ns, err := nc.QueueSubscribe(s.topic, queue, s.handler)
		if err != nil {
			for _, r := range out {
				_ = r.Unsubscribe()
			}
			return nil, fmt.Errorf("subscribe %s: %w", s.topic, err)
		}
		out = append(out, ns)
		slog.Info("dhcp manager: subscribed", "topic", s.topic, "queue", queue)
	}
	return out, nil
}

// spawnLoop registers and starts a renewal goroutine for entry.
// Replaces any pre-existing loop for the same client-id. reaffirm=true
// means do an immediate RENEW before sleeping for T1.
func (m *Manager) spawnLoop(e Entry, reaffirm bool) {
	m.mu.Lock()
	if m.closed || m.parentCtx == nil {
		m.mu.Unlock()
		return
	}
	if existing, ok := m.loops[e.Lease.ClientID]; ok {
		existing.cancel()
		delete(m.loops, e.Lease.ClientID)
	}
	loopCtx, cancel := context.WithCancel(m.parentCtx)
	loop := &leaseLoop{cancel: cancel, done: make(chan struct{})}
	m.loops[e.Lease.ClientID] = loop
	m.wg.Add(1)
	m.mu.Unlock()

	go m.run(loopCtx, loop, e, reaffirm)
}

func (m *Manager) run(ctx context.Context, self *leaseLoop, e Entry, reaffirm bool) {
	defer m.wg.Done()
	defer close(self.done)
	defer func() {
		m.mu.Lock()
		if cur, ok := m.loops[e.Lease.ClientID]; ok && cur == self {
			delete(m.loops, e.Lease.ClientID)
		}
		m.mu.Unlock()
	}()

	if reaffirm {
		if err := m.doRenew(ctx, &e); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			slog.Warn("dhcp manager: startup reaffirm failed; will retry at T1", "client_id", e.Lease.ClientID, "err", err)
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		now := m.now()
		expiry := e.Lease.ExpiresAt()
		if !expiry.After(now) {
			slog.Warn("dhcp manager: lease expired; attempting fresh DORA", "client_id", e.Lease.ClientID, "ip", e.Lease.IP)
			if err := m.doAcquire(ctx, &e); err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				slog.Warn("dhcp manager: re-DORA after expiry failed; backing off", "client_id", e.Lease.ClientID, "err", err)
				if backoff.Sleep(ctx, postExpiryBackoff) != nil {
					return
				}
			}
			continue
		}

		renewAt := e.Lease.RenewAt()
		rebindAt := e.Lease.RebindAt()
		next := renewAt
		switch {
		case !now.Before(renewAt) && now.Before(rebindAt):
			next = rebindAt
		case !now.Before(rebindAt):
			next = expiry
		}
		if !sleepUntil(ctx, m.now, next) {
			return
		}

		now = m.now()
		switch {
		case !now.Before(expiry):
			continue
		case !now.Before(rebindAt):
			if err := m.doRenew(ctx, &e); err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				slog.Warn("dhcp manager: rebind failed; waiting for expiry", "client_id", e.Lease.ClientID, "err", err)
			}
		default:
			if err := m.doRenew(ctx, &e); err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				slog.Warn("dhcp manager: renew failed; will retry at T2", "client_id", e.Lease.ClientID, "err", err)
			}
		}
	}
}

func (m *Manager) doAcquire(ctx context.Context, e *Entry) error {
	lease, err := m.acquireWithBackoff(ctx, e.Purpose, AcquireRequest{
		Bridge:      e.Lease.Bridge,
		ClientID:    e.Lease.ClientID,
		Hostname:    e.Lease.Hostname,
		VendorClass: e.Lease.VendorClass,
		HWAddr:      e.Lease.HWAddr,
		UseIfaceMAC: e.Lease.UseIfaceMAC,
	})
	if err != nil {
		return err
	}
	return m.applyLease(ctx, e, lease)
}

// applyLease persists a replacement lease for e and reconciles an address change.
// A re-DORA after a NAK or an expiry can return a different IP; the old address
// then has no renewer and no owner, so it is handed back and whatever was bound
// to it is told to follow. Without both halves each such event permanently burns
// one address: squatted by the datapath, renewed by nobody, released by nobody.
func (m *Manager) applyLease(ctx context.Context, e *Entry, fresh *Lease) error {
	old := e.Lease
	e.Lease = fresh
	if err := m.store.Put(ctx, *e); err != nil {
		return fmt.Errorf("persist lease: %w", err)
	}
	if old == nil || fresh == nil || old.IP.Equal(fresh.IP) {
		return nil
	}

	slog.Error("dhcp manager: lease IP changed mid-life; rebinding datapath",
		"client_id", fresh.ClientID, "purpose", e.Purpose, "old_ip", old.IP, "new_ip", fresh.IP)
	m.releaseStaleUpstream(ctx, old)

	hook := m.ipChange()
	if hook == nil {
		slog.Error("dhcp manager: no IP change hook registered; datapath still bound to the old address",
			"client_id", fresh.ClientID, "old_ip", old.IP, "new_ip", fresh.IP)
		return nil
	}
	// The new lease is held either way, so a failed rebind must not fail the
	// lease loop — dropping the lease here would strand the new address too.
	if err := hook(ctx, *e, old.IP); err != nil {
		slog.Error("dhcp manager: rebind to new lease IP failed; datapath still on the old address",
			"client_id", fresh.ClientID, "old_ip", old.IP, "new_ip", fresh.IP, "err", err)
	}
	return nil
}

// acquireBackoffFor returns the per-attempt ladder and wallclock budget for
// purpose. gw-lrp gets its own, longer pair; every other purpose shares the
// default one.
func (m *Manager) acquireBackoffFor(purpose string) ([]time.Duration, time.Duration) {
	if purpose == PurposeGatewayLRP {
		return m.gwLRPSchedule, m.gwLRPBudget
	}
	return m.acquireSchedule, m.acquireBudget
}

// acquireWithBackoff drives client.Acquire with per-attempt timeouts from
// purpose's schedule, capped by its budget. Jitter prevents synchronised wakes.
// ctx.Err() short-circuits; returns last error when all attempts fail.
func (m *Manager) acquireWithBackoff(ctx context.Context, purpose string, req AcquireRequest) (*Lease, error) {
	schedule, budget := m.acquireBackoffFor(purpose)
	if len(schedule) == 0 {
		return m.client.Acquire(ctx, req)
	}
	deadline := m.now().Add(budget)
	var lastErr error
	for i, base := range schedule {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		now := m.now()
		remaining := deadline.Sub(now)
		if remaining <= 0 {
			break
		}
		attempt := base + backoff.Jitter(acquireAttemptJitter)
		if attempt <= 0 {
			attempt = base
		}
		if attempt > remaining {
			attempt = remaining
		}

		attemptCtx, cancel := context.WithTimeout(ctx, attempt)
		lease, err := m.client.Acquire(attemptCtx, req)
		cancel()
		if err == nil {
			return lease, nil
		}
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
		slog.Warn("dhcp manager: acquire attempt failed",
			"client_id", req.ClientID, "purpose", purpose, "attempt", i+1, "of", len(schedule),
			"timeout_ms", otelsetup.Millis(attempt), "err", err)
	}
	if lastErr == nil {
		lastErr = errors.New("acquire budget exhausted before first attempt")
	}
	return nil, fmt.Errorf("acquire after %d attempts: %w", len(schedule), lastErr)
}

func (m *Manager) doRenew(ctx context.Context, e *Entry) error {
	renewed, err := m.client.Renew(ctx, e.Lease)
	if err != nil {
		return err
	}
	// A rebind is a broadcast REQUEST; the answering server is free to hand back
	// a different address, so this goes through the same reconcile as a re-DORA.
	if err := m.applyLease(ctx, e, renewed); err != nil {
		return err
	}
	return nil
}

func (m *Manager) handleAcquireMsg(msg *nats.Msg) {
	if msg.Reply == "" {
		slog.Warn("dhcp manager: acquire request missing reply subject; dropping")
		return
	}
	var req acquireWireRequest
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		respondAcquireErr(msg, fmt.Sprintf("decode acquire: %v", err))
		return
	}
	entry, err := m.handleAcquire(context.Background(), req)
	if err != nil {
		respondAcquireErr(msg, err.Error())
		return
	}
	body, mErr := json.Marshal(acquireWireReply{Lease: toWireLease(entry.Lease)})
	if mErr != nil {
		respondAcquireErr(msg, fmt.Sprintf("encode reply: %v", mErr))
		return
	}
	_ = msg.Respond(body)
}

func (m *Manager) handleReleaseMsg(msg *nats.Msg) {
	if msg.Reply == "" {
		slog.Warn("dhcp manager: release request missing reply subject; dropping")
		return
	}
	var req releaseWireRequest
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		respondReleaseErr(msg, fmt.Sprintf("decode release: %v", err))
		return
	}
	// A release must run to completion once started — the upstream DHCPRELEASE
	// and the KV delete have to stay paired — so it is not tied to a caller
	// deadline or to manager shutdown.
	ctx := context.Background()
	if req.ClientID == "" && req.IP != "" && req.OwnerENIID != "" {
		if err := m.releaseForOwner(ctx, req); err != nil {
			respondReleaseErr(msg, err.Error())
			return
		}
		_ = msg.Respond(emptyReleaseReply)
		return
	}
	clientID := req.ClientID
	if clientID == "" && req.IP != "" {
		entry, err := m.store.LookupByIP(ctx, req.PoolName, req.IP)
		switch {
		case err == nil:
			// An EIP's lease is the only thing holding the address — a DHCP
			// server promises nothing about handing it back — so a release made
			// for a departing interface must leave it renewing. Only the
			// address's own owner, which names no interface, may free it.
			if req.OwnerScoped && entry.Purpose == PurposeEIP {
				slog.Info("dhcp manager: release skip — address belongs to an Elastic IP allocation",
					"pool", req.PoolName, "ip", req.IP, "client_id", entry.Lease.ClientID)
				_ = msg.Respond(emptyReleaseReply)
				return
			}
			clientID = entry.Lease.ClientID
		case errors.Is(err, jetstream.ErrKeyNotFound):
			// Answering SUCCESS here told the caller the address was freed when
			// nothing went on the wire, so the upstream lease sat stranded and
			// silent. The code marks it terminal so a teardown caller stops and
			// records the strand instead of re-driving a release that can never
			// converge.
			slog.Warn("dhcp manager: release for untracked IP; nothing sent upstream", "pool", req.PoolName, "ip", req.IP)
			respondReleaseErrCode(msg, ReleaseCodeLeaseNotTracked,
				fmt.Sprintf("no tracked lease for ip %s in pool %q; upstream lease may be stranded", req.IP, req.PoolName))
			return
		default:
			respondReleaseErr(msg, fmt.Sprintf("lookup release ip: %v", err))
			return
		}
	}
	if err := m.handleRelease(ctx, clientID); err != nil {
		respondReleaseErr(msg, err.Error())
		return
	}
	_ = msg.Respond(emptyReleaseReply)
}

// handleAcquire is the idempotent acquire path. Concurrent requests for
// the same ClientID coalesce through singleflight so the upstream
// server sees exactly one DISCOVER even when handlers race.
func (m *Manager) handleAcquire(ctx context.Context, req acquireWireRequest) (*Entry, error) {
	if req.ClientID == "" {
		return nil, errors.New("client_id required")
	}
	result, err, _ := m.sf.Do(req.ClientID, func() (any, error) {
		return m.acquireLocked(ctx, req)
	})
	if err != nil {
		return nil, err
	}
	entry, ok := result.(*Entry)
	if !ok {
		return nil, errors.New("acquire: unexpected singleflight result")
	}
	return entry, nil
}

func (m *Manager) acquireLocked(ctx context.Context, req acquireWireRequest) (*Entry, error) {
	existing, err := m.store.Get(ctx, req.ClientID)
	switch {
	case err == nil:
		if existing != nil && existing.Lease != nil && existing.Lease.ExpiresAt().After(m.now()) {
			return existing, nil
		}
	case errors.Is(err, jetstream.ErrKeyNotFound):
		// fall through to fresh acquire
	default:
		return nil, fmt.Errorf("look up lease: %w", err)
	}

	hw, err := decodeHWAddr(req.HWAddr)
	if err != nil {
		return nil, err
	}
	hostname := req.Hostname
	if hostname == "" {
		hostname = m.leaseHostname(req.ClientID)
	}
	vendorClass := req.VendorClass
	if vendorClass == "" {
		vendorClass = m.leaseVendorClass()
	}
	lease, err := m.acquireWithBackoff(ctx, req.Purpose, AcquireRequest{
		Bridge:      req.Bridge,
		ClientID:    req.ClientID,
		Hostname:    hostname,
		VendorClass: vendorClass,
		HWAddr:      hw,
		UseIfaceMAC: req.UseIfaceMAC,
	})
	if err != nil {
		return nil, err
	}
	if req.UseIfaceMAC {
		if cerr := m.checkIfaceMACCollision(ctx, req.Bridge, req.ClientID, lease.IP); cerr != nil {
			if relErr := m.client.Release(ctx, lease); relErr != nil {
				slog.Warn("dhcp manager: release of colliding lease failed", "client_id", req.ClientID, "err", relErr)
			}
			return nil, cerr
		}
	}
	entry := Entry{Purpose: req.Purpose, PoolName: req.PoolName, VPCID: req.VPCID, Lease: lease}
	if err := m.store.Put(ctx, entry); err != nil {
		return nil, fmt.Errorf("persist new lease: %w", err)
	}
	m.spawnLoop(entry, false)
	return &entry, nil
}

// checkIfaceMACCollision detects upstream routers that key leases on MAC and
// ignore option 61: every interface-MAC client then ACKs the same IP. The
// ACK IP matching the interface's own address or another client-id's live
// lease is a hard error — the operator must switch the pool to a static range.
func (m *Manager) checkIfaceMACCollision(ctx context.Context, iface, clientID string, ip net.IP) error {
	if ip == nil {
		return nil
	}
	const advice = "the upstream router keys leases on MAC and ignores client-id; use source=\"static\" with a range outside its DHCP scope"
	if ips, err := m.ifaceIPs(iface); err == nil {
		for _, own := range ips {
			if own.Equal(ip) {
				return fmt.Errorf("dhcp manager: upstream leased %s to client %q but %s already owns that IP — %s", ip, clientID, iface, advice)
			}
		}
	}
	entries, err := m.store.List(ctx)
	if err != nil {
		slog.Warn("dhcp manager: lease list for MAC-collision check failed", "err", err)
		return nil
	}
	for _, e := range entries {
		if e.Lease == nil || e.Lease.ClientID == clientID || e.Lease.IP == nil {
			continue
		}
		if e.Lease.IP.Equal(ip) && e.Lease.ExpiresAt().After(m.now()) {
			return fmt.Errorf("dhcp manager: upstream leased %s to client %q but client %q already holds it — %s", ip, clientID, e.Lease.ClientID, advice)
		}
	}
	return nil
}

// defaultIfaceIPs lists the addresses bound to a named interface.
func defaultIfaceIPs(name string) ([]net.IP, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok {
			ips = append(ips, ipn.IP)
		}
	}
	return ips, nil
}

// DrainAll DHCPRELEASEs every lease in this vpcd's per-AZ store and deletes
// the KV records. Best-effort (per-lease failures logged, not fatal). Used on
// destructive teardown; Stop() preserves leases for adopt-on-reboot.
func (m *Manager) DrainAll(ctx context.Context) (int, error) {
	entries, err := m.store.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("list leases for drain: %w", err)
	}
	released := 0
	for _, e := range entries {
		if e.Lease == nil {
			continue
		}
		if relErr := m.handleRelease(ctx, e.Lease.ClientID); relErr != nil {
			slog.Warn("dhcp manager: drain release failed", "client_id", e.Lease.ClientID, "err", relErr)
			continue
		}
		released++
	}
	slog.Info("dhcp manager: drained leases", "released", released, "total", len(entries))
	return released, nil
}

func (m *Manager) handleDrainMsg(msg *nats.Msg) {
	if msg.Reply == "" {
		slog.Warn("dhcp manager: drain request missing reply subject; dropping")
		return
	}
	n, err := m.DrainAll(context.Background())
	reply := drainWireReply{Released: n}
	if err != nil {
		reply.Error = err.Error()
	}
	body, mErr := json.Marshal(reply)
	if mErr != nil {
		slog.Warn("dhcp manager: encode drain reply failed", "err", mErr)
		return
	}
	_ = msg.Respond(body)
}

// releaseForOwner frees the lease of the interface a release names, and only
// while that lease holds the requested address. Anything else is a success with
// nothing sent: the interface no longer has that address to give up.
func (m *Manager) releaseForOwner(ctx context.Context, req releaseWireRequest) error {
	// The leader answers: a lagging replica's "absent" would end the release
	// here with the lease still held and renewing.
	entry, err := m.store.LeaderGet(ctx, req.OwnerENIID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		slog.Info("dhcp manager: release skip — interface holds no lease",
			"pool", req.PoolName, "ip", req.IP, "owner_eni", req.OwnerENIID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up lease: %w", err)
	}
	if entry.Purpose == PurposeEIP {
		slog.Info("dhcp manager: release skip — address belongs to an Elastic IP allocation",
			"pool", req.PoolName, "ip", req.IP, "client_id", req.OwnerENIID)
		return nil
	}
	if !entryHolds(entry, req.PoolName, req.IP) {
		slog.Info("dhcp manager: release skip — interface holds a different address",
			"pool", req.PoolName, "ip", req.IP, "owner_eni", req.OwnerENIID,
			"held_pool", entry.PoolName, "held_ip", leaseIP(entry))
		return nil
	}
	return m.releaseEntry(ctx, req.OwnerENIID, entry)
}

// entryHolds reports whether entry is a lease for ip, in poolName when one is named.
func entryHolds(entry *Entry, poolName, ip string) bool {
	if poolName != "" && entry.PoolName != poolName {
		return false
	}
	return leaseIP(entry) == ip
}

func leaseIP(entry *Entry) string {
	if entry.Lease == nil || entry.Lease.IP == nil {
		return ""
	}
	return entry.Lease.IP.String()
}

func (m *Manager) handleRelease(ctx context.Context, clientID string) error {
	if clientID == "" {
		return errors.New("client_id required")
	}
	entry, err := m.store.Get(ctx, clientID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.Warn("dhcp manager: release for unknown client", "client_id", clientID)
			return nil
		}
		return fmt.Errorf("look up lease: %w", err)
	}
	return m.releaseEntry(ctx, clientID, entry)
}

// releaseEntry sends DHCPRELEASE for the lease in entry and deletes its record.
// The caller has already decided on this entry, so it is not read again.
func (m *Manager) releaseEntry(ctx context.Context, clientID string, entry *Entry) error {
	m.mu.Lock()
	loop, ok := m.loops[clientID]
	if ok {
		loop.cancel()
		delete(m.loops, clientID)
	}
	m.mu.Unlock()

	// Wait for the renewal goroutine to exit so any in-flight reaffirm/renew
	// Put has landed before we Delete; otherwise a late Put re-creates the
	// lease after drain, leaking a KV record.
	if ok {
		<-loop.done
	}

	if err := m.client.Release(ctx, entry.Lease); err != nil {
		slog.Warn("dhcp manager: client release failed; deleting KV entry anyway", "client_id", clientID, "err", err)
	} else if entry.Lease != nil {
		slog.Info("dhcp manager: released lease upstream",
			"client_id", clientID, "ip", entry.Lease.IP, "chaddr", entry.Lease.HWAddr.String())
	}
	return m.store.Delete(ctx, clientID)
}

// LoopCount returns the number of active renewal goroutines. Test
// hook; not part of the production surface.
func (m *Manager) LoopCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.loops)
}

// emptyReleaseReply is the pre-encoded successful release response;
// avoids repeatedly marshalling the same {} payload on the hot path.
var emptyReleaseReply = []byte(`{}`)

func respondAcquireErr(msg *nats.Msg, errMsg string) {
	body, err := json.Marshal(acquireWireReply{Error: errMsg})
	if err != nil {
		slog.Warn("dhcp manager: encode acquire error reply failed", "err", err)
		return
	}
	_ = msg.Respond(body)
}

func respondReleaseErr(msg *nats.Msg, errMsg string) {
	respondReleaseErrCode(msg, "", errMsg)
}

// respondReleaseErrCode answers with a machine-readable code alongside the
// message. code may be empty for failures the caller cannot act on specifically.
func respondReleaseErrCode(msg *nats.Msg, code, errMsg string) {
	body, err := json.Marshal(releaseWireReply{Error: errMsg, Code: code})
	if err != nil {
		slog.Warn("dhcp manager: encode release error reply failed", "err", err)
		return
	}
	_ = msg.Respond(body)
}

func decodeHWAddr(s string) (net.HardwareAddr, error) {
	if s == "" {
		return nil, nil
	}
	hw, err := net.ParseMAC(s)
	if err != nil {
		return nil, fmt.Errorf("parse hwaddr %q: %w", s, err)
	}
	return hw, nil
}

func sleepUntil(ctx context.Context, now func() time.Time, deadline time.Time) bool {
	d := deadline.Sub(now())
	if d > 0 {
		d += backoff.Jitter(renewJitter)
		if d < 0 {
			d = 0
		}
	} else {
		d = 0
	}
	return backoff.Sleep(ctx, d) == nil
}
