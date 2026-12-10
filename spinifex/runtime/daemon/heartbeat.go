package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
)

const heartbeatInterval = 10 * time.Second

// heartbeatRetry is how soon a failed heartbeat is sent again, so one is in
// flight soon after the store recovers or a new leader is elected.
const heartbeatRetry = 2 * time.Second

// startHeartbeat launches a goroutine that publishes this daemon's heartbeat
// to the cluster-state KV store every heartbeatInterval. It fires immediately
// on start, then repeats on a ticker. The goroutine exits when d.ctx is cancelled.
func (d *Daemon) startHeartbeat() {
	if d.jsManager == nil {
		slog.Warn("JetStream not initialized, skipping heartbeat")
		return
	}

	own := d.connectHeartbeat()

	go func() {
		// Fire immediately on startup
		var retry <-chan time.Time
		if !d.publishHeartbeat() {
			retry = time.After(heartbeatRetry)
		}

		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()

		for {
			select {
			case <-d.ctx.Done():
				slog.Info("Heartbeat goroutine stopping")
				return
			case <-retry:
				retry = nil
				if !d.publishHeartbeat() {
					retry = time.After(heartbeatRetry)
				}
			case <-ticker.C:
				if d.publishHeartbeat() {
					retry = nil
				} else if retry == nil {
					retry = time.After(heartbeatRetry)
				}
				// A dial that failed at start is tried again after each beat,
				// so a later stall cannot hold heartbeats on the shared connection.
				if !own {
					own = d.connectHeartbeat()
				}
			}
		}
	}()

	// The feature-level tick reads KV on the shared connection and can wait
	// seconds, so it runs on its own schedule and cannot delay a heartbeat.
	go func() {
		d.tickFeatureLevel()
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case <-ticker.C:
				d.tickFeatureLevel()
			}
		}
	}()

	slog.Info("Heartbeat started", "interval_ms", otelsetup.Millis(heartbeatInterval))
}

// publishHeartbeat builds and writes a heartbeat entry to KV, and reports
// whether the write was acknowledged.
func (d *Daemon) publishHeartbeat() bool {
	sent := time.Now()
	h := d.buildHeartbeat()
	if err := d.jsManager.WriteHeartbeat(h); err != nil {
		slog.Warn("Failed to publish heartbeat", "error", err)
		return false
	}
	d.rejoin.confirmed(sent)
	slog.Debug("Heartbeat published", "node", h.Node, "vms", h.VMCount)
	return true
}

// connectHeartbeat opens the heartbeat's own connection, to the daemon's
// server with the other nodes' servers kept to move to. It reports false when
// the dial failed, to be tried again; with no host there is nothing to dial.
func (d *Daemon) connectHeartbeat() bool {
	if d.config == nil || d.config.NATS.Host == "" {
		return true
	}
	var peers []string
	if d.clusterConfig != nil {
		peers = d.clusterConfig.NATSPeers(d.node)
	}
	nc, err := natsmsg.ConnectNATS(netaddr.DialTarget(d.config.NATS.Host), d.config.NATS.ACL.Token, d.config.NATS.CACert,
		natsmsg.WithPeers(peers...))
	if err != nil {
		slog.Warn("Heartbeat: no connection of its own, sharing the daemon's", "error", err)
		return false
	}
	if err := d.jsManager.SetHeartbeatConn(nc); err != nil {
		nc.Close()
		slog.Warn("Heartbeat: no connection of its own, sharing the daemon's", "error", err)
		return false
	}
	context.AfterFunc(d.ctx, nc.Close)
	return true
}

// buildHeartbeat constructs a Heartbeat from the daemon's current state.
// AvailableVCPU / AvailableMem retain "host - allocated" semantics for
// observability continuity; the daemon's reserve is surfaced separately
// so consumers can compute schedulable capacity.
func (d *Daemon) buildHeartbeat() *Heartbeat {
	totalVCPU, totalMem, reservedVCPU, reservedMem, allocVCPU, allocMem, _ := d.resourceMgr.GetResourceStats()

	vmCount := d.vmMgr.Count()

	return &Heartbeat{
		Node:          d.node,
		Epoch:         d.clusterConfig.Epoch,
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		Services:      d.config.GetServices(),
		VMCount:       vmCount,
		AllocatedVCPU: allocVCPU,
		AvailableVCPU: totalVCPU - allocVCPU,
		AllocatedMem:  allocMem,
		AvailableMem:  totalMem - allocMem,
		ReservedVCPU:  reservedVCPU,
		ReservedMem:   reservedMem,
		FeatureLevel:  d.advertisedFeatureLevel(),
	}
}
