package vpcd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/sbdb"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

const nlbHealthHistory = 1

// sbRetryInterval is the wait between failed Southbound connect attempts.
const sbRetryInterval = 5 * time.Second

// nlbSB is what the runner needs from the Southbound client.
type nlbSB interface {
	Connected() bool
	ServiceMonitors(ctx context.Context) ([]sbdb.ServiceMonitor, error)
}

var _ nlbSB = (*ovn.SBClient)(nil)

// checkSB logs when the Southbound client goes down and when it is back. It
// logs once for each outage, not once for each pass.
func (r *nlbRunner) checkSB(ctx context.Context) {
	if r.sb == nil {
		return
	}
	switch up := r.sb.Connected(); {
	case !up && !r.sbDown:
		r.sbDown = true
		slog.WarnContext(ctx, "vpcd NLB: Southbound DB not connected, OVN-checked targets keep their recorded health")
	case up && r.sbDown:
		r.sbDown = false
		slog.InfoContext(ctx, "vpcd NLB: Southbound DB connected, target health is recorded again")
	}
}

func (r *nlbRunner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// monitorStatus maps the status of a Service_Monitor row. An absent status is
// not offline: OVN has not checked the target yet.
func monitorStatus(m *sbdb.ServiceMonitor) string {
	if m == nil || m.Status == nil {
		return networkv1.NLBTargetUnknown
	}
	switch *m.Status {
	case sbdb.ServiceMonitorStatusOnline:
		return networkv1.NLBTargetOnline
	case sbdb.ServiceMonitorStatusOffline, sbdb.ServiceMonitorStatusError:
		return networkv1.NLBTargetOffline
	}
	return networkv1.NLBTargetUnknown
}

type monitorKey struct {
	ip, lport string
	port      int
}

// buildHealth builds the health record of one applied intent. prev carries the
// time of each status that has not changed since the target was registered.
// Nil monitors means the Southbound is down: OVN-checked targets keep prev.
func (r *nlbRunner) buildHealth(ctx context.Context, vpcID string, in networkv1.NLBIntent, monitors map[monitorKey]*sbdb.ServiceMonitor, prev *networkv1.NLBHealth) (networkv1.NLBHealth, error) {
	var ports map[string]string
	if monitors != nil {
		var err error
		if ports, err = r.ovn.NLBMonitorPorts(ctx, vpcID, in.LoadBalancerID); err != nil {
			return networkv1.NLBHealth{}, fmt.Errorf("read monitor ports: %w", err)
		}
	}
	type targetKey struct {
		tg, ip string
		port   int
	}
	before := map[targetKey]networkv1.NLBTargetStatus{}
	if prev != nil {
		for _, t := range prev.Targets {
			before[targetKey{t.TargetGroupID, t.IP, t.Port}] = t
		}
	}
	now := r.clock().UTC()
	h := networkv1.NLBHealth{
		FormatVersion: networkv1.NLBHealthFormatVersion, LoadBalancerID: in.LoadBalancerID, VpcID: vpcID,
		Generation: in.Generation, Targets: []networkv1.NLBTargetStatus{},
	}
	for _, t := range in.HealthTargets {
		old, hasOld := before[targetKey{t.TargetGroupID, t.IP, t.Port}]
		hasOld = hasOld && !old.ObservedAt.Before(t.RegisteredAt)
		status := networkv1.NLBTargetUnknown
		switch {
		case t.Prober:
			status = r.prober.status(proberKey{in.LoadBalancerID, t.TargetGroupID, t.IP, t.Port})
		case monitors == nil:
			if hasOld {
				status = old.Status
			}
		case ports[t.IP] != "":
			status = monitorStatus(monitors[monitorKey{t.IP, ports[t.IP], t.Port}])
		}
		// The status is read after the registration, whatever the clocks say.
		observed := now
		if observed.Before(t.RegisteredAt) {
			observed = t.RegisteredAt
		}
		if hasOld && old.Status == status {
			observed = old.ObservedAt
		}
		h.Targets = append(h.Targets, networkv1.NLBTargetStatus{
			TargetGroupID: t.TargetGroupID, IP: t.IP, Port: t.Port, Status: status, ObservedAt: observed,
		})
	}
	slices.SortFunc(h.Targets, func(a, b networkv1.NLBTargetStatus) int {
		if c := strings.Compare(a.TargetGroupID, b.TargetGroupID); c != 0 {
			return c
		}
		if c := strings.Compare(a.IP, b.IP); c != 0 {
			return c
		}
		return a.Port - b.Port
	})
	return h, nil
}

// indexMonitors keys the TCP Service_Monitor rows by address, logical port and
// port. A row with no protocol counts as TCP.
func indexMonitors(rows []sbdb.ServiceMonitor) map[monitorKey]*sbdb.ServiceMonitor {
	out := make(map[monitorKey]*sbdb.ServiceMonitor, len(rows))
	for i := range rows {
		m := &rows[i]
		if m.Protocol != nil && *m.Protocol != "" && *m.Protocol != sbdb.ServiceMonitorProtocolTCP {
			continue
		}
		out[monitorKey{m.IP, m.LogicalPort, m.Port}] = m
	}
	return out
}

// recordHealth writes the health record of each applied live intent that
// differs from the stored one, and removes the record of each deleting intent
// whose absence is recorded. A failure here never touches the applied records.
// With the Southbound down, only intents with prober targets are written.
func (r *nlbRunner) recordHealth(ctx context.Context, vpcID string, live []networkv1.NLBIntent, applied map[string]uint64, gone []networkv1.NLBIntent) error {
	sbUp := r.sb != nil && r.sb.Connected()
	var wantWrite []networkv1.NLBIntent
	for _, in := range live {
		if gen, ok := applied[in.LoadBalancerID]; ok && gen == in.Generation && (sbUp || hasProberTarget(in)) {
			wantWrite = append(wantWrite, in)
		}
	}
	if len(wantWrite) == 0 && len(gone) == 0 {
		return nil
	}
	kv, err := kvstore.GetOrCreateBucket(ctx, r.js, networkv1.NLBHealthBucket, nlbHealthHistory)
	if err != nil {
		return fmt.Errorf("open health bucket: %w", err)
	}
	leader := kvstore.LeaderKV(r.js, kv)
	var errs []error
	if len(wantWrite) > 0 {
		var monitors map[monitorKey]*sbdb.ServiceMonitor
		if sbUp {
			rows, err := r.sb.ServiceMonitors(ctx)
			if err != nil {
				errs = append(errs, err)
				wantWrite = nil
			}
			monitors = indexMonitors(rows)
		}
		for _, in := range wantWrite {
			if err := r.writeHealth(ctx, kv, leader, vpcID, in, monitors); err != nil {
				if errors.Is(err, errLeaseLost) {
					return errors.Join(append(errs, err)...)
				}
				errs = append(errs, err)
			}
		}
	}
	for _, in := range gone {
		if err := r.confirm(ctx); err != nil {
			return errors.Join(append(errs, fmt.Errorf("%w: %w", errLeaseLost, err))...)
		}
		if err := kv.Delete(ctx, in.LoadBalancerID); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			errs = append(errs, fmt.Errorf("delete health %s: %w", in.LoadBalancerID, err))
		}
	}
	return errors.Join(errs...)
}

var errLeaseLost = errors.New("lease not confirmed")

func hasProberTarget(in networkv1.NLBIntent) bool {
	return slices.ContainsFunc(in.HealthTargets, func(t networkv1.NLBHealthTarget) bool { return t.Prober })
}

func (r *nlbRunner) writeHealth(ctx context.Context, kv, leader jetstream.KeyValue, vpcID string, in networkv1.NLBIntent, monitors map[monitorKey]*sbdb.ServiceMonitor) error {
	id := in.LoadBalancerID
	var prev *networkv1.NLBHealth
	var rev uint64
	var stored []byte
	switch entry, err := leader.Get(ctx, id); {
	case err == nil:
		rev, stored = entry.Revision(), entry.Value()
		if cur, derr := networkv1.DecodeNLBHealth(stored); derr == nil && cur.LoadBalancerID == id && cur.VpcID == vpcID {
			prev = &cur
		}
	case !errors.Is(err, jetstream.ErrKeyNotFound):
		return fmt.Errorf("read health %s: %w", id, err)
	}
	h, err := r.buildHealth(ctx, vpcID, in, monitors, prev)
	if err != nil {
		return fmt.Errorf("build health %s: %w", id, err)
	}
	data, err := json.Marshal(h)
	if err != nil {
		return fmt.Errorf("encode health %s: %w", id, err)
	}
	if bytes.Equal(data, stored) {
		return nil
	}
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("%w: %w", errLeaseLost, err)
	}
	if stored == nil {
		_, err = kv.Create(ctx, id, data)
	} else {
		_, err = kv.Update(ctx, id, data, rev)
	}
	switch {
	case err == nil:
		slog.InfoContext(ctx, "vpcd NLB: target health recorded", "lbId", id, "generation", h.Generation, "targets", len(h.Targets))
		return nil
	case kvstore.IsRevisionConflict(err):
		return nil
	}
	return fmt.Errorf("write health %s: %w", id, err)
}

// connectSBWithRetry connects until it succeeds or ctx ends. It logs once for
// each streak of failures.
func connectSBWithRetry(ctx context.Context, c *ovn.SBClient, every time.Duration) {
	logged := false
	for {
		err := c.Connect(ctx)
		if err == nil {
			return
		}
		if !logged {
			logged = true
			slog.WarnContext(ctx, "vpcd NLB: Southbound DB connect failed, retrying", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
