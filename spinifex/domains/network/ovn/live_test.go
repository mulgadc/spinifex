package ovn

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

func ptr(s string) *string { return &s }

func TestACLSetEqual(t *testing.T) {
	specs := []ACLSpec{
		{Direction: "to-lport", Priority: 1001, Match: "ip4", Action: "allow-related", Name: "a", Severity: "info"},
		{Direction: "from-lport", Priority: 1002, Match: "ip6", Action: "drop"},
	}
	rows := []nbdb.ACL{
		{Direction: "from-lport", Priority: 1002, Match: "ip6", Action: "drop"},
		{Direction: "to-lport", Priority: 1001, Match: "ip4", Action: "allow-related", Name: ptr("a"), Severity: ptr("info")},
	}

	if !ACLSetEqual(rows, specs) {
		t.Errorf("reordered equal set reported unequal")
	}
	if ACLSetEqual(rows[:1], specs) {
		t.Errorf("count mismatch reported equal")
	}

	diff := []nbdb.ACL{rows[0], {Direction: "to-lport", Priority: 1001, Match: "ip4", Action: "drop"}}
	if ACLSetEqual(diff, specs) {
		t.Errorf("content mismatch reported equal")
	}
}

func TestNamedUUID(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		input    string
		expected string
	}{
		{"hyphen replacement", "sw_", "vpc-abc123", "sw_vpc_abc123"},
		{"slash and dot replacement", "rp_", "10.0.0.1/24", "rp_10_0_0_1_24"},
		{"no special characters", "lr_", "vpcabc", "lr_vpcabc"},
		{"empty name", "sw_", "", "sw_"},
		{"empty prefix", "", "vpc-1", "vpc_1"},
		{"both empty", "", "", ""},
		{"multiple consecutive hyphens", "x_", "a--b", "x_a__b"},
		{"mixed special chars", "p_", "a.b-c/d", "p_a_b_c_d"},
		// ACL match expressions embed @, =, &, space; OVSDB rejects unsanitised
		// named-uuids with "Type mismatch for member 'uuid-name'".
		{"acl match at sign", "acl_", "outport == @pg-sg-XYZ && ip4", "acl_outport_____pg_sg_XYZ____ip4"},
		{"space replacement", "acl_", "a b c", "acl_a_b_c"},
		{"equals replacement", "acl_", "a==b", "acl_a__b"},
		{"ampersand replacement", "acl_", "a&&b", "acl_a__b"},
		{"colon replacement", "acl_", "ip6.src == fe80::1", "acl_ip6_src____fe80__1"},
		{"parens and quotes", "acl_", `ip4.src == "10.0.0.1"`, "acl_ip4_src_____10_0_0_1_"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := namedUUID(tt.prefix, tt.input)
			if got != tt.expected {
				t.Errorf("namedUUID(%q, %q) = %q, want %q", tt.prefix, tt.input, got, tt.expected)
			}
		})
	}
}

// TestIsEnsureProbeTimeout pins which failed transaction results are the
// idempotent ensure path rather than a fault, since only the former is
// downgraded out of the ERROR log.
func TestIsEnsureProbeTimeout(t *testing.T) {
	ops := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationInsert, Table: "Logical_Router"},
	}

	tests := []struct {
		name      string
		index     int
		resultErr string
		want      bool
	}{
		{"ensure probe found existing row", 0, "timed out", true},
		{"wait op failed for another reason", 0, "constraint violation", false},
		{"insert op timed out", 1, "timed out", false},
		{"index past the op list", 5, "timed out", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isEnsureProbeTimeout(ops, tt.index, tt.resultErr); got != tt.want {
				t.Errorf("isEnsureProbeTimeout(ops, %d, %q) = %v, want %v", tt.index, tt.resultErr, got, tt.want)
			}
		})
	}
}

// TestTransactOps_FailedResults drives transactOps over a real NB DB for both
// kinds of failed result, since the two are logged at different levels and
// only one of them is a genuine fault.
func TestTransactOps_FailedResults(t *testing.T) {
	nb := ovntest.StartNB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	cli := NewLiveClient(nb.Endpoint)
	if err := cli.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(cli.Close)

	if _, _, err := cli.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "lr-dup"}); err != nil {
		t.Fatalf("seed EnsureLogicalRouter: %v", err)
	}

	// Re-ensuring an existing row is what the caller's cache lookup normally
	// absorbs; going straight to transactOps reproduces the case where it did
	// not, and the guard probe fires instead.
	t.Run("ensure probe on existing row", func(t *testing.T) {
		ops, err := cli.ensureNamedRowOps("Logical_Router", "lr-dup", &nbdb.LogicalRouter{
			UUID: namedUUID("lr_", "lr-dup"),
			Name: "lr-dup",
		})
		if err != nil {
			t.Fatalf("ensureNamedRowOps: %v", err)
		}
		logs := captureSlog(t)
		err = cli.transactOps(ctx, ops)
		if err == nil {
			t.Fatal("transactOps succeeded, want the probe to report the row already exists")
		}
		if errors.Is(err, ErrNLBStaleAuthority) || errors.Is(err, ErrNLBEffectDrift) {
			t.Fatalf("ensure collision reported as a guarded NLB outcome: %v", err)
		}
		out := logs.String()
		if n := strings.Count(out, ensureProbeLine); n != 1 || !strings.Contains(out, ensureProbeLine+` index=0 op="wait on Logical_Router"`) {
			t.Fatalf("want one collision line for op 0, got %d:\n%s", n, out)
		}
		if strings.Contains(out, operationFailedLine) {
			t.Fatalf("ensure collision logged as an operation failure:\n%s", out)
		}
	})

	// Two same-named inserts in one transaction violate the schema's name
	// index — a real fault, and the path that must stay at ERROR.
	t.Run("genuine constraint violation", func(t *testing.T) {
		var ops []ovsdb.Operation
		for _, uuid := range []string{"ls_a", "ls_b"} {
			createOps, err := cli.client.Create(&nbdb.LogicalSwitch{UUID: uuid, Name: "ls-clash"})
			if err != nil {
				t.Fatalf("build create ops: %v", err)
			}
			ops = append(ops, createOps...)
		}
		logs := captureSlog(t)
		if err := cli.transactOps(ctx, ops); err == nil {
			t.Fatal("transactOps succeeded, want a constraint violation")
		}
		out := logs.String()
		if strings.Contains(out, ensureProbeLine) {
			t.Fatalf("constraint violation logged as an ensure collision:\n%s", out)
		}
		if !strings.Contains(out, operationFailedLine) {
			t.Fatalf("constraint violation not logged as an operation failure:\n%s", out)
		}
	})
}

const (
	ensureProbeLine     = `msg="OVSDB ensure probe found existing row"`
	operationFailedLine = `msg="OVSDB operation failed"`
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureSlog sends the default logger to a buffer at debug level until the
// test ends. No other test in this package runs in parallel or sets it.
func captureSlog(t *testing.T) *lockedBuffer {
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// TestClassifyNLBResults pins the guarded write outcome to the index of the
// first failed result: a router guard timeout, an update guard timeout and
// any other failure must stay distinct.
func TestClassifyNLBResults(t *testing.T) {
	create := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationInsert, Table: "Load_Balancer"},
		{Op: ovsdb.OperationMutate, Table: "Logical_Router"},
		{Op: ovsdb.OperationUpdate, Table: "Logical_Router"},
	}
	update := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Load_Balancer"},
		{Op: ovsdb.OperationUpdate, Table: "Load_Balancer"},
		{Op: ovsdb.OperationUpdate, Table: "Logical_Router"},
	}
	// topology guards the witness, the tenant router, the target switch and
	// the free transit name.
	topology := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationInsert, Table: "Load_Balancer"},
		{Op: ovsdb.OperationUpdate, Table: "Logical_Router"},
	}
	// both guards the witness, the load balancer, the two parents and the name.
	both := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Load_Balancer"},
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationUpdate, Table: "Load_Balancer"},
		{Op: ovsdb.OperationUpdate, Table: "Logical_Router"},
	}
	// adopt guards the witness, the load balancer, the tenant router, the target
	// switch, the port group, the target port, the tenant return port and the
	// adopted transit switch.
	adopt := []ovsdb.Operation{
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Load_Balancer"},
		{Op: ovsdb.OperationWait, Table: "Logical_Router"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationWait, Table: "Port_Group"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch_Port"},
		{Op: ovsdb.OperationWait, Table: "Logical_Router_Port"},
		{Op: ovsdb.OperationWait, Table: "Logical_Switch"},
		{Op: ovsdb.OperationInsert, Table: "ACL"},
		{Op: ovsdb.OperationUpdate, Table: "Logical_Router"},
	}
	var (
		parents  = []string{"tenant router", "target switch"}
		onAdopt  = nlbLayout{lbGuard: true, parents: []string{"tenant router", "target switch", "target port group", "target port", "tenant return port", "transit switch"}}
		onCreate = nlbLayout{}
		onUpdate = nlbLayout{lbGuard: true}
		onTopo   = nlbLayout{parents: parents, absent: 1}
		onBoth   = nlbLayout{lbGuard: true, parents: parents, absent: 1}
	)
	failAt := func(n, i int, msg string) []ovsdb.OperationResult {
		res := make([]ovsdb.OperationResult, n)
		res[i] = ovsdb.OperationResult{Error: msg, Details: `"where" clause test failed`}
		return res
	}
	uuid := ovsdb.UUID{GoUUID: "6f2c8a1e-0d4b-4c55-9a7e-3b1f0c2d4e5f"}

	tests := []struct {
		name    string
		results []ovsdb.OperationResult
		ops     []ovsdb.Operation
		layout  nlbLayout
		want    error
	}{
		{"create committed", []ovsdb.OperationResult{{}, {UUID: uuid}, {Count: 1}, {Count: 1}}, create, onCreate, nil},
		{"router guard timed out on create", failAt(4, 0, "timed out"), create, onCreate, ErrNLBStaleAuthority},
		{"router guard timed out on update", failAt(4, 0, "timed out"), update, onUpdate, ErrNLBStaleAuthority},
		{"load balancer guard timed out", failAt(4, 1, "timed out"), update, onUpdate, ErrNLBEffectDrift},
		{"second op timed out on create is not drift", failAt(4, 1, "timed out"), create, onCreate, ErrNLBWriteRejected},
		{"router guard failed for another reason", failAt(4, 0, "syntax error"), update, onUpdate, ErrNLBWriteRejected},
		{"effect operation rejected", failAt(4, 2, "constraint violation"), update, onUpdate, ErrNLBWriteRejected},
		{"commit rejected after every op", append(make([]ovsdb.OperationResult, 4), ovsdb.OperationResult{Error: "referential integrity violation"}), create, onCreate, ErrNLBWriteRejected},
		{"reply shorter than the transaction", make([]ovsdb.OperationResult, 2), create, onCreate, ErrNLBWriteUnknown},
		{"tenant router guard timed out", failAt(6, 1, "timed out"), topology, onTopo, ErrNLBParentChanged},
		{"target switch guard timed out", failAt(6, 2, "timed out"), topology, onTopo, ErrNLBParentChanged},
		{"transit name taken", failAt(6, 3, "timed out"), topology, onTopo, ErrNLBNameTaken},
		{"first effect after the guards timed out is not a guard", failAt(6, 4, "timed out"), topology, onTopo, ErrNLBWriteRejected},
		{"name guard failed for another reason", failAt(6, 3, "syntax error"), topology, onTopo, ErrNLBWriteRejected},
		{"topology committed", make([]ovsdb.OperationResult, 6), topology, onTopo, nil},
		{"topology reply shorter than the transaction", make([]ovsdb.OperationResult, 3), topology, onTopo, ErrNLBWriteUnknown},
		{"load balancer guard before the parents", failAt(7, 1, "timed out"), both, onBoth, ErrNLBEffectDrift},
		{"last parent guard after the load balancer", failAt(7, 3, "timed out"), both, onBoth, ErrNLBParentChanged},
		{"name guard after the load balancer and parents", failAt(7, 4, "timed out"), both, onBoth, ErrNLBNameTaken},
		{"parent guard failed for another reason", failAt(7, 2, "syntax error"), both, onBoth, ErrNLBWriteRejected},
		{"port group guard timed out", failAt(10, 4, "timed out"), adopt, onAdopt, ErrNLBParentChanged},
		{"target port guard timed out", failAt(10, 5, "timed out"), adopt, onAdopt, ErrNLBParentChanged},
		{"tenant return port guard timed out", failAt(10, 6, "timed out"), adopt, onAdopt, ErrNLBParentChanged},
		{"adopted transit switch guard timed out", failAt(10, 7, "timed out"), adopt, onAdopt, ErrNLBParentChanged},
		{"first policy insert after the guards timed out is not a guard", failAt(10, 8, "timed out"), adopt, onAdopt, ErrNLBWriteRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyNLBResults(tt.results, tt.ops, tt.layout)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("classifyNLBResults = %v, want nil", got)
				}
				return
			}
			if !errors.Is(got, tt.want) {
				t.Fatalf("classifyNLBResults = %v, want %v", got, tt.want)
			}
			for _, other := range []error{ErrNLBStaleAuthority, ErrNLBEffectDrift, ErrNLBParentChanged, ErrNLBNameTaken, ErrNLBWriteRejected, ErrNLBWriteUnknown} {
				if !errors.Is(other, tt.want) && errors.Is(got, other) {
					t.Fatalf("classifyNLBResults = %v, also matches %v", got, other)
				}
			}
		})
	}
	for i, name := range onAdopt.parents {
		got := classifyNLBResults(failAt(10, 2+i, "timed out"), adopt, onAdopt)
		if want := ErrNLBParentChanged.Error() + ": " + name; got == nil || got.Error() != want {
			t.Fatalf("guard %d: classifyNLBResults = %v, want %q", 2+i, got, want)
		}
	}
}
