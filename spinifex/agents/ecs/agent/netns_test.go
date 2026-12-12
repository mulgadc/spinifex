package agent

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNetRunner records every command and serves canned `ip -o link` output. A
// failOn substring forces the matching command to error so teardown paths run.
type fakeNetRunner struct {
	mu      sync.Mutex
	calls   [][]string
	linkOut string
	failOn  string
}

func (f *fakeNetRunner) Run(name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := append([]string{name}, args...)
	f.calls = append(f.calls, cmd)
	joined := strings.Join(cmd, " ")
	if f.failOn != "" && strings.Contains(joined, f.failOn) {
		return "", errors.New("boom: " + joined)
	}
	if strings.HasSuffix(joined, "ip -o link") {
		return f.linkOut, nil
	}
	return "", nil
}

func (f *fakeNetRunner) joined() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = strings.Join(c, " ")
	}
	return out
}

func (f *fakeNetRunner) sawAny(sub string) bool {
	for _, j := range f.joined() {
		if strings.Contains(j, sub) {
			return true
		}
	}
	return false
}

const linkWithENI = `1: lo: <LOOPBACK,UP> mtu 65536 ... link/loopback 00:00:00:00:00:00 ...
2: eth0: <BROADCAST,UP> mtu 1500 ... link/ether 52:54:00:aa:bb:cc ...
3: eth1: <BROADCAST,UP> mtu 1500 ... link/ether 52:54:00:de:ad:01 ...`

// withDHCPClients pins which DHCP clients the netns sees, so a test asserts the
// branch it names rather than whatever happens to be installed on the machine
// running it. Without this the DHCP step is host-dependent: an Alpine CI box and
// an Ubuntu dev box would exercise different code from the same test.
func withDHCPClients(n *taskNetns, present map[string]bool, scriptOK bool) {
	n.lookPath = func(f string) (string, error) {
		if present[f] {
			return "/sbin/" + f, nil
		}
		return "", errors.New("not found")
	}
	n.fileIsExec = func(string) bool { return scriptOK }
}

// newTestNetns defaults to the Alpine arrangement — udhcpc plus its config
// script — so the sequence assertions below keep describing that platform.
func newTestNetns(f *fakeNetRunner) *taskNetns {
	n := newTaskNetns(f)
	n.nicWait = 50 * time.Millisecond
	n.poll = 5 * time.Millisecond
	withDHCPClients(n, map[string]bool{"udhcpc": true}, true)
	return n
}

func TestNetns_FindNICByMAC(t *testing.T) {
	n := newTestNetns(&fakeNetRunner{linkOut: linkWithENI})
	iface, err := n.findNICByMAC("52:54:00:de:ad:01")
	if err != nil || iface != "eth1" {
		t.Fatalf("want eth1, got %q err=%v", iface, err)
	}
	if _, err := n.findNICByMAC("52:54:00:ff:ff:ff"); err == nil {
		t.Fatal("want error for absent mac")
	}
}

func TestNetns_SetupSequence(t *testing.T) {
	f := &fakeNetRunner{linkOut: linkWithENI}
	n := newTestNetns(f)
	path, err := n.Setup("t-001", "52:54:00:DE:AD:01")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if path != netnsPathFor("t-001") {
		t.Fatalf("want %q, got %q", netnsPathFor("t-001"), path)
	}
	hostIP, taskIP := credSubnet("t-001")
	hostVeth := credVethName("t-001")
	want := []string{
		"ip netns add ecs-t-001",
		"ip link set eth1 netns ecs-t-001",
		"nsenter --net=/var/run/netns/ecs-t-001 ip link set lo up",
		"nsenter --net=/var/run/netns/ecs-t-001 ip link set eth1 up",
		"nsenter --net=/var/run/netns/ecs-t-001 udhcpc -i eth1 -q -n",
		"ip link add " + hostVeth + " type veth peer name ecsc0 netns ecs-t-001",
		"ip addr add " + hostIP + "/30 dev " + hostVeth,
		"nsenter --net=/var/run/netns/ecs-t-001 ip addr add " + taskIP + "/30 dev ecsc0",
		"nsenter --net=/var/run/netns/ecs-t-001 ip route add 169.254.170.2/32 via " + hostIP,
	}
	for _, w := range want {
		if !f.sawAny(w) {
			t.Errorf("missing command %q in %v", w, f.joined())
		}
	}
}

func TestCredSubnet_UniquePer30(t *testing.T) {
	hostA, taskA := credSubnet("task-a")
	hostB, taskB := credSubnet("task-b")
	if hostA == hostB {
		t.Errorf("distinct tasks share a host IP: %s", hostA)
	}
	for _, ip := range []string{hostA, taskA, hostB, taskB} {
		if !strings.HasPrefix(ip, "169.254.17") {
			t.Errorf("cred IP %s outside 169.254.172.0/22", ip)
		}
	}
	// host and task ends of one task sit in the same /30 (differ in last octet).
	if hostA[:strings.LastIndexByte(hostA, '.')] != taskA[:strings.LastIndexByte(taskA, '.')] {
		t.Errorf("host %s and task %s not in same /30", hostA, taskA)
	}
}

func TestNetns_SetupNICNotFound(t *testing.T) {
	f := &fakeNetRunner{linkOut: linkWithENI}
	n := newTestNetns(f)
	if _, err := n.Setup("t-001", "52:54:00:00:00:99"); err == nil {
		t.Fatal("want timeout error for absent NIC")
	}
	if f.sawAny("netns add") {
		t.Error("should not create netns when NIC never appears")
	}
}

func TestNetns_SetupTearsDownOnStepFailure(t *testing.T) {
	f := &fakeNetRunner{linkOut: linkWithENI, failOn: "udhcpc"}
	n := newTestNetns(f)
	if _, err := n.Setup("t-001", "52:54:00:de:ad:01"); err == nil {
		t.Fatal("want error when udhcpc fails")
	}
	if !f.sawAny("ip netns del ecs-t-001") {
		t.Errorf("expected teardown after step failure, got %v", f.joined())
	}
}

// The image runs on two distributions with different DHCP clients, and picking
// the wrong one fails as an opaque "network setup failed" with the task stuck
// in STOPPED — `ip netns exec` exits 1, not 127, when it cannot exec the
// binary. Each branch is asserted so that misresolution is a test failure.
func TestNetns_DHCPStepPerPlatform(t *testing.T) {
	tests := []struct {
		name     string
		present  map[string]bool
		scriptOK bool
		want     string
		wantErr  bool
	}{
		{
			name:     "alpine: udhcpc with its config script",
			present:  map[string]bool{"udhcpc": true, "dhcpcd": true},
			scriptOK: true,
			want:     "nsenter --net=/var/run/netns/ecs-t-001 udhcpc -i eth1 -q -n",
		},
		{
			// Ubuntu ships no udhcpc at all — the case that broke awsvpc tasks.
			name:    "ubuntu: no udhcpc, falls back to dhcpcd",
			present: map[string]bool{"dhcpcd": true},
			want:    "nsenter --net=/var/run/netns/ecs-t-001 unshare --mount --propagation private sh -c " + dhcpcdIsolated + " sh eth1",
		},
		{
			// Debian/Ubuntu busybox ships the applet without the script, so
			// presence of the binary alone must not select it.
			name:     "udhcpc present but config script missing: still dhcpcd",
			present:  map[string]bool{"udhcpc": true, "dhcpcd": true},
			scriptOK: false,
			want:     "nsenter --net=/var/run/netns/ecs-t-001 unshare --mount --propagation private sh -c " + dhcpcdIsolated + " sh eth1",
		},
		{
			name:    "neither client: explicit error, not a silent bad command",
			present: map[string]bool{},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := newTestNetns(&fakeNetRunner{linkOut: linkWithENI})
			withDHCPClients(n, tc.present, tc.scriptOK)
			got, err := n.dhcpStep("ecs-t-001", "eth1")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error with no DHCP client, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("dhcpStep: %v", err)
			}
			if joined := strings.Join(got, " "); joined != tc.want {
				t.Errorf("want %q, got %q", tc.want, joined)
			}
		})
	}
}

// Two tasks can get the same interface name in turn. dhcpcd keys its control
// socket and lease file by that name, so each run needs its own state dirs, or
// the second run becomes a control command to the first and leases nothing.
func TestNetns_DHCPCDStateIsPrivatePerRun(t *testing.T) {
	mountRun := strings.Index(dhcpcdIsolated, "mount -t tmpfs")
	execAt := strings.Index(dhcpcdIsolated, "exec dhcpcd")
	if mountRun < 0 || execAt < mountRun {
		t.Fatalf("dhcpcd must start after its state dirs are remounted:\n%s", dhcpcdIsolated)
	}
	for _, dir := range []string{"/run/dhcpcd", "/var/lib/dhcpcd"} {
		if !strings.Contains(dhcpcdIsolated, dir) {
			t.Errorf("state dir %s is not made private", dir)
		}
	}
	if !strings.Contains(dhcpcdIsolated, " -L ") {
		t.Error("dhcpcd must not fall back to a link-local address")
	}
}

// A missing DHCP client must not leave the half-built netns behind for the next
// attempt to trip over, same as any other failed setup step.
func TestNetns_SetupTearsDownWhenNoDHCPClient(t *testing.T) {
	f := &fakeNetRunner{linkOut: linkWithENI}
	n := newTestNetns(f)
	withDHCPClients(n, map[string]bool{}, false)
	if _, err := n.Setup("t-001", "52:54:00:de:ad:01"); err == nil {
		t.Fatal("want error when no DHCP client is available")
	}
	if !f.sawAny("ip netns del ecs-t-001") {
		t.Errorf("expected teardown, got %v", f.joined())
	}
}

// On a container guest the task ENI is a veth, which a netns delete destroys;
// the ENI must go back to the host netns first, and lo and the credential veth stay.
func TestNetns_TeardownReturnsENIBeforeDelete(t *testing.T) {
	f := &fakeNetRunner{linkOut: `1: lo: <LOOPBACK,UP> mtu 65536 ... link/loopback 00:00:00:00:00:00 ...
2: ecsc0@if9: <BROADCAST,UP> mtu 1500 ... link/ether 0a:00:00:00:00:01 ...
3: eth1@if7: <BROADCAST,UP> mtu 9000 ... link/ether 52:54:00:de:ad:01 ...`}
	n := newTestNetns(f)
	if err := n.Teardown("t-001"); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	calls := f.joined()
	move := "nsenter --net=/var/run/netns/ecs-t-001 ip link set eth1 netns 1"
	moveAt, delAt := -1, -1
	for i, c := range calls {
		switch c {
		case move:
			moveAt = i
		case "ip netns del ecs-t-001":
			delAt = i
		}
		if strings.Contains(c, "set lo netns") || strings.Contains(c, "set ecsc0 netns") {
			t.Errorf("moved a link that is not a task ENI: %q", c)
		}
	}
	if moveAt < 0 || delAt < 0 || moveAt > delAt {
		t.Errorf("want %q before the netns delete, got %v", move, calls)
	}
}
