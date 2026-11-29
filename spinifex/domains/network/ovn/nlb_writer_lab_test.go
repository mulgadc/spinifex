package ovn_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

// The receiver cases need a real OVN Northbound server, because the in-memory
// server skips default-valued wait columns. SPINIFEX_OVN_NLB_NB names a lab NB
// ("tcp:host:port"); CI has none, so these cases are skipped there.
const nlbLabEnv = "SPINIFEX_OVN_NLB_NB"

const (
	labScopeKey  = "spinifex:nlb_scope"
	labDigestKey = "spinifex:nlb_digest"
	labVIP       = "10.4.1.100:80"
)

type nlbLab struct {
	t      *testing.T
	ctx    context.Context
	w      *ovn.NLBWriter
	raw    client.Client
	dbm    model.DatabaseModel
	prefix string
	scope  string
	router string
	ctrl   string
}

// newNLBLab connects the writer and a raw client, then seeds one scoped
// service router and an unrelated control router with its own load balancer.
func newNLBLab(t *testing.T, name string) *nlbLab {
	endpoint := os.Getenv(nlbLabEnv)
	if endpoint == "" {
		t.Skip(nlbLabEnv + " names a lab OVN Northbound server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	w, err := ovn.ConnectNLBWriter(ctx, endpoint)
	require.NoError(t, err)
	t.Cleanup(w.Close)

	clientModel, err := ovn.NLBDatabaseModel()
	require.NoError(t, err)
	raw, err := client.NewOVSDBClient(clientModel, client.WithEndpoint(endpoint))
	require.NoError(t, err)
	require.NoError(t, raw.Connect(ctx))
	t.Cleanup(raw.Close)
	dbm, errs := model.NewDatabaseModel(raw.Schema(), clientModel)
	require.Empty(t, errs)

	b := make([]byte, 4)
	_, err = rand.Read(b)
	require.NoError(t, err)
	prefix := "nlbw-" + name + "-" + hex.EncodeToString(b) + "-"
	l := &nlbLab{t: t, ctx: ctx, w: w, raw: raw, dbm: dbm, prefix: prefix, scope: prefix + "mapping"}

	res := l.must(l.ops(
		create(t, raw, &ovn.NLBRouter{UUID: "svc", Name: prefix + "svc", ExternalIDs: l.stamp(1, 1, "")}),
		create(t, raw, &ovn.NLBLoadBalancer{UUID: "ctrl_lb", Name: prefix + "control-lb",
			Vips: map[string]string{labVIP: "10.9.9.9:80"}, Protocol: tcp(), ExternalIDs: map[string]string{"owner": "other"}}),
		create(t, raw, &ovn.NLBRouter{UUID: "ctrl", Name: prefix + "control", LoadBalancer: []string{"ctrl_lb"},
			ExternalIDs: map[string]string{"owner": "other"}}),
	))
	l.router, l.ctrl = res[0].UUID.GoUUID, res[2].UUID.GoUUID
	return l
}

func tcp() *string { s := "tcp"; return &s }

func create(t *testing.T, c client.Client, m model.Model) []ovsdb.Operation {
	ops, err := c.Create(m)
	require.NoError(t, err)
	return ops
}

func (l *nlbLab) ops(parts ...[]ovsdb.Operation) []ovsdb.Operation { return slices.Concat(parts...) }

func (l *nlbLab) must(ops []ovsdb.Operation) []ovsdb.OperationResult {
	res, err := l.raw.Transact(l.ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	require.NoError(l.t, err)
	return res
}

// stamp is the router witness for one grant generation and owner revision.
func (l *nlbLab) stamp(gen, rev int, state string) map[string]string {
	m := map[string]string{
		labScopeKey:                        l.scope,
		"spinifex:nlb_allocation":          "alloc-1",
		"spinifex:nlb_owner_revision":      strconv.Itoa(rev),
		"spinifex:nlb_grant_holder":        "fixture-holder",
		"spinifex:nlb_grant_generation":    strconv.Itoa(gen),
		"spinifex:nlb_sync_stream":         "network-lease",
		"spinifex:nlb_sync_stream_created": "2026-11-29T00:00:00Z",
	}
	if state != "" {
		m["spinifex:nlb_state"] = state
	}
	return m
}

func (l *nlbLab) effect(target string, rev int) ovn.NLBLoadBalancer {
	return ovn.NLBLoadBalancer{
		Name:        l.prefix + "lb",
		Vips:        map[string]string{labVIP: target},
		Protocol:    tcp(),
		ExternalIDs: map[string]string{labScopeKey: l.scope, labDigestKey: "digest-" + strconv.Itoa(rev)},
	}
}

func (l *nlbLab) readRouter() ovn.NLBRouter {
	r, err := l.w.ReadRouter(l.ctx, l.router)
	require.NoError(l.t, err)
	require.NotNil(l.t, r, "service router %s is absent", l.router)
	return *r
}

func (l *nlbLab) readOwned() []ovn.NLBLoadBalancer {
	lbs, err := l.w.ReadLoadBalancers(l.ctx, labScopeKey, l.scope)
	require.NoError(l.t, err)
	return lbs
}

// prepare reads the witness and, when one is attached, the owned load balancer.
func (l *nlbLab) prepare(gen, rev int, target string) ovn.NLBWrite {
	wr := ovn.NLBWrite{Router: l.readRouter(), Stamp: l.stamp(gen, rev, ""), Effect: l.effect(target, rev)}
	if owned := l.readOwned(); len(owned) == 1 {
		wr.Current = &owned[0]
	}
	return wr
}

func (l *nlbLab) apply(wr ovn.NLBWrite) (string, error) {
	uuid, err := l.w.Apply(l.ctx, wr)
	l.t.Logf("apply gen=%s update=%t: uuid=%q err=%v",
		wr.Stamp["spinifex:nlb_grant_generation"], wr.Current != nil, uuid, err)
	return uuid, err
}

type labSnapshot struct {
	Routers []ovn.NLBRouter
	LBs     []ovn.NLBLoadBalancer
}

// labRows holds every raw row of this case by table and _uuid, with each set
// sorted, so two reads of the same server state are equal.
type labRows map[string]map[string]ovsdb.Row

// rows reads every column of the scoped rows, including _version, and logs them.
func (l *nlbLab) rows() labRows {
	out := labRows{}
	for _, table := range []string{"Logical_Router", "Load_Balancer"} {
		out[table] = map[string]ovsdb.Row{}
		res := l.must([]ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{}}})
		for _, row := range res[0].Rows {
			if name, _ := row["name"].(string); !strings.HasPrefix(name, l.prefix) {
				continue
			}
			norm := ovsdb.Row{}
			for col, v := range row {
				if set, ok := v.(ovsdb.OvsSet); ok {
					elems := slices.Clone(set.GoSet)
					slices.SortFunc(elems, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
					v = ovsdb.OvsSet{GoSet: elems}
				}
				norm[col] = v
			}
			id, ok := row["_uuid"].(ovsdb.UUID)
			require.True(l.t, ok, "%s row has no _uuid", table)
			out[table][id.GoUUID] = norm
		}
	}
	b, err := json.Marshal(out)
	require.NoError(l.t, err)
	l.t.Logf("rows %s", b)
	return out
}

// changed names each row that differs between two reads, with its changed
// columns, or "added" or "removed".
func changed(before, after labRows) map[string][]string {
	out := map[string][]string{}
	for table, rows := range after {
		for id, row := range rows {
			prev, ok := before[table][id]
			if !ok {
				out[table+" "+id] = []string{"added"}
				continue
			}
			var cols []string
			for col, v := range row {
				if !reflect.DeepEqual(prev[col], v) {
					cols = append(cols, col)
				}
			}
			if len(cols) > 0 {
				slices.Sort(cols)
				out[table+" "+id] = cols
			}
		}
	}
	for table, rows := range before {
		for id := range rows {
			if _, ok := after[table][id]; !ok {
				out[table+" "+id] = []string{"removed"}
			}
		}
	}
	return out
}

// snapshot decodes every router and load balancer of this case.
func (l *nlbLab) snapshot() labSnapshot {
	var s labSnapshot
	for _, table := range []string{"Logical_Router", "Load_Balancer"} {
		res := l.must([]ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{}}})
		for _, row := range res[0].Rows {
			if name, _ := row["name"].(string); !strings.HasPrefix(name, l.prefix) {
				continue
			}
			m, err := l.dbm.NewModel(table)
			require.NoError(l.t, err)
			info, err := l.dbm.NewModelInfo(m)
			require.NoError(l.t, err)
			require.NoError(l.t, l.dbm.Mapper.GetRowDataWithUUID(&row, info))
			switch v := m.(type) {
			case *ovn.NLBRouter:
				slices.Sort(v.LoadBalancer)
				s.Routers = append(s.Routers, *v)
			case *ovn.NLBLoadBalancer:
				s.LBs = append(s.LBs, *v)
			}
		}
	}
	slices.SortFunc(s.Routers, func(a, b ovn.NLBRouter) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(s.LBs, func(a, b ovn.NLBLoadBalancer) int { return strings.Compare(a.UUID, b.UUID) })
	return s
}

// refused applies a held write and requires err and every scoped row, with all
// its columns and _version, unchanged.
func (l *nlbLab) refused(wr ovn.NLBWrite, want error) {
	before := l.rows()
	_, err := l.apply(wr)
	require.ErrorIs(l.t, err, want)
	for _, other := range []error{ovn.ErrNLBStaleAuthority, ovn.ErrNLBEffectDrift, ovn.ErrNLBWriteRejected, ovn.ErrNLBWriteUnknown} {
		if !errors.Is(other, want) {
			require.NotErrorIs(l.t, err, other)
		}
	}
	require.Equal(l.t, before, l.rows(), "a refused write changed the server")
}

func (l *nlbLab) control(s labSnapshot) (ovn.NLBRouter, ovn.NLBLoadBalancer) {
	for _, r := range s.Routers {
		if r.UUID == l.ctrl {
			require.Len(l.t, r.LoadBalancer, 1)
			for _, lb := range s.LBs {
				if lb.UUID == r.LoadBalancer[0] {
					return r, lb
				}
			}
		}
	}
	l.t.Fatalf("control router %s or its load balancer is missing", l.ctrl)
	return ovn.NLBRouter{}, ovn.NLBLoadBalancer{}
}

func (l *nlbLab) requireEffect(uuid, target string, gen, rev int) {
	r := l.readRouter()
	require.Equal(l.t, []string{uuid}, r.LoadBalancer)
	require.Equal(l.t, l.stamp(gen, rev, ""), r.ExternalIDs)
	owned := l.readOwned()
	require.Len(l.t, owned, 1)
	want := l.effect(target, rev)
	want.UUID = uuid
	require.Equal(l.t, want, owned[0])
}

func TestNLBWriterLabCurrentWrites(t *testing.T) {
	l := newNLBLab(t, "current")
	ctrlR, ctrlLB := l.control(l.snapshot())

	uuid, err := l.apply(l.prepare(2, 1, "10.4.1.21:80"))
	require.NoError(t, err)
	l.requireEffect(uuid, "10.4.1.21:80", 2, 1)

	updated, err := l.apply(l.prepare(3, 2, "10.4.1.22:80"))
	require.NoError(t, err)
	require.Equal(t, uuid, updated)
	l.requireEffect(uuid, "10.4.1.22:80", 3, 2)

	r, lb := l.control(l.snapshot())
	require.Equal(t, ctrlR, r)
	require.Equal(t, ctrlLB, lb)
}

func TestNLBWriterLabHeldStaleUpdate(t *testing.T) {
	l := newNLBLab(t, "stale-update")
	uuid, err := l.apply(l.prepare(2, 1, "10.4.1.21:80"))
	require.NoError(t, err)

	held := l.prepare(3, 2, "10.4.1.31:80")
	_, err = l.apply(l.prepare(4, 2, "10.4.1.41:80"))
	require.NoError(t, err)

	l.refused(held, ovn.ErrNLBStaleAuthority)
	l.requireEffect(uuid, "10.4.1.41:80", 4, 2)
}

func TestNLBWriterLabHeldStaleCreate(t *testing.T) {
	l := newNLBLab(t, "stale-create")
	held := l.prepare(2, 1, "10.4.1.31:80")
	require.Nil(t, held.Current)

	uuid, err := l.apply(l.prepare(3, 1, "10.4.1.41:80"))
	require.NoError(t, err)

	l.refused(held, ovn.ErrNLBStaleAuthority)
	l.requireEffect(uuid, "10.4.1.41:80", 3, 1)
}

func TestNLBWriterLabEffectDrift(t *testing.T) {
	l := newNLBLab(t, "drift")
	uuid, err := l.apply(l.prepare(2, 1, "10.4.1.21:80"))
	require.NoError(t, err)
	held := l.prepare(3, 2, "10.4.1.31:80")

	lb := &ovn.NLBLoadBalancer{UUID: uuid, Vips: map[string]string{labVIP: "10.4.1.99:80"}}
	ops, err := l.raw.Where(lb).Update(lb, &lb.Vips)
	require.NoError(t, err)
	l.must(ops)

	l.refused(held, ovn.ErrNLBEffectDrift)
	require.Equal(t, l.stamp(2, 1, ""), l.readRouter().ExternalIDs)
}

// The withdrawal keeps the router and advances its stamp, so a create
// prepared before it cannot publish the withdrawn effect again.
func TestNLBWriterLabRetainedWithdrawnWitness(t *testing.T) {
	l := newNLBLab(t, "withdrawn")
	held := l.prepare(2, 1, "10.4.1.31:80")
	uuid, err := l.apply(l.prepare(3, 1, "10.4.1.41:80"))
	require.NoError(t, err)

	r := &ovn.NLBRouter{UUID: l.router}
	detach, err := l.raw.Where(r).Mutate(r, model.Mutation{Field: &r.LoadBalancer, Mutator: ovsdb.MutateOperationDelete, Value: []string{uuid}})
	require.NoError(t, err)
	del, err := l.raw.Where(&ovn.NLBLoadBalancer{UUID: uuid}).Delete()
	require.NoError(t, err)
	r.ExternalIDs = l.stamp(4, 2, "withdrawn")
	mark, err := l.raw.Where(r).Update(r, &r.ExternalIDs)
	require.NoError(t, err)
	l.must(l.ops(detach, del, mark))

	l.refused(held, ovn.ErrNLBStaleAuthority)
	require.Empty(t, l.readOwned())
	require.Empty(t, l.readRouter().LoadBalancer)
}

func TestNLBWriterLabRouterDeletedAfterPreparation(t *testing.T) {
	l := newNLBLab(t, "deleted")
	held := l.prepare(2, 1, "10.4.1.31:80")

	del, err := l.raw.Where(&ovn.NLBRouter{UUID: l.router}).Delete()
	require.NoError(t, err)
	l.must(del)

	l.refused(held, ovn.ErrNLBStaleAuthority)
	require.Empty(t, l.readOwned())
}

// A router recreated with the same name and stamp has a new UUID, so the old
// guard cannot select it.
func TestNLBWriterLabRouterReplacedByName(t *testing.T) {
	l := newNLBLab(t, "replaced")
	held := l.prepare(2, 1, "10.4.1.31:80")

	del, err := l.raw.Where(&ovn.NLBRouter{UUID: l.router}).Delete()
	require.NoError(t, err)
	res := l.must(l.ops(del, create(t, l.raw, &ovn.NLBRouter{
		UUID: "svc2", Name: held.Router.Name, ExternalIDs: maps.Clone(held.Router.ExternalIDs),
	})))
	replacement := res[1].UUID.GoUUID
	require.NotEqual(t, l.router, replacement)

	l.refused(held, ovn.ErrNLBStaleAuthority)
	require.Empty(t, l.readOwned())
	l.router = replacement
	got := l.readRouter()
	require.Empty(t, got.LoadBalancer)
	require.Equal(t, held.Router.ExternalIDs, got.ExternalIDs)
}

// The successor rewrites the same content under a newer grant, so only the
// router stamp advances and the load balancer guard alone would still match.
func TestNLBWriterLabHeldUpdateAfterWitnessOnlyAdvance(t *testing.T) {
	l := newNLBLab(t, "witness-only")
	uuid, err := l.apply(l.prepare(2, 1, "10.4.1.21:80"))
	require.NoError(t, err)

	held := l.prepare(3, 2, "10.4.1.31:80")
	_, err = l.apply(l.prepare(4, 1, "10.4.1.21:80"))
	require.NoError(t, err)
	require.Equal(t, *held.Current, l.readOwned()[0], "the successor changed the load balancer")

	l.refused(held, ovn.ErrNLBStaleAuthority)
	l.requireEffect(uuid, "10.4.1.21:80", 4, 1)
}

// Each case changes one guarded column after the write is prepared. Only that
// column and the row version change, and the receiver then refuses the write
// and changes nothing.
func TestNLBWriterLabSingleGuardField(t *testing.T) {
	cases := []struct {
		name          string
		create        bool
		table, column string
		want          error
		edit          func(l *nlbLab, held ovn.NLBWrite) []ovsdb.Operation
	}{
		{"router name", false, "Logical_Router", "name", ovn.ErrNLBStaleAuthority, func(l *nlbLab, _ ovn.NLBWrite) []ovsdb.Operation {
			r := &ovn.NLBRouter{UUID: l.router, Name: l.prefix + "svc-renamed"}
			ops, err := l.raw.Where(r).Update(r, &r.Name)
			require.NoError(l.t, err)
			return ops
		}},
		{"router attachment", true, "Logical_Router", "load_balancer", ovn.ErrNLBStaleAuthority, func(l *nlbLab, _ ovn.NLBWrite) []ovsdb.Operation {
			_, ctrlLB := l.control(l.snapshot())
			r := &ovn.NLBRouter{UUID: l.router}
			ops, err := l.raw.Where(r).Mutate(r, model.Mutation{Field: &r.LoadBalancer, Mutator: ovsdb.MutateOperationInsert, Value: []string{ctrlLB.UUID}})
			require.NoError(l.t, err)
			return ops
		}},
		{"load balancer protocol", false, "Load_Balancer", "protocol", ovn.ErrNLBEffectDrift, func(l *nlbLab, held ovn.NLBWrite) []ovsdb.Operation {
			udp := "udp"
			lb := &ovn.NLBLoadBalancer{UUID: held.Current.UUID, Protocol: &udp}
			ops, err := l.raw.Where(lb).Update(lb, &lb.Protocol)
			require.NoError(l.t, err)
			return ops
		}},
		{"load balancer external IDs", false, "Load_Balancer", "external_ids", ovn.ErrNLBEffectDrift, func(l *nlbLab, held ovn.NLBWrite) []ovsdb.Operation {
			lb := &ovn.NLBLoadBalancer{UUID: held.Current.UUID, ExternalIDs: map[string]string{labScopeKey: l.scope, labDigestKey: "digest-other"}}
			ops, err := l.raw.Where(lb).Update(lb, &lb.ExternalIDs)
			require.NoError(l.t, err)
			return ops
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newNLBLab(t, "field")
			held := l.prepare(2, 1, "10.4.1.31:80")
			if tc.create {
				require.Nil(t, held.Current)
			} else {
				_, err := l.apply(held)
				require.NoError(t, err)
				held = l.prepare(3, 2, "10.4.1.32:80")
				require.NotNil(t, held.Current)
			}
			row := l.router
			if tc.table == "Load_Balancer" {
				row = held.Current.UUID
			}

			before := l.rows()
			l.must(tc.edit(l, held))
			require.Equal(t, map[string][]string{tc.table + " " + row: {"_version", tc.column}}, changed(before, l.rows()),
				"the edit changed only %s", tc.column)
			l.refused(held, tc.want)
		})
	}
}
