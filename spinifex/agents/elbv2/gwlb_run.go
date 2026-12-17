package elbv2

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

// Paths of the GWLB forwarder, which runs as `lb-agent gwlb`.
const (
	GWLBConfigPath = "/etc/spinifex/gwlb.json"
	GWLBPIDPath    = "/run/spinifex-gwlb.pid"
	gwlbCertDir    = "/etc/spinifex/gwlb-certs"
	gwlbSweepEvery = 10 * time.Second
	gwlbStatsEvery = time.Minute
)

type udpGENEVE struct{ conn *net.UDPConn }

func (u udpGENEVE) ReadFrom(buf []byte) (int, netip.AddrPort, error) {
	return u.conn.ReadFromUDPAddrPort(buf)
}

func (u udpGENEVE) WriteTo(b []byte, dst netip.AddrPort) error {
	_, err := u.conn.WriteToUDPAddrPort(b, dst)
	return err
}

// trunkHolder lets the trunk open after start, when the first config names it.
// trunkHolder is set once, while the GENEVE side already writes through it.
type trunkHolder struct{ t atomic.Pointer[packetTrunk] }

func (h *trunkHolder) ReadFrame(buf []byte) (int, uint16, error) { return h.t.Load().ReadFrame(buf) }
func (h *trunkHolder) WriteFrame(vlan uint16, frame []byte) error {
	t := h.t.Load()
	if t == nil {
		return errors.New("no trunk")
	}
	return t.WriteFrame(vlan, frame)
}

func loadGWLBConfig(path string) (GWLBConfig, error) {
	var cfg GWLBConfig
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// RunGWLBForwarder runs the forwarder until SIGTERM or SIGINT. SIGHUP reloads
// configPath. It runs as its own process so the agent supervises it as an engine.
func RunGWLBForwarder(configPath string) error {
	cfg, err := loadGWLBConfig(configPath)
	if err != nil {
		return err
	}
	src := netip.IPv4Unspecified()
	if cfg.SourceIP != "" {
		if src, err = netip.ParseAddr(cfg.SourceIP); err != nil {
			return fmt.Errorf("source address: %w", err)
		}
	}
	conn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(src, GENEVEPort)))
	if err != nil {
		return fmt.Errorf("listen GENEVE: %w", err)
	}
	defer conn.Close()

	trunk := &trunkHolder{}
	fwd := NewForwarder(NewFlowTable(time.Now, rand.Uint32), trunk, udpGENEVE{conn})
	errCh := make(chan error, 2)
	// A trunk that is not up yet is opened again on each sweep.
	openTrunkOnce := func(mac string) {
		if trunk.t.Load() != nil || mac == "" {
			return
		}
		t, err := openTrunk(mac)
		if err != nil {
			slog.Error("GWLB trunk unavailable", "err", err)
			return
		}
		trunk.t.Store(t)
		go func() { errCh <- fwd.serveFrames() }()
	}
	apply := func(next GWLBConfig) {
		cfg = next
		openTrunkOnce(cfg.TrunkMAC)
		fwd.Apply(cfg)
		slog.Info("GWLB config applied", "targets", len(cfg.Targets), "endpoints", len(cfg.Endpoints))
	}
	apply(cfg)
	go func() { errCh <- fwd.serveGENEVE() }()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	sweep := time.NewTicker(gwlbSweepEvery)
	defer sweep.Stop()
	stats := time.NewTicker(gwlbStatsEvery)
	defer stats.Stop()
	for {
		select {
		case sig := <-sigCh:
			if sig != syscall.SIGHUP {
				return nil
			}
			next, err := loadGWLBConfig(configPath)
			if err != nil {
				slog.Error("GWLB config reload failed; the last config stays", "err", err)
				continue
			}
			apply(next)
		case err := <-errCh:
			return fmt.Errorf("GWLB forwarder: %w", err)
		case <-sweep.C:
			openTrunkOnce(cfg.TrunkMAC)
			fwd.flows.Sweep()
		case <-stats.C:
			slog.Info("GWLB forwarder", "flows", fwd.flows.Len(), "toAppliance", fwd.Stats.ToAppliance.Load(),
				"toEndpoint", fwd.Stats.ToEndpoint.Load(), "dropped", fwd.Stats.Dropped.Load())
		}
	}
}

// reloadGWLB signals a running forwarder to re-read its config, or starts one.
func reloadGWLB(configPath, pidPath string, mayStart bool) error {
	if pid := readPID(pidPath); pid > 0 {
		return syscall.Kill(pid, syscall.SIGHUP)
	}
	if !mayStart {
		return errEngineNotRunning
	}
	if _, err := loadGWLBConfig(configPath); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find lb-agent: %w", err)
	}
	cmd := exec.Command(self, "gwlb", "-config", configPath)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start GWLB forwarder: %w", err)
	}
	// Reap it, so an exited forwarder is not seen alive as a zombie.
	go func() { _ = cmd.Wait() }()
	return os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600)
}
