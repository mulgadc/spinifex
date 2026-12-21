//go:build kbprobe

package instance

import (
	"bufio"
	"os/exec"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/nats-io/nats.go"
)

// Measures a command's wait behind a slow one on the agent's command lane. The
// occupant is a set-password blocked on a role row lock; probes are unknown
// types the agent refuses at once, so their wait is the queueing alone.
const (
	kbQueueProbeType = "kb-probe"
	kbQueueLockHold  = 45 * time.Second
	kbQueueProbeWait = 90 * time.Second
	kbQueueDims      = 1024
)

var kbQueueProbeOffsets = []time.Duration{2 * time.Second, 8 * time.Second, 15 * time.Second, 22 * time.Second}

func kbQueueConnect(t *testing.T) *nats.Conn {
	t.Helper()
	pem, err := os.ReadFile(os.Getenv("KBPROBE_CA"))
	if err != nil {
		t.Fatalf("read CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("no certificate in KBPROBE_CA")
	}
	nc, err := nats.Connect(os.Getenv("KBPROBE_NATS_URL"),
		nats.Token(os.Getenv("KBPROBE_NATS_TOKEN")),
		nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}))
	if err != nil {
		t.Fatalf("connect NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// Waits for a probe to be answered. The refusal for an unknown type is the
// delivery proof; any other outcome is a failure of the probe itself.
func kbQueueProbe(s *Service) (time.Duration, error) {
	start := time.Now()
	_, err := s.issueCommand(context.Background(), os.Getenv("KBPROBE_ACCOUNT"), os.Getenv("KBPROBE_DB"),
		kbQueueProbeType, kbQueueProbeWait, nil)
	elapsed := time.Since(start)
	if err != nil && strings.Contains(err.Error(), "unsupported command type") {
		return elapsed, nil
	}
	if err == nil {
		return elapsed, fmt.Errorf("agent accepted an unknown command type")
	}
	return elapsed, err
}

func kbQueueStats(d []time.Duration) string {
	s := slices.Clone(d)
	slices.Sort(s)
	p95 := s[min(len(s)-1, (len(s)*95+99)/100-1)]
	return fmt.Sprintf("n=%d p50=%s p95=%s max=%s", len(s), s[len(s)/2].Round(time.Millisecond),
		p95.Round(time.Millisecond), s[len(s)-1].Round(time.Millisecond))
}

func TestKBChannelQueue(t *testing.T) {
	nc := kbQueueConnect(t)
	s := &Service{nc: nc}
	account, db := os.Getenv("KBPROBE_ACCOUNT"), os.Getenv("KBPROBE_DB")

	var idle []time.Duration
	for range 5 {
		d, err := kbQueueProbe(s)
		if err != nil {
			t.Fatalf("idle probe: %v", err)
		}
		idle = append(idle, d)
	}
	t.Logf("idle probe wait: %s", kbQueueStats(idle))

	ctx := context.Background()
	user, password := os.Getenv("KBPROBE_PG_USER"), os.Getenv("KBPROBE_PG_PASSWORD")

	// KBPROBE_LOCK_CMD runs a SQL session inside the customer network (the
	// endpoint is private). It holds the role's row lock so the agent's ALTER ROLE
	// waits, and prints "locked" once the lock is taken.
	script := fmt.Sprintf("BEGIN;\nALTER ROLE %s WITH PASSWORD '%s';\n\\echo locked\nSELECT pg_sleep(%d);\nROLLBACK;\n",
		pgx.Identifier{user}.Sanitize(), password, int(kbQueueLockHold.Seconds()))
	lockCmd := exec.Command("sh", "-c", os.Getenv("KBPROBE_LOCK_CMD"))
	lockCmd.Stdin = strings.NewReader(script)
	out, err := lockCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("lock session pipe: %v", err)
	}
	if err := lockCmd.Start(); err != nil {
		t.Fatalf("start lock session: %v", err)
	}
	locked := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(out)
		got := false
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == "locked" {
				got = true
				locked <- true
			}
		}
		if !got {
			locked <- false
		}
	}()
	if !<-locked {
		t.Fatal("lock session never reported the role lock")
	}
	lockDone := make(chan struct{})
	go func() {
		defer close(lockDone)
		if err := lockCmd.Wait(); err != nil {
			t.Errorf("lock session: %v", err)
		}
	}()

	t0 := time.Now()
	var occupantErr error
	var occupantAfter time.Duration
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, occupantErr = s.issueCommand(ctx, account, db, CommandSetPassword, setPasswordTimeout, []Parameter{
			{Name: CommandParamMasterUsername, Value: user},
			{Name: CommandParamMasterUserPassword, Value: password},
		})
		occupantAfter = time.Since(t0)
	}()

	waits := make([]time.Duration, len(kbQueueProbeOffsets))
	errs := make([]error, len(kbQueueProbeOffsets))
	for i, off := range kbQueueProbeOffsets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Until(t0.Add(off)))
			waits[i], errs[i] = kbQueueProbe(s)
		}()
	}
	wg.Wait()
	<-lockDone

	t.Logf("occupant set-password: ended after %s, err=%v (budget %s)", occupantAfter.Round(time.Millisecond), occupantErr, setPasswordTimeout)
	for i, off := range kbQueueProbeOffsets {
		t.Logf("probe issued at +%s: wait %s err=%v", off, waits[i].Round(time.Millisecond), errs[i])
	}
	t.Logf("queued probe wait: %s", kbQueueStats(waits))
}

// The wire size of one knowledge base write and one query reply at the splitter's
// largest chunk: 1150 runes at the 512-token default, 18430 at 8192 tokens.
func TestKBChannelPayloadSizes(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	embedding := func() []float32 {
		e := make([]float32, kbQueueDims)
		for i := range e {
			e[i] = r.Float32()*2 - 1
		}
		return e
	}
	meta := map[string]any{"source": "s3://bucket/path/to/document.pdf", "page": 12}

	for _, runes := range []int{1150, 18430} {
		chunk := strings.Repeat("x", runes)
		row, err := json.Marshal(vector.VectorRow{Embedding: embedding(), Chunk: chunk, Metadata: meta, SourceOffset: 4096})
		if err != nil {
			t.Fatal(err)
		}
		const budget = 512 * 1024
		t.Logf("chunk %d runes: one row %d bytes, %d rows per %d byte write", runes, len(row), budget/(len(row)+1), budget)

		results := make([]vector.QueryResult, 100)
		for i := range results {
			results[i] = vector.QueryResult{Chunk: chunk, Metadata: meta, SourceKey: "path/to/document.pdf", SourceOffset: i * 1000, Score: 0.5}
		}
		reply, err := json.Marshal(vector.QueryResponse{Results: results})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("chunk %d runes: 100-result query reply %d bytes", runes, len(reply))
	}
}
