//go:build e2e

package storagefault

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/tests/e2e/harness"
)

const (
	// gateOutageHold is how long the guest's own gate stays frozen. It spans
	// the 60s response header timeout of a request already on the frozen gate,
	// so a stall that only ends at that timeout is seen.
	gateOutageHold = 180 * time.Second

	// gateMaxWriteGap bounds the longest wait between two completed guest
	// writes across the outage. Rollover is meant to take seconds.
	gateMaxWriteGap = 30 * time.Second

	// progressLog is where the guest writer records the time of each completed
	// write. It is on tmpfs, so writing it never waits for the volume.
	progressLog = "/tmp/gate-progress.log"
	progressPID = "/tmp/gate-progress.pid"
	progressErr = "/tmp/gate-progress.err"

	// progressStartWait bounds the wait for the writer's first completed
	// write, before any fault: without one, the outage measures nothing.
	progressStartWait = 90 * time.Second

	// gateRolloverLog is the line viperblock writes when it leaves a gate, and
	// gateTookOverLog the line for the first PUT a fallback gate served.
	gateRolloverLog = "S3 gate unavailable, rolling over"
	gateTookOverLog = "S3 gate took over"

	// gateListPath is where the daemon renders the peer gate list.
	gateListPath = "/run/spinifex/s3gates/predastore-gates.json"

	// midFaultFile is written and fsynced while the gate is frozen, and
	// verified after the thaw.
	midFaultFile = faultMount + "/mid-fault.dat"

	// viperblockUnit runs every nbdkit on a host; nbdkit logs to its journal.
	viperblockUnit = "spinifex-viperblock"
)

// TestGuestRidesThroughLocalGateOutage freezes predastore on the guest's own
// host only, while the guest writes, and requires the guest to keep writing
// through a peer gate with no fence and no lease change.
func TestGuestRidesThroughLocalGateOutage(t *testing.T) {
	fix := requireStorageFaultFixture(t)
	if len(fix.Cluster.Nodes) < 3 {
		t.Skipf("a %d-node cluster has no peer gate that can serve with one host frozen", len(fix.Cluster.Nodes))
	}
	requireNoneFrozen(t, fix)

	instanceID, tgt := ensureFaultInstance(t, fix)
	hostNode := harness.InstanceHostingNode(t, fix.Cluster, instanceID)
	if hostNode == nil {
		t.Fatalf("cannot identify the node hosting %s", instanceID)
	}

	az := harness.DiscoverDefaultAZ(t, fix.Harness)
	volID := harness.EnsureVolume(t, fix.Harness, az, faultVolumeSizeGiB)
	before := harness.GuestDiskSet(t, tgt)
	harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, faultDevice)
	dev := harness.WaitForNewGuestDisk(t, tgt, before, 90*time.Second)
	t.Cleanup(func() { harness.DetachVolumeWait(t, fix.AWS, volID) })

	prepareWorkloadFilesystem(t, tgt, dev)
	quiesceWorkload(t, tgt)
	t.Cleanup(func() { bestEffort(tgt, fmt.Sprintf("sudo kill $(cat %s) 2>/dev/null; true", progressPID)) })

	harness.Detail(t, "instance", instanceID, "volume", volID, "guest_device", dev, "host_node", hostNode.Name,
		"gate_list", hostFile(t, fix, *hostNode, gateListPath))

	harness.Step(t, "writing the %d MiB verifiable region and flushing it", verifyMiB)
	digest := writeVerifiableRegion(t, tgt)

	loadRuntime := loadSettle + progressStartWait + gateOutageHold + recoverySettle
	harness.Step(t, "starting sustained load and a progress writer for %s", loadRuntime)
	startLoad(t, tgt, loadRuntime)
	startProgressWriter(t, tgt, loadRuntime)
	time.Sleep(loadSettle)
	if !loadRunning(t, tgt) {
		t.Fatalf("the load exited before the fault: %s", loadLogTail(t, tgt))
	}
	requireProgress(t, tgt)
	leaseBefore := requireLease(t, fix, volID)

	frozen := []harness.Node{*hostNode}
	harness.Step(t, "freezing predastore on %s, the guest's own host, for %s", hostNode.Name, gateOutageHold)
	freezeStart := time.Now()
	freezePredastore(t, fix, frozen)
	midDigest := observeGateOutage(t, fix, instanceID, tgt)
	freezeEnd := time.Now()
	thawPredastore(t, fix, frozen)

	gap := maxProgressGap(t, tgt, freezeStart, freezeEnd)
	harness.Detail(t, "max_write_gap", gap.String(), "bound", gateMaxWriteGap.String())
	if gap > gateMaxWriteGap {
		t.Errorf("guest writes stopped for %s while only its own gate was frozen; the bound is %s", gap, gateMaxWriteGap)
	}

	if state := instanceStateOf(fix, instanceID); state != "running" {
		t.Errorf("instance %s is %q after the local gate outage, want running", instanceID, state)
	}
	requireLeaseUnchanged(t, fix, volID, leaseBefore)
	requireGateLogged(t, fix, *hostNode, volID, freezeStart, freezeEnd, gateRolloverLog)
	requireGateLogged(t, fix, *hostNode, volID, freezeStart, freezeEnd, gateTookOverLog)

	console, consoleErr := harness.InstanceConsole(fix.AWS, instanceID)
	if consoleErr != nil {
		t.Logf("console unavailable (guest evidence only): %v", consoleErr)
	}
	kernel, err := harness.GuestExecTimeout(tgt, "sudo dmesg", guestAnswerBound)
	if err != nil {
		t.Fatalf("collect the guest kernel log after the outage: %v\n%s", err, kernel)
	}
	assertNoCorruption(t, console+"\n"+kernel, instanceID, fix)
	assertStillWritable(t, tgt, dev)
	assertWorkloadIntegrity(t, tgt, digest)

	harness.Step(t, "reopening the volume and verifying the file written during the outage")
	reattachVolume(t, fix, tgt, volID, instanceID)
	assertMidFaultFile(t, tgt, midDigest)
}

// reattachVolume stops the load, detaches the volume so its engine closes,
// and attaches and mounts it again, so later reads come from a fresh open.
func reattachVolume(t *testing.T, fix *Fixture, tgt harness.SSHTarget, volID, instanceID string) {
	t.Helper()
	bestEffort(tgt, fmt.Sprintf("sudo kill $(cat %s) $(cat %s) 2>/dev/null; sudo pkill -x dd 2>/dev/null; true", loadPID, progressPID))
	for range 15 {
		if !loadRunning(t, tgt) && !pidAlive(tgt, progressPID) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if out, err := harness.GuestExecTimeout(tgt, "sync && sudo umount "+faultMount, 3*time.Minute); err != nil {
		t.Fatalf("unmount before reopen: %v\n%s", err, out)
	}
	harness.DetachVolumeWait(t, fix.AWS, volID)
	before := harness.GuestDiskSet(t, tgt)
	harness.AttachVolumeWait(t, fix.AWS, volID, instanceID, faultDevice)
	dev := harness.WaitForNewGuestDisk(t, tgt, before, 90*time.Second)
	if out, err := harness.GuestExecTimeout(tgt, fmt.Sprintf("sudo mount /dev/%s %s", dev, faultMount), 3*time.Minute); err != nil {
		t.Fatalf("mount after reopen: %v\n%s", err, out)
	}
}

// progressLoop writes and fsyncs a small file on the volume, then reads back
// the verifiable region uncached, and records the time once both complete.
// A failed step is named on stderr, which the writer keeps in progressErr.
// The read drops the file's cached pages first, so it reaches the volume; it
// does not use O_DIRECT, which the guest's block device refuses.
func progressLoop(runtime time.Duration) string {
	return fmt.Sprintf(
		"echo $$ > %s; end=$(( $(date +%%s) + %d )); i=0; "+
			"while [ \"$(date +%%s)\" -lt $end ]; do "+
			"if ! dd if=/dev/urandom of=%s/progress.$((i%%8)) bs=1M count=4 oflag=direct conv=fsync status=none; then echo \"write $i failed\" >&2; "+
			"elif ! { dd if=%[4]s iflag=nocache count=0 status=none && dd if=%[4]s of=/dev/null bs=1M count=16 skip=$(( (i*16) %% %[5]d )) status=none; }; then echo \"read $i failed\" >&2; "+
			"else date +%%s.%%N >> %[6]s; fi; i=$((i+1)); done",
		progressPID, int(runtime.Seconds()), faultMount, verifyFile, verifyMiB, progressLog)
}

// startProgressWriter runs the writer as the login user, not through sudo:
// the mount is world-writable, and a detached sudo child depends on how the
// image's sudo handles the session ending.
func startProgressWriter(t *testing.T, tgt harness.SSHTarget, runtime time.Duration) {
	t.Helper()
	cmd := fmt.Sprintf("sudo rm -f %s %s %s; setsid nohup bash -c '%s' >%s 2>&1 </dev/null &",
		progressPID, progressLog, progressErr, progressLoop(runtime), progressErr)
	if out, err := harness.GuestExec(tgt, cmd); err != nil {
		t.Fatalf("start progress writer: %v\n%s", err, out)
	}
}

// requireProgress waits for the writer's first completed write, so a writer
// that never ran fails here with its own errors instead of as an outage.
func requireProgress(t *testing.T, tgt harness.SSHTarget) {
	t.Helper()
	deadline := time.Now().Add(progressStartWait)
	for time.Now().Before(deadline) {
		if strings.Contains(bestEffort(tgt, fmt.Sprintf("test -s %s && echo STARTED", progressLog)), "STARTED") {
			return
		}
		time.Sleep(rootWritePoll)
	}
	t.Fatalf("the progress writer completed no write in %s before the fault (alive=%t):\n%s",
		progressStartWait, pidAlive(tgt, progressPID),
		bestEffort(tgt, fmt.Sprintf("tail -n 20 %s; ls -la %s /tmp", progressErr, faultMount)))
}

// maxProgressGap returns the longest wait between completed writes inside the
// freeze window, counting the edges of the window as well.
func maxProgressGap(t *testing.T, tgt harness.SSHTarget, from, to time.Time) time.Duration {
	t.Helper()
	var out string
	var err error
	for range 6 {
		out, err = harness.GuestExecTimeout(tgt, "cat "+progressLog, 30*time.Second)
		if err == nil {
			break
		}
		time.Sleep(guestAnswerPoll)
	}
	if err != nil {
		t.Fatalf("read the progress log: %v\n%s", err, out)
	}
	return largestGap(parseProgress(out), from, to)
}

func parseProgress(out string) []time.Time {
	var stamps []time.Time
	for line := range strings.SplitSeq(out, "\n") {
		secs, frac, _ := strings.Cut(strings.TrimSpace(line), ".")
		sec, err := strconv.ParseInt(secs, 10, 64)
		if err != nil {
			continue
		}
		frac = (frac + "000000000")[:9]
		nsec, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			continue
		}
		stamps = append(stamps, time.Unix(sec, nsec))
	}
	return stamps
}

// largestGap is the longest interval in [from, to] with no stamp in it.
func largestGap(stamps []time.Time, from, to time.Time) time.Duration {
	prev := from
	var worst time.Duration
	for _, s := range stamps {
		if s.Before(from) {
			continue
		}
		if s.After(to) {
			break
		}
		worst = max(worst, s.Sub(prev))
		prev = s
	}
	return max(worst, to.Sub(prev))
}

// observeGateOutage logs progress through the outage, and at its midpoint
// writes and fsyncs a file whose digest it returns.
func observeGateOutage(t *testing.T, fix *Fixture, instanceID string, tgt harness.SSHTarget) string {
	t.Helper()
	deadline := time.Now().Add(gateOutageHold)
	midpoint := time.Now().Add(gateOutageHold / 2)
	var digest string
	for time.Now().Before(deadline) {
		time.Sleep(15 * time.Second)
		if digest == "" && time.Now().After(midpoint) {
			digest = writeMidFaultFile(t, tgt)
		}
		last := strings.TrimSpace(bestEffort(tgt, "tail -n 1 "+progressLog))
		state := instanceStateOf(fix, instanceID)
		t.Logf("during local gate outage: last_write=%s instance_state=%s", last, state)
		if state != "running" {
			t.Errorf("instance %s was %q during the local gate outage, want running", instanceID, state)
		}
	}
	return digest
}

func writeMidFaultFile(t *testing.T, tgt harness.SSHTarget) string {
	t.Helper()
	cmd := fmt.Sprintf("sudo dd if=/dev/urandom of=%s bs=1M count=32 oflag=direct conv=fsync status=none && sudo sha256sum %s | cut -d' ' -f1",
		midFaultFile, midFaultFile)
	out, err := harness.GuestExecTimeout(tgt, cmd, gateMaxWriteGap)
	digest := strings.TrimSpace(out)
	if err != nil || len(digest) != sha256HexLen {
		t.Errorf("could not write and fsync a file within %s while the local gate was frozen: %v\n%s", gateMaxWriteGap, err, out)
		return ""
	}
	return digest
}

func assertMidFaultFile(t *testing.T, tgt harness.SSHTarget, want string) {
	t.Helper()
	if want == "" {
		return
	}
	out, err := harness.GuestExecTimeout(tgt,
		fmt.Sprintf("sudo sh -c 'echo 3 > /proc/sys/vm/drop_caches' && sudo sha256sum %s | cut -d' ' -f1", midFaultFile), 5*time.Minute)
	if err != nil {
		t.Errorf("read back the file written during the outage: %v\n%s", err, out)
		return
	}
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("the file fsynced during the outage reads back as %s, want %s", got, want)
	}
}

func hostFile(t *testing.T, fix *Fixture, node harness.Node, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := fix.SSH.Run(ctx, node, "sudo cat "+path)
	if err != nil {
		return fmt.Sprintf("unreadable: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// requireGateLogged proves the guest kept writing because viperblock moved to
// another gate, and not because its cache absorbed the load.
func requireGateLogged(t *testing.T, fix *Fixture, node harness.Node, volID string, since, until time.Time, line string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := fmt.Sprintf("sudo journalctl -u %s --since @%d --until @%d --no-pager -o cat | grep -F %q | grep -cF %q || true",
		viperblockUnit, since.Unix(), until.Unix(), line, volID)
	out, err := fix.SSH.Run(ctx, node, cmd)
	if err != nil {
		t.Errorf("read the %s journal on %s: %v\n%s", viperblockUnit, node.Name, err, out)
		return
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	harness.Detail(t, "log", line, "lines", strconv.Itoa(n))
	if n == 0 {
		t.Errorf("viperblock on %s logged no %q for %s while its local gate was frozen", node.Name, line, volID)
	}
}

func TestLargestGap(t *testing.T) {
	base := time.Unix(1000, 0)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	cases := []struct {
		name   string
		stamps []time.Time
		want   time.Duration
	}{
		{"no writes in the window", []time.Time{at(-5), at(70)}, 60 * time.Second},
		{"stall in the middle", []time.Time{at(2), at(4), at(40), at(58)}, 36 * time.Second},
		{"stall to the end", []time.Time{at(1), at(10)}, 50 * time.Second},
		{"stall from the start", []time.Time{at(25), at(30), at(54)}, 25 * time.Second},
	}
	for _, c := range cases {
		if got := largestGap(c.stamps, at(0), at(60)); got != c.want {
			t.Errorf("%s: largestGap = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestParseProgress(t *testing.T) {
	got := parseProgress("1700000000.250000000\n\nnoise\n1700000001.5\n")
	if len(got) != 2 || got[1].Sub(got[0]) != 1250*time.Millisecond {
		t.Fatalf("parseProgress = %v, want two stamps 1.25s apart", got)
	}
}
