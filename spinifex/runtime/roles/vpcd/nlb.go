package vpcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// keyVPCDNLB is the lease that picks the one vpcd that realizes NLB intents.
	keyVPCDNLB = "vpcd.nlb"

	// nlbPassInterval is how often the runner re-asserts every intent. It also
	// recovers from a watch gap.
	nlbPassInterval = 30 * time.Second

	nlbAppliedHistory = 1
)

// nlbOVN is what the runner needs from the Northbound client.
type nlbOVN interface {
	ApplyNLBIntents(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (ovn.NLBApplyResult, error)
	NLBOwnersByVPC(ctx context.Context) (map[string][]string, error)
	ReadNLBApplied(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (map[string]uint64, error)
	ReadNLBAbsent(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (map[string]bool, error)
	NLBMonitorPorts(ctx context.Context, vpcID, lbID string) (map[string]string, error)
	NLBProbePorts(ctx context.Context, vpcID string) ([]ovn.NLBProbePort, error)
	IncrementNBCfg(ctx context.Context) (int64, error)
}

var _ nlbOVN = (*ovn.LiveClient)(nil)

// nlbRunner keeps the Northbound NLB rows equal to the intents in KV. A pass
// reads every intent and writes only under a confirmed lease.
type nlbRunner struct {
	ovn nlbOVN
	js  jetstream.JetStream
	// confirm returns nil only while this node still holds the lease.
	confirm func(ctx context.Context) error
	// openWatch starts a watch on the intent keys.
	openWatch func(ctx context.Context) (jetstream.KeyWatcher, error)
	// listKeys lists the intent keys. It may answer from a lagging replica.
	listKeys func(ctx context.Context, kv jetstream.KeyValue) ([]string, error)
	// leaderGet reads one intent from the stream leader.
	leaderGet func(ctx context.Context, kv jetstream.KeyValue, key string) (jetstream.KeyValueEntry, error)
	// ticks fires a timed pass.
	ticks <-chan time.Time
	wake  chan struct{}
	// sb reads the Southbound monitor rows. It is nil when no Southbound
	// address is set; then no health is recorded.
	sb nlbSB
	// now is the clock of the health records. Nil means time.Now.
	now func() time.Time
	// sbDown is true after a pass found sb down, so the outage logs once.
	sbDown bool
	// probes plugs the probe ports of this node. Nil plugs none.
	probes *nlbProbes
	// prober checks the prober targets through the plugged probe ports. Nil checks none.
	prober *nlbProber

	mu            sync.Mutex
	watch         jetstream.KeyWatcher
	missingLogged bool
}

func newNLBRunner(o nlbOVN, js jetstream.JetStream, lease *kvsync.Lease, ticks <-chan time.Time, sb nlbSB) *nlbRunner {
	intents := kvstore.NewBucket(js, kvstore.Config{Name: networkv1.NLBIntentBucket, AttachOnly: true})
	return &nlbRunner{
		ovn:       o,
		js:        js,
		confirm:   confirmNLBLease(lease),
		openWatch: func(ctx context.Context) (jetstream.KeyWatcher, error) { return intents.Watch(ctx, ">") },
		listKeys:  func(ctx context.Context, kv jetstream.KeyValue) ([]string, error) { return kv.Keys(ctx) },
		leaderGet: leaderIntentGet(js),
		ticks:     ticks,
		wake:      make(chan struct{}, 1),
		sb:        sb,
	}
}

// leaderIntentGet reads one intent of kv from the stream leader.
func leaderIntentGet(js jetstream.JetStream) func(ctx context.Context, kv jetstream.KeyValue, key string) (jetstream.KeyValueEntry, error) {
	return func(ctx context.Context, kv jetstream.KeyValue, key string) (jetstream.KeyValueEntry, error) {
		return kvstore.LeaderKV(js, kv).Get(ctx, key)
	}
}

// confirmNLBLease confirms leadership at the stream leader for the current holding.
func confirmNLBLease(lease *kvsync.Lease) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		tok, ok := lease.Current()
		if !ok {
			return errors.New("lease not held")
		}
		return lease.ConfirmHeld(ctx, tok)
	}
}

// runNLBRealizer contends for the lease and runs the realizer until ctx ends.
// A nil sb records no health.
func runNLBRealizer(ctx context.Context, o nlbOVN, js jetstream.JetStream, lease *kvsync.Lease, sb *ovn.SBClient, probes *nlbProbes) {
	go kvsync.RunElection(ctx, lease, nil, nil)
	ticker := time.NewTicker(nlbPassInterval)
	defer ticker.Stop()
	var health nlbSB
	if sb != nil {
		health = sb
	}
	r := newNLBRunner(o, js, lease, ticker.C, health)
	if probes != nil {
		r.probes = probes
		r.prober = newNLBProber(func() {
			select {
			case r.wake <- struct{}{}:
			default:
			}
		})
		probeTicker := time.NewTicker(nlbProbeTick)
		defer probeTicker.Stop()
		go r.prober.run(ctx, probeTicker.C)
	}
	if sb != nil {
		sb.SetOnChange(func() {
			select {
			case r.wake <- struct{}{}:
			default:
			}
		})
	}
	r.run(ctx)
}

// run passes once, then at each watch update and each tick, until ctx ends.
func (r *nlbRunner) run(ctx context.Context) {
	defer r.stopWatch()
	r.pass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-r.ticks:
		}
		r.pass(ctx)
	}
}

// ensureWatch opens the watch when there is none. A failure is retried at the
// next pass.
func (r *nlbRunner) ensureWatch(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watch != nil || r.openWatch == nil {
		return
	}
	w, err := r.openWatch(ctx)
	if err != nil {
		slog.DebugContext(ctx, "vpcd NLB: intent watch not open, relying on timed passes", "err", err)
		return
	}
	r.watch = w
	go r.forward(ctx, w)
}

// forward turns each watch update into one pending wake.
func (r *nlbRunner) forward(ctx context.Context, w jetstream.KeyWatcher) {
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-w.Updates():
			if !ok {
				r.mu.Lock()
				if r.watch == w {
					r.watch = nil
				}
				r.mu.Unlock()
				return
			}
			if e == nil {
				continue
			}
			select {
			case r.wake <- struct{}{}:
			default:
			}
		}
	}
}

func (r *nlbRunner) stopWatch() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watch != nil {
		_ = r.watch.Stop()
		r.watch = nil
	}
}

// pass makes the Northbound rows match every intent. A VPC whose intents are
// not all known is left alone, so the prune never acts on a partial list.
func (r *nlbRunner) pass(ctx context.Context) {
	r.ensureWatch(ctx)
	r.checkSB(ctx)

	kv, err := r.js.KeyValue(ctx, networkv1.NLBIntentBucket)
	if err != nil {
		if errors.Is(err, jetstream.ErrBucketNotFound) {
			if !r.missingLogged {
				r.missingLogged = true
				slog.WarnContext(ctx, "vpcd NLB: intent bucket does not exist yet, nothing written", "bucket", networkv1.NLBIntentBucket)
			}
			return
		}
		slog.WarnContext(ctx, "vpcd NLB: open intent bucket failed, pass skipped", "err", err)
		return
	}
	r.missingLogged = false

	keys, err := r.listKeys(ctx, kv)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		slog.WarnContext(ctx, "vpcd NLB: list intent keys failed, pass skipped", "err", err)
		return
	}
	owners, err := r.ovn.NLBOwnersByVPC(ctx)
	if err != nil {
		slog.WarnContext(ctx, "vpcd NLB: read owned rows failed, pass skipped", "err", err)
		return
	}

	byVPC := make(map[string][]networkv1.NLBIntent)
	skip := make(map[string]bool)
	listed := make(map[string]bool, len(keys))
	slices.Sort(keys)
	for _, key := range keys {
		listed[key] = true
		in, err := r.readNLBIntent(ctx, kv, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "vpcd NLB: intent unreadable, its VPC is skipped", "key", key, "err", err)
			for vpc, ids := range owners {
				if slices.Contains(ids, key) {
					skip[vpc] = true
				}
			}
			continue
		}
		byVPC[in.VpcID] = append(byVPC[in.VpcID], in)
	}
	// A lagging replica may omit a key whose rows exist. Only the leader can
	// say that the load balancer is gone, so ask it before its VPC is pruned.
	for vpc, ids := range owners {
		for _, id := range ids {
			if listed[id] {
				continue
			}
			in, err := r.readNLBIntent(ctx, kv, id)
			switch {
			case errors.Is(err, jetstream.ErrKeyNotFound), errors.Is(err, jetstream.ErrInvalidKey):
			case err != nil:
				slog.WarnContext(ctx, "vpcd NLB: leader read of an owner failed, its VPC is skipped", "key", id, "err", err)
				skip[vpc] = true
			default:
				byVPC[in.VpcID] = append(byVPC[in.VpcID], in)
			}
		}
	}

	var entries []appliedEntry
	var probes []ovn.NLBProbePort
	hold := make(map[string]bool)
	vpcs := make(map[string]bool)
	for vpc := range byVPC {
		vpcs[vpc] = true
	}
	for vpc := range owners {
		vpcs[vpc] = true
	}
	for _, vpc := range slices.Sorted(maps.Keys(vpcs)) {
		if skip[vpc] {
			holdVPC(hold, owners[vpc], byVPC[vpc])
			continue
		}
		if err := r.confirm(ctx); err != nil {
			slog.DebugContext(ctx, "vpcd NLB: lease not confirmed, pass stopped", "err", err)
			r.dropProbes(ctx)
			return
		}
		got, ports, err := r.realize(ctx, vpc, byVPC[vpc])
		if err != nil {
			slog.WarnContext(ctx, "vpcd NLB: realize VPC failed", "vpc", vpc, "err", err)
			holdVPC(hold, owners[vpc], byVPC[vpc])
		}
		entries = append(entries, got...)
		probes = append(probes, ports...)
	}
	if len(probes) > 0 || r.probes.active() {
		if err := r.confirm(ctx); err != nil {
			slog.DebugContext(ctx, "vpcd NLB: lease not confirmed, probe ports removed", "err", err)
			r.dropProbes(ctx)
		} else {
			r.probes.sync(ctx, probes, hold)
			var live []networkv1.NLBIntent
			for _, vpc := range slices.Sorted(maps.Keys(byVPC)) {
				for _, in := range byVPC[vpc] {
					if !in.Deleting {
						live = append(live, in)
					}
				}
			}
			r.prober.set(proberTargets(live, r.probes.plugged()))
		}
	}
	if err := r.record(ctx, entries); err != nil {
		slog.WarnContext(ctx, "vpcd NLB: record applied generations failed", "err", err)
	}
}

// readNLBIntent reads and decodes one intent from the stream leader. An intent
// without a VPC cannot be placed, so it is an error as well.
func (r *nlbRunner) readNLBIntent(ctx context.Context, kv jetstream.KeyValue, key string) (networkv1.NLBIntent, error) {
	entry, err := r.leaderGet(ctx, kv, key)
	if err != nil {
		return networkv1.NLBIntent{}, err
	}
	in, err := networkv1.DecodeNLBIntent(entry.Value())
	if err != nil {
		return networkv1.NLBIntent{}, err
	}
	if in.VpcID == "" || in.LoadBalancerID == "" {
		return networkv1.NLBIntent{}, fmt.Errorf("intent %s has no VPC or load balancer ID", key)
	}
	return in, nil
}

// realize writes the rows of one VPC, reads them back and returns the applied
// generation of each load balancer whose rows match. A deleting intent gets no
// rows, so the same write removes what it left. Its absence is returned only
// after a read-back finds nothing of it.
func (r *nlbRunner) realize(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) ([]appliedEntry, []ovn.NLBProbePort, error) {
	start := time.Now()
	var live, deleting []networkv1.NLBIntent
	for _, in := range intents {
		if in.Deleting {
			deleting = append(deleting, in)
		} else {
			live = append(live, in)
		}
	}
	res, err := r.ovn.ApplyNLBIntents(ctx, vpcID, live)
	if err != nil {
		return nil, nil, fmt.Errorf("apply: %w", err)
	}
	if res.Created+res.Updated+res.Pruned > 0 {
		slog.InfoContext(ctx, "vpcd NLB: rows written", "vpc", vpcID,
			"created", res.Created, "updated", res.Updated, "pruned", res.Pruned,
			"took_ms", otelsetup.Millis(time.Since(start)))
	}
	if len(intents) == 0 {
		return nil, nil, nil
	}
	var entries []appliedEntry
	var applied map[string]uint64
	var gone []networkv1.NLBIntent
	if len(live) > 0 {
		var err error
		applied, err = r.ovn.ReadNLBApplied(ctx, vpcID, live)
		if err != nil {
			return nil, nil, fmt.Errorf("read back: %w", err)
		}
		for _, in := range live {
			if gen, ok := applied[in.LoadBalancerID]; ok {
				entries = append(entries, appliedEntry{vpc: vpcID, id: in.LoadBalancerID, generation: gen})
			}
		}
	}
	if len(deleting) > 0 {
		absent, err := r.ovn.ReadNLBAbsent(ctx, vpcID, deleting)
		if err != nil {
			return nil, nil, fmt.Errorf("read back absence: %w", err)
		}
		for _, in := range deleting {
			// The probe ports of this node go before the absence is recorded.
			if err := r.probes.removeLB(ctx, in.LoadBalancerID); err != nil {
				slog.WarnContext(ctx, "vpcd NLB: remove probe ports of a deleted NLB failed", "lbId", in.LoadBalancerID, "err", err)
				continue
			}
			if absent[in.LoadBalancerID] {
				entries = append(entries, appliedEntry{vpc: vpcID, id: in.LoadBalancerID, generation: in.Generation, absent: true})
				gone = append(gone, in)
			}
		}
	}
	if err := r.recordHealth(ctx, vpcID, live, applied, gone); err != nil {
		slog.WarnContext(ctx, "vpcd NLB: record target health failed", "vpc", vpcID, "err", err)
	}
	var ports []ovn.NLBProbePort
	if r.probes != nil && len(live) > 0 {
		if ports, err = r.ovn.NLBProbePorts(ctx, vpcID); err != nil {
			return entries, nil, fmt.Errorf("read probe ports: %w", err)
		}
	}
	return entries, ports, nil
}

// holdVPC adds the load balancers of a VPC that this pass did not realize, so
// their probe ports stay as they are.
func holdVPC(hold map[string]bool, owners []string, intents []networkv1.NLBIntent) {
	for _, id := range owners {
		hold[id] = true
	}
	for _, in := range intents {
		hold[in.LoadBalancerID] = true
	}
}

// dropProbes removes every probe port of this node after it lost the lease.
func (r *nlbRunner) dropProbes(ctx context.Context) {
	r.prober.reset()
	if err := r.probes.clear(ctx); err != nil {
		slog.WarnContext(ctx, "vpcd NLB: remove probe ports after lease loss failed", "err", err)
	}
}

// appliedEntry is one applied record to store.
type appliedEntry struct {
	vpc        string
	id         string
	generation uint64
	absent     bool
}

// record stores the applied records that differ from the stored ones. One
// increment of nb_cfg, made after the rows are committed, serves all of them.
// A failed increment records nb_cfg 0, which activates but never flushes, and
// a later pass retries the increment for that record.
func (r *nlbRunner) record(ctx context.Context, entries []appliedEntry) error {
	if len(entries) == 0 {
		return nil
	}
	kv, err := kvstore.GetOrCreateBucket(ctx, r.js, networkv1.NLBAppliedBucket, nlbAppliedHistory)
	if err != nil {
		return fmt.Errorf("open applied bucket: %w", err)
	}
	var errs []error
	var pending []appliedEntry
	retry := map[string]bool{}
	for _, e := range entries {
		entry, err := kv.Get(ctx, e.id)
		switch {
		case err == nil:
			if cur, derr := networkv1.DecodeNLBApplied(entry.Value()); derr == nil && cur.Generation == e.generation && cur.VpcID == e.vpc && cur.Absent == e.absent {
				if cur.NbCfg != 0 || e.absent {
					continue
				}
				retry[e.id] = true
			}
		case !errors.Is(err, jetstream.ErrKeyNotFound):
			errs = append(errs, fmt.Errorf("read applied %s: %w", e.id, err))
			continue
		}
		pending = append(pending, e)
	}
	if len(pending) == 0 {
		return errors.Join(errs...)
	}
	if err := r.confirm(ctx); err != nil {
		return errors.Join(append(errs, fmt.Errorf("lease not confirmed: %w", err))...)
	}
	nbCfg, err := r.ovn.IncrementNBCfg(ctx)
	if err != nil {
		nbCfg = 0
		for _, e := range pending {
			slog.WarnContext(ctx, "vpcd NLB: nb_cfg increment failed, applied generation recorded without nb_cfg", "lbId", e.id, "generation", e.generation, "err", err)
		}
	}
	for _, e := range pending {
		if nbCfg == 0 && retry[e.id] {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			return errors.Join(append(errs, fmt.Errorf("lease not confirmed: %w", err))...)
		}
		data, err := json.Marshal(networkv1.NLBApplied{
			FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: e.id, VpcID: e.vpc, Generation: e.generation, Absent: e.absent, NbCfg: nbCfg,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("encode applied %s: %w", e.id, err))
			continue
		}
		if _, err := kv.Put(ctx, e.id, data); err != nil {
			errs = append(errs, fmt.Errorf("write applied %s: %w", e.id, err))
			continue
		}
		slog.InfoContext(ctx, "vpcd NLB: generation applied", "lbId", e.id, "generation", e.generation, "absent", e.absent, "nb_cfg", nbCfg)
	}
	return errors.Join(errs...)
}
