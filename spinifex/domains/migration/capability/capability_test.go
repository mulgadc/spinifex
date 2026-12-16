package capability

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ready() []string { return nil }

func testProbe(nc *nats.Conn, roster Roster) *Probe {
	return &Probe{NC: nc, Roster: roster, Wait: 500 * time.Millisecond, Grace: 50 * time.Millisecond}
}

func serve(t *testing.T, nc *nats.Conn, role, node string, missing func() []string) *nats.Subscription {
	t.Helper()
	sub, err := Serve(nc, role, node, missing)
	require.NoError(t, err)
	require.NotNil(t, sub)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return sub
}

// rawResponder answers one process's subject with a hand-built reply.
func rawResponder(t *testing.T, nc *nats.Conn, role, node, header string, reply any) {
	t.Helper()
	sub, err := nc.Subscribe(migrationv1.CapabilitySubject(role, node), func(msg *nats.Msg) {
		out := nats.NewMsg("")
		if b, ok := reply.([]byte); ok {
			out.Data = b
		} else {
			out.Data, _ = json.Marshal(reply)
		}
		out.Header.Set(natsmsg.NodeIDHeader, header)
		_ = msg.RespondMsg(out)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

func reasons(r Report) map[string]string {
	out := map[string]string{}
	for _, p := range r.Processes {
		out[p.Role+"/"+p.Node] = p.Reason
	}
	return out
}

var roster = Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1", "node-2"}}

func TestEveryConfiguredProcessReadyOpensTheGate(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	serve(t, nc, migrationv1.RoleDaemon, "node-1", ready)
	serve(t, nc, migrationv1.RoleDaemon, "node-2", ready)

	p := testProbe(nc, roster)
	report := p.Check(t.Context(), "r-1")
	assert.True(t, report.Ready, Describe(report))
	assert.Len(t, report.Processes, 3)
	require.NoError(t, p.Gate(t.Context()))
}

func TestEmptyRosterIsNeverReady(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	serve(t, nc, migrationv1.RoleDaemon, "node-1", ready)
	for name, r := range map[string]Roster{
		"none":        {},
		"no gateways": {Daemons: []string{"node-1"}},
		"no daemons":  {Gateways: []string{"node-1"}},
	} {
		report := testProbe(nc, r).Check(t.Context(), "")
		assert.False(t, report.Ready, name)
		assert.Equal(t, ReasonRosterUnknown, Describe(report), name)
	}
}

// Each failing process keeps the gate closed and is named with its reason.
func TestAProcessThatCannotProveCapabilityKeepsTheGateClosed(t *testing.T) {
	good := migrationv1.CapabilityReply{Node: "node-2", Role: migrationv1.RoleDaemon, ContractVersion: migrationv1.CapabilityContractVersion}
	for name, tc := range map[string]struct {
		setup  func(t *testing.T, nc *nats.Conn)
		reason string
	}{
		"no reply": {func(*testing.T, *nats.Conn) {}, ReasonNoReply},
		"duplicate": {func(t *testing.T, nc *nats.Conn) {
			serve(t, nc, migrationv1.RoleDaemon, "node-2", ready)
			serve(t, nc, migrationv1.RoleDaemon, "node-2", ready)
		}, ReasonDuplicate},
		"wrong node header": {func(t *testing.T, nc *nats.Conn) {
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-9", good)
		}, ReasonWrongIdentity},
		"wrong node in reply": {func(t *testing.T, nc *nats.Conn) {
			r := good
			r.Node = "node-9"
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-2", r)
		}, ReasonWrongIdentity},
		"valid reply then a second claiming another node": {func(t *testing.T, nc *nats.Conn) {
			sub, err := nc.Subscribe(migrationv1.CapabilitySubject(migrationv1.RoleDaemon, "node-2"), func(msg *nats.Msg) {
				data, _ := json.Marshal(good)
				for _, node := range []string{"node-2", "node-9"} {
					out := nats.NewMsg(msg.Reply)
					out.Data = data
					out.Header.Set(natsmsg.NodeIDHeader, node)
					_ = nc.PublishMsg(out)
				}
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sub.Unsubscribe() })
		}, ReasonDuplicate},
		"no identity header": {func(t *testing.T, nc *nats.Conn) {
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "", good)
		}, ReasonWrongIdentity},
		"wrong role": {func(t *testing.T, nc *nats.Conn) {
			r := good
			r.Role = migrationv1.RoleGateway
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-2", r)
		}, ReasonWrongRole},
		"old version": {func(t *testing.T, nc *nats.Conn) {
			r := good
			r.ContractVersion = 0
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-2", r)
		}, ReasonOldVersion},
		"malformed": {func(t *testing.T, nc *nats.Conn) {
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-2", []byte("{"))
		}, ReasonMalformed},
		"unknown missing category": {func(t *testing.T, nc *nats.Conn) {
			r := good
			r.Missing = []string{"disk on fire"}
			rawResponder(t, nc, migrationv1.RoleDaemon, "node-2", "node-2", r)
		}, ReasonMalformed},
		"missing wiring": {func(t *testing.T, nc *nats.Conn) {
			serve(t, nc, migrationv1.RoleDaemon, "node-2", func() []string { return []string{migrationv1.MissingCleanupLoop} })
		}, ReasonNotReady},
		"error reply": {func(t *testing.T, nc *nats.Conn) {
			// A gateway process answering on the daemon subject refuses the request.
			sub, err := nc.Subscribe(migrationv1.CapabilitySubject(migrationv1.RoleDaemon, "node-2"), func(msg *nats.Msg) {
				out := nats.NewMsg("")
				out.Data = reply(migrationv1.RoleGateway, "node-2", ready, msg.Data)
				out.Header.Set(natsmsg.NodeIDHeader, "node-2")
				_ = msg.RespondMsg(out)
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sub.Unsubscribe() })
		}, ReasonErrorReply},
	} {
		t.Run(name, func(t *testing.T) {
			_, nc := testutil.StartTestNATS(t)
			serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
			serve(t, nc, migrationv1.RoleDaemon, "node-1", ready)
			tc.setup(t, nc)

			p := testProbe(nc, roster)
			report := p.Check(t.Context(), "")
			assert.False(t, report.Ready)
			assert.Equal(t, map[string]string{"awsgw/node-1": "", "daemon/node-1": "", "daemon/node-2": tc.reason}, reasons(report))
			require.ErrorContains(t, p.Gate(t.Context()), ErrNotReady.Error())
		})
	}
}

func TestInvalidNodeIDIsNeverReady(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	report := testProbe(nc, Roster{Gateways: []string{"node-1"}, Daemons: []string{"node.*"}}).Check(t.Context(), "")
	assert.False(t, report.Ready)
	assert.Equal(t, ReasonInvalidNodeID, reasons(report)["daemon/node.*"])

	sub, err := Serve(nc, migrationv1.RoleDaemon, "node.*", ready)
	require.NoError(t, err)
	assert.Nil(t, sub, "an invalid node serves nothing")
	sub, err = Serve(nc, migrationv1.RoleDaemon, "node-3", nil)
	require.NoError(t, err)
	assert.Nil(t, sub, "no wiring function serves nothing")
}

// Readiness is read on every probe: a process that goes away closes the gate,
// and the same process back again opens it.
func TestReadinessFollowsAProcessThatStopsAndRestarts(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	serve(t, nc, migrationv1.RoleDaemon, "node-1", ready)
	daemon2 := serve(t, nc, migrationv1.RoleDaemon, "node-2", ready)
	p := testProbe(nc, roster)
	require.True(t, p.Check(t.Context(), "").Ready)

	require.NoError(t, daemon2.Unsubscribe())
	report := p.Check(t.Context(), "")
	assert.False(t, report.Ready)
	assert.Equal(t, ReasonNoReply, reasons(report)["daemon/node-2"])

	serve(t, nc, migrationv1.RoleDaemon, "node-2", ready)
	assert.True(t, p.Check(t.Context(), "").Ready)
}

func TestReplyEchoesTheCorrelationAndNamesTheMissingWiring(t *testing.T) {
	data, err := json.Marshal(migrationv1.CapabilityRequest{Node: "node-1", Role: migrationv1.RoleDaemon, CorrelationRef: "r-7"})
	require.NoError(t, err)
	var out migrationv1.CapabilityReply
	require.NoError(t, json.Unmarshal(reply(migrationv1.RoleDaemon, "node-1", func() []string {
		return []string{migrationv1.MissingParticipantRoutes}
	}, data), &out))
	assert.Equal(t, migrationv1.CapabilityReply{
		Node: "node-1", Role: migrationv1.RoleDaemon, ContractVersion: migrationv1.CapabilityContractVersion,
		Missing: []string{migrationv1.MissingParticipantRoutes}, CorrelationRef: "r-7",
	}, out)
}

func TestWiringNamesEveryCheckTheRoleLacks(t *testing.T) {
	yes := func() bool { return true }
	no := func() bool { return false }
	assert.Equal(t, []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantComposition, migrationv1.MissingOwnerWiring},
		Wiring{}.Missing(migrationv1.RoleGateway))
	assert.Equal(t, []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantRoutes, migrationv1.MissingCleanupLoop, migrationv1.MissingOwnerWiring},
		Wiring{}.Missing(migrationv1.RoleDaemon))
	assert.Equal(t, []string{migrationv1.MissingOwnerWiring},
		Wiring{AdmissionSeal: yes, ParticipantComposition: yes, Owner: no}.Missing(migrationv1.RoleGateway))
	assert.Empty(t, Wiring{AdmissionSeal: yes, ParticipantComposition: yes, Owner: yes}.Missing(migrationv1.RoleGateway))
	assert.Empty(t, Wiring{AdmissionSeal: yes, ParticipantRoutes: yes, CleanupLoop: yes, Owner: yes}.Missing(migrationv1.RoleDaemon))
	assert.Equal(t, []string{migrationv1.MissingParticipantComposition},
		Wiring{AdmissionSeal: yes, ParticipantRoutes: yes, CleanupLoop: yes, Owner: yes}.Missing(migrationv1.RoleGateway),
		"a daemon's checks do not satisfy a gateway")
}

// A probe cancelled while it waits fails closed even when the reply arrives.
func TestACancelledProbeIsNeverReady(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	sub, err := Serve(nc, migrationv1.RoleDaemon, "node-1", func() []string {
		cancel()
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	p := testProbe(nc, Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1"}})
	report := p.Check(ctx, "")
	assert.False(t, report.Ready)
	assert.Equal(t, ReasonCancelled, reasons(report)["daemon/node-1"])

	report = p.Check(ctx, "")
	assert.Equal(t, map[string]string{"awsgw/node-1": ReasonCancelled, "daemon/node-1": ReasonCancelled}, reasons(report))
}

// A reply carrying another probe's correlation is not this probe's answer.
func TestAReplyForAnotherProbeIsNeverReady(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	rawResponder(t, nc, migrationv1.RoleDaemon, "node-1", "node-1", migrationv1.CapabilityReply{
		Node: "node-1", Role: migrationv1.RoleDaemon, ContractVersion: migrationv1.CapabilityContractVersion, CorrelationRef: "other",
	})
	p := testProbe(nc, Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1"}})
	report := p.Check(t.Context(), "r-1")
	assert.False(t, report.Ready)
	assert.Equal(t, map[string]string{"awsgw/node-1": "", "daemon/node-1": ReasonCorrelation}, reasons(report))
	require.ErrorContains(t, p.Gate(t.Context()), ErrNotReady.Error(), "the gate asks with its own correlation")
}

// A grace window that cannot settle inside the deadline leaves a late
// duplicate unseen, so the probe fails closed.
func TestAnUnsettledGraceWindowIsNeverReady(t *testing.T) {
	_, nc := testutil.StartTestNATS(t)
	serve(t, nc, migrationv1.RoleGateway, "node-1", ready)
	serve(t, nc, migrationv1.RoleDaemon, "node-1", ready)
	p := &Probe{NC: nc, Roster: Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1"}},
		Wait: 200 * time.Millisecond, Grace: time.Second}
	report := p.Check(t.Context(), "")
	assert.False(t, report.Ready)
	assert.Equal(t, map[string]string{"awsgw/node-1": ReasonUnsettled, "daemon/node-1": ReasonUnsettled}, reasons(report))
}
