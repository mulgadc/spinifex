package ovn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// Guarded NLB write outcomes. Each one leaves the pass incomplete; the next
// pass reads the router and the load balancer again before it writes.
var (
	// ErrNLBStaleAuthority: the router witness no longer matches the prepared row.
	ErrNLBStaleAuthority = errors.New("ovn: NLB router witness changed after it was read")
	// ErrNLBEffectDrift: the owned load balancer no longer matches the prepared row.
	ErrNLBEffectDrift = errors.New("ovn: owned NLB load balancer changed after it was read")
	// ErrNLBWriteRejected: the server refused an operation other than a guard.
	ErrNLBWriteRejected = errors.New("ovn: NLB write rejected")
	// ErrNLBWriteUnknown: no complete reply arrived, so the write may have committed.
	ErrNLBWriteUnknown = errors.New("ovn: NLB write outcome unknown")
)

// NLBRouter is the guarded writer's view of a Logical_Router. The router is
// the witness: its UUID, name, external IDs and load balancers are compared.
type NLBRouter struct {
	UUID         string            `ovsdb:"_uuid"`
	Name         string            `ovsdb:"name"`
	LoadBalancer []string          `ovsdb:"load_balancer"`
	ExternalIDs  map[string]string `ovsdb:"external_ids"`
}

// NLBLoadBalancer is the guarded writer's view of a Load_Balancer.
type NLBLoadBalancer struct {
	UUID        string            `ovsdb:"_uuid"`
	Name        string            `ovsdb:"name"`
	Vips        map[string]string `ovsdb:"vips"`
	Protocol    *string           `ovsdb:"protocol"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// NLBDatabaseModel is the two-table model of the guarded NLB writer. It is
// separate from nbdb.FullDatabaseModel, so ordinary clients keep their schema.
func NLBDatabaseModel() (model.ClientDBModel, error) {
	return model.NewClientDBModel("OVN_Northbound", map[string]model.Model{
		"Logical_Router": &NLBRouter{},
		"Load_Balancer":  &NLBLoadBalancer{},
	})
}

// NLBWrite is one prepared guarded write. Router and Current are the rows as
// read; the transaction aborts when either changed before it commits.
type NLBWrite struct {
	Router NLBRouter
	// Stamp replaces the router's external IDs in the same transaction.
	Stamp map[string]string
	// Current is the owned load balancer to update, or nil to create Effect.
	Current *NLBLoadBalancer
	// Effect is the wanted name, VIPs, protocol and external IDs.
	Effect NLBLoadBalancer
}

// NLBWriter sends guarded NLB writes over its own Northbound connection.
type NLBWriter struct {
	client  client.Client
	dbModel model.DatabaseModel
}

// ConnectNLBWriter opens a connection with the NLB model and no monitor. It
// fails when the server schema lacks Load_Balancer or the router's load_balancer.
func ConnectNLBWriter(ctx context.Context, endpoint string) (*NLBWriter, error) {
	clientModel, err := NLBDatabaseModel()
	if err != nil {
		return nil, fmt.Errorf("NLB database model: %w", err)
	}
	c, err := client.NewOVSDBClient(clientModel, client.WithEndpoint(endpoint))
	if err != nil {
		return nil, fmt.Errorf("NLB OVSDB client: %w", err)
	}
	if err := c.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connect NLB writer to %s: %w", endpoint, err)
	}
	dbModel, errs := model.NewDatabaseModel(c.Schema(), clientModel)
	if len(errs) > 0 {
		c.Close()
		return nil, fmt.Errorf("NLB database model: %w", errors.Join(errs...))
	}
	return &NLBWriter{client: c, dbModel: dbModel}, nil
}

// Close ends the writer's connection.
func (w *NLBWriter) Close() { w.client.Close() }

// ReadRouter returns the router with uuid from the server, or nil when the
// server has no such row.
func (w *NLBWriter) ReadRouter(ctx context.Context, uuid string) (*NLBRouter, error) {
	rows, err := w.selectRows(ctx, "Logical_Router",
		ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: uuid}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := &NLBRouter{}
	if err := w.decode("Logical_Router", rows[0], r); err != nil {
		return nil, err
	}
	return r, nil
}

// ReadRouters returns, from the server, every router named name. Router names
// have no unique index, so a caller must handle more than one row.
func (w *NLBWriter) ReadRouters(ctx context.Context, name string) ([]NLBRouter, error) {
	rows, err := w.selectRows(ctx, "Logical_Router",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
	if err != nil {
		return nil, err
	}
	out := make([]NLBRouter, len(rows))
	for i, row := range rows {
		if err := w.decode("Logical_Router", row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReadLoadBalancers returns, from the server, every load balancer whose
// external IDs map key to value.
func (w *NLBWriter) ReadLoadBalancers(ctx context.Context, key, value string) ([]NLBLoadBalancer, error) {
	rows, err := w.selectRows(ctx, "Load_Balancer", ovsdb.Condition{
		Column:   "external_ids",
		Function: ovsdb.ConditionIncludes,
		Value:    ovsdb.OvsMap{GoMap: map[any]any{key: value}},
	})
	if err != nil {
		return nil, err
	}
	out := make([]NLBLoadBalancer, len(rows))
	for i, row := range rows {
		if err := w.decode("Load_Balancer", row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (w *NLBWriter) selectRows(ctx context.Context, table string, cond ovsdb.Condition) ([]ovsdb.Row, error) {
	op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{cond}}
	results, err := w.client.Transact(ctx, op)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	}
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", table, err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("select %s: empty reply", table)
	}
	return results[0].Rows, nil
}

func (w *NLBWriter) decode(table string, row ovsdb.Row, out model.Model) error {
	info, err := w.dbModel.NewModelInfo(out)
	if err != nil {
		return fmt.Errorf("decode %s: %w", table, err)
	}
	if err := w.dbModel.Mapper.GetRowDataWithUUID(&row, info); err != nil {
		return fmt.Errorf("decode %s: %w", table, err)
	}
	return nil
}

// Apply sends wr as one transaction and returns the owned load balancer's
// UUID. A refused or unconfirmed write returns one of the ErrNLB errors.
func (w *NLBWriter) Apply(ctx context.Context, wr NLBWrite) (string, error) {
	ops, err := w.guardedOps(wr)
	if err != nil {
		return "", err
	}
	results, err := w.client.Transact(ctx, ops...)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNLBWriteUnknown, err)
	}
	if err := classifyNLBResults(results, ops, wr.Current != nil); err != nil {
		return "", err
	}
	if wr.Current != nil {
		return wr.Current.UUID, nil
	}
	i := slices.IndexFunc(ops, func(op ovsdb.Operation) bool { return op.Op == ovsdb.OperationInsert })
	if i < 0 || results[i].UUID.GoUUID == "" {
		return "", fmt.Errorf("%w: insert returned no UUID", ErrNLBWriteUnknown)
	}
	return results[i].UUID.GoUUID, nil
}

// nlbEffectNamedUUID names the inserted load balancer inside its transaction.
const nlbEffectNamedUUID = "nlb_effect"

// guardedOps compiles wr. Operation 0 waits on the exact router; an update's
// operation 1 waits on the exact owned load balancer. Effects come after both.
func (w *NLBWriter) guardedOps(wr NLBWrite) ([]ovsdb.Operation, error) {
	if wr.Router.UUID == "" || len(wr.Stamp) == 0 {
		return nil, errors.New("ovn: NLB write needs the router UUID and a stamp")
	}
	timeout := 0
	router := &NLBRouter{
		UUID:         wr.Router.UUID,
		Name:         wr.Router.Name,
		LoadBalancer: slices.Clone(wr.Router.LoadBalancer),
		ExternalIDs:  maps.Clone(wr.Router.ExternalIDs),
	}
	ops, err := w.client.Where(router).Wait(ovsdb.WaitConditionEqual, &timeout, router,
		&router.Name, &router.ExternalIDs, &router.LoadBalancer)
	if err != nil {
		return nil, fmt.Errorf("NLB router guard: %w", err)
	}

	effect := wr.Effect
	if wr.Current != nil {
		if !slices.Contains(wr.Router.LoadBalancer, wr.Current.UUID) {
			return nil, errors.New("ovn: NLB update target is not attached to the router")
		}
		cur := *wr.Current
		guard, err := w.client.Where(&cur).Wait(ovsdb.WaitConditionEqual, &timeout, &cur,
			&cur.Vips, &cur.Protocol, &cur.ExternalIDs)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer guard: %w", err)
		}
		effect.UUID = cur.UUID
		update, err := w.client.Where(&effect).Update(&effect, &effect.Vips, &effect.Protocol, &effect.ExternalIDs)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer update: %w", err)
		}
		ops = append(ops, guard...)
		ops = append(ops, update...)
	} else {
		effect.UUID = nlbEffectNamedUUID
		create, err := w.client.Create(&effect)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer insert: %w", err)
		}
		attach, err := w.client.Where(router).Mutate(router, model.Mutation{
			Field: &router.LoadBalancer, Mutator: ovsdb.MutateOperationInsert, Value: []string{nlbEffectNamedUUID},
		})
		if err != nil {
			return nil, fmt.Errorf("NLB router attach: %w", err)
		}
		ops = append(ops, create...)
		ops = append(ops, attach...)
	}

	stamped := &NLBRouter{UUID: wr.Router.UUID, ExternalIDs: maps.Clone(wr.Stamp)}
	stamp, err := w.client.Where(stamped).Update(stamped, &stamped.ExternalIDs)
	if err != nil {
		return nil, fmt.Errorf("NLB router stamp: %w", err)
	}
	return append(ops, stamp...), nil
}

// classifyNLBResults maps a transaction reply to a guarded write outcome by
// the index of the first failed result, never by the operation's type alone.
func classifyNLBResults(results []ovsdb.OperationResult, ops []ovsdb.Operation, update bool) error {
	for i, r := range results {
		if r.Error == "" {
			continue
		}
		switch {
		case i == 0 && r.Error == waitTimedOutError:
			return ErrNLBStaleAuthority
		case update && i == 1 && r.Error == waitTimedOutError:
			return ErrNLBEffectDrift
		case i >= len(ops):
			return fmt.Errorf("%w: commit: %s: %s", ErrNLBWriteRejected, r.Error, r.Details)
		default:
			return fmt.Errorf("%w: %s on %s at index %d: %s: %s",
				ErrNLBWriteRejected, ops[i].Op, ops[i].Table, i, r.Error, r.Details)
		}
	}
	if len(results) < len(ops) {
		return fmt.Errorf("%w: %d results for %d operations", ErrNLBWriteUnknown, len(results), len(ops))
	}
	return nil
}
