//go:build e2e

package harness

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// IPsecSAReadyTimeout covers one kernel acquire lifetime: strongSwan sets
// xfrm_acq_expires to 165 s, and a first initiation the peer rejects blocks
// any retry for that long.
const IPsecSAReadyTimeout = 200 * time.Second

// ipsecNodeConfigPath is the daemon config the cluster is provisioned with.
const ipsecNodeConfigPath = "/etc/spinifex/spinifex.toml"

// saWaitResult is the outcome of waitSAs: whether every leg came up by the
// deadline, how long that took, and each leg still missing an SA, marked
// unverified when its last probe could not read the node's state.
type saWaitResult struct {
	ready   bool
	elapsed time.Duration
	missing []string
}

// waitSAs polls each leg until all report an SA by the deadline, calling
// trigger on the missing legs between polls. Every probe, trigger and pause
// gets only the time left (at most 10 s), and nothing starts after expiry.
func waitSAs[L fmt.Stringer](legs []L, budget time.Duration, ready func(L, time.Duration) (bool, error),
	trigger func(L, time.Duration), now func() time.Time, pause func(time.Duration)) saWaitResult {
	start := now()
	deadline := start.Add(budget)
	up := make([]bool, len(legs))
	lastErr := make([]error, len(legs))
	var missing []int
	for {
		// Every leg is probed on every poll: an SA seen earlier may have gone.
		// Ready needs one complete poll; a leg cut off keeps its last result.
		complete := true
		for i := range legs {
			left := deadline.Sub(now())
			if left <= 0 {
				complete = false
				continue
			}
			up[i], lastErr[i] = ready(legs[i], min(10*time.Second, left))
		}
		missing = missing[:0]
		for i := range legs {
			if !up[i] {
				missing = append(missing, i)
			}
		}
		late := now().After(deadline)
		if len(missing) == 0 && complete && !late {
			return saWaitResult{ready: true, elapsed: now().Sub(start)}
		}
		if late || !deadline.After(now()) {
			break
		}
		for _, i := range missing {
			if left := deadline.Sub(now()); left > 0 {
				trigger(legs[i], min(10*time.Second, left))
			}
		}
		if left := deadline.Sub(now()); left > 0 {
			pause(min(2*time.Second, left))
		}
	}
	res := saWaitResult{elapsed: now().Sub(start)}
	for _, i := range missing {
		name := legs[i].String()
		if err := lastErr[i]; err != nil {
			name += fmt.Sprintf(" (unverified: %v)", err)
		}
		res.missing = append(res.missing, name)
	}
	if len(res.missing) == 0 {
		res.missing = []string{"every leg, ready only after the deadline"}
	}
	return res
}

// geneveOutReqid returns the reqid of the outbound policy for the Geneve src
// sends to dst (udp dport 6081). The policy for replies from src's own 6081
// shares both endpoints, so it must not count.
func geneveOutReqid(policies, src, dst string) (string, bool) {
	match := false
	for line := range strings.SplitSeq(policies, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if f[0] == "src" {
			match = len(f) >= 8 && strings.TrimSuffix(f[1], "/32") == src &&
				f[2] == "dst" && strings.TrimSuffix(f[3], "/32") == dst &&
				f[4] == "proto" && f[5] == "udp" && f[6] == "dport" && f[7] == "6081"
			continue
		}
		if !match {
			continue
		}
		if f[0] == "dir" && len(f) > 1 && f[1] != "out" {
			match = false
			continue
		}
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "reqid" {
				return f[i+1], true
			}
		}
	}
	return "", false
}

// hasLiveSA reports whether states holds an ESP SA from src to dst with the
// given reqid and a non-zero SPI. A larval acquire state has SPI zero.
func hasLiveSA(states, src, dst, reqid string) bool {
	match := false
	for line := range strings.SplitSeq(states, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if f[0] == "src" {
			match = len(f) >= 4 && f[1] == src && f[2] == "dst" && f[3] == dst
			continue
		}
		if !match || len(f) < 6 || f[0] != "proto" || f[1] != "esp" || f[2] != "spi" || f[4] != "reqid" {
			continue
		}
		spi, _, _ := strings.Cut(f[3], "(")
		rid, _, _ := strings.Cut(f[5], "(")
		if rid == reqid && strings.Trim(strings.TrimPrefix(spi, "0x"), "0") != "" {
			return true
		}
	}
	return false
}

// saLeg is one direction of a node pair: the Geneve self sends to peer.
type saLeg struct {
	self, peer           Node
	selfEncap, peerEncap string
}

func (l saLeg) String() string {
	return fmt.Sprintf("%s (%s) -> %s (%s)", l.self.Name, l.selfEncap, l.peer.Name, l.peerEncap)
}

// hubLegs returns one leg in each direction between hub and each distinct
// peer, skipping any peer that is hub. encap maps a node name to its endpoint.
func hubLegs(hub Node, peers []Node, encap map[string]string) []saLeg {
	var legs []saLeg
	seen := map[string]bool{hub.Name: true}
	for _, p := range peers {
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		legs = append(legs,
			saLeg{self: hub, peer: p, selfEncap: encap[hub.Name], peerEncap: encap[p.Name]},
			saLeg{self: p, peer: hub, selfEncap: encap[p.Name], peerEncap: encap[hub.Name]})
	}
	return legs
}

// xfrmStateMarker separates the policy and state listings in one probe.
const xfrmStateMarker = "=== xfrm state ==="

// legHasGeneveSA reports whether the leg's node holds a live outbound SA for
// the Geneve it sends to the peer. An error means the state was not read.
func legHasGeneveSA(ssh *PeerSSH, l saLeg, limit time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	raw, err := ssh.Run(ctx, l.self.Addr, fmt.Sprintf(
		"sudo ip xfrm policy list src %[1]s dst %[2]s dir out && echo '%[3]s' && "+
			"sudo ip xfrm state list src %[1]s dst %[2]s proto esp nokeys",
		l.selfEncap, l.peerEncap, xfrmStateMarker))
	if err != nil {
		return false, err
	}
	policies, states, _ := strings.Cut(string(raw), xfrmStateMarker)
	reqid, ok := geneveOutReqid(policies, l.selfEncap, l.peerEncap)
	return ok && hasLiveSA(states, l.selfEncap, l.peerEncap, reqid), nil
}

// triggerAcquire sends one UDP datagram from the node to the peer's Geneve
// port. It matches the same trap policy as Geneve, so the kernel raises an
// acquire without any guest traffic; the peer drops the payload.
func triggerAcquire(t *testing.T, ssh *PeerSSH, l saLeg, limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := fmt.Sprintf("bash -c 'echo x > /dev/udp/%s/6081'", l.peerEncap)
	if _, err := ssh.Run(ctx, l.self.Addr, cmd); err != nil {
		t.Logf("%s: acquire trigger: %v", l, err)
	}
}

// ipsecRequested reports whether the node was configured to run IPsec. An
// absent or unreadable key means requested. Keep the same as ipsecRequested
// in tests/e2e/multinode/ipsec_test.go.
func ipsecRequested(t *testing.T, ssh *PeerSSH, n Node) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := ssh.Run(ctx, n.Addr,
		"sudo grep -E '^[[:space:]]*ipsec_enabled' "+ipsecNodeConfigPath+" 2>/dev/null || true",
	)
	if err != nil {
		t.Logf("WARN: %s read ipsec_enabled from %s: %v — assuming requested (config default)", n.Name, ipsecNodeConfigPath, err)
		return true
	}
	value := ipsecEnabledValue(string(raw))
	Detail(t, "node", n.Name, "ipsec_enabled", value)
	return value != "false"
}

// ipsecEnabledValue returns the value of an `ipsec_enabled = ...` line without
// its TOML comment, so `false# lab` reads as false. An absent key gives "".
func ipsecEnabledValue(line string) string {
	value := strings.TrimSpace(line)
	if _, after, ok := strings.Cut(value, "="); ok {
		value = after
	}
	value, _, _ = strings.Cut(value, "#")
	if fields := strings.Fields(value); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// readEncapIP returns the node's Geneve tunnel endpoint, the address its IPsec
// SAs are keyed on. Keep the same as readEncapIP in tests/e2e/multinode.
func readEncapIP(t *testing.T, ssh *PeerSSH, n Node) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := ssh.Run(ctx, n.Addr, "sudo ovs-vsctl get Open_vSwitch . external_ids:ovn-encap-ip")
	if err != nil {
		t.Fatalf("%s read ovn-encap-ip: %v", n.Name, err)
	}
	ip := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if net.ParseIP(ip) == nil {
		t.Fatalf("%s ovn-encap-ip %q is not an IP address", n.Name, ip)
	}
	return ip
}

// crossHostLegs returns the legs between hub and its peers, or ok=false when
// any of those nodes opts out of IPsec. It records the skip.
func crossHostLegs(t *testing.T, ssh *PeerSSH, hub Node, peers []Node) ([]saLeg, bool) {
	t.Helper()
	nodes := append([]Node{hub}, peers...)
	for _, n := range nodes {
		if !ipsecRequested(t, ssh, n) {
			Detail(t, "ipsec_sa_wait", "skipped")
			return nil, false
		}
	}
	encap := make(map[string]string, len(nodes))
	for _, n := range nodes {
		if _, ok := encap[n.Name]; !ok {
			encap[n.Name] = readEncapIP(t, ssh, n)
		}
	}
	legs := hubLegs(hub, peers, encap)
	names := make([]string, len(legs))
	for i, l := range legs {
		names[i] = l.String()
	}
	Detail(t, "ipsec_sa_legs", strings.Join(names, "; "))
	return legs, true
}

// checkSAs runs the wait and reports the result. When a leg is still missing,
// it stops the test if fatal is set, so the caller's datapath check never runs
// and blames something else; otherwise it returns the missing legs.
func checkSAs[L fmt.Stringer](t testing.TB, fatal bool, legs []L, budget time.Duration,
	ready func(L, time.Duration) (bool, error), trigger func(L, time.Duration),
	now func() time.Time, pause func(time.Duration), report func(saWaitResult)) []string {
	t.Helper()
	res := waitSAs(legs, budget, ready, trigger, now, pause)
	report(res)
	if res.ready {
		return nil
	}
	if fatal {
		t.Fatalf("IPsec SA not established within %s for %s; the cross-host datapath was not tested",
			IPsecSAReadyTimeout, strings.Join(res.missing, "; "))
	}
	return res.missing
}

// crossHostSAs waits until hub and each peer hold the outbound SA for the
// Geneve they send each other. The budget covers setup too.
func crossHostSAs(t *testing.T, fatal bool, hub Node, peers []Node) []string {
	t.Helper()
	start := time.Now()
	ssh := NewPeerSSH()
	legs, ok := crossHostLegs(t, ssh, hub, peers)
	if !ok {
		return nil
	}
	return checkSAs(t, fatal, legs, IPsecSAReadyTimeout-time.Since(start),
		func(l saLeg, limit time.Duration) (bool, error) { return legHasGeneveSA(ssh, l, limit) },
		func(l saLeg, limit time.Duration) { triggerAcquire(t, ssh, l, limit) },
		time.Now, time.Sleep,
		func(res saWaitResult) {
			if res.ready {
				Detail(t, "ipsec_sa_wait", "ready", "ipsec_sa_ready_ms", time.Since(start).Milliseconds())
				return
			}
			Detail(t, "ipsec_sa_wait", "expired", "ipsec_sa_missing", strings.Join(res.missing, "; "))
		})
}

// WaitCrossHostSAs waits for the SAs between hub and each peer, so a later
// datapath budget times the datapath only. Returns the legs still missing.
func WaitCrossHostSAs(t *testing.T, hub Node, peers ...Node) []string {
	t.Helper()
	return crossHostSAs(t, false, hub, peers)
}

// RequireCrossHostSAs waits for the SAs between hub and each peer, and fails
// the test naming each missing leg when they do not come up.
func RequireCrossHostSAs(t *testing.T, hub Node, peers ...Node) {
	t.Helper()
	crossHostSAs(t, true, hub, peers)
}
