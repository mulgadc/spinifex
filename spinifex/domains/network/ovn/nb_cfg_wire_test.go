package ovn

import (
	"encoding/json"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ovsdb-server rejects a mutate without a where member, and the in-memory
// test server does not, so the wire form of each operation is checked here.
func TestNBCfgOps_EveryOperationCarriesWhere(t *testing.T) {
	byUUID := []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: "a3c1a6c4-2b0e-4b1f-9a51-0d5c3e9f7b21"}}}
	for name, tc := range map[string]struct {
		where []ovsdb.Condition
		wire  string
	}{
		"cached row":    {byUUID, `[["_uuid","==",["uuid","a3c1a6c4-2b0e-4b1f-9a51-0d5c3e9f7b21"]]]`},
		"no cached row": {allNBGlobalRows, `[["_uuid","!=",["uuid","00000000-0000-0000-0000-000000000000"]]]`},
	} {
		t.Run(name, func(t *testing.T) {
			for _, op := range nbCfgOps(tc.where) {
				data, err := json.Marshal(op)
				require.NoError(t, err)
				var wire map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(data, &wire))
				require.Contains(t, wire, "where", "%s on %s", op.Op, op.Table)
				assert.JSONEq(t, tc.wire, string(wire["where"]))
			}
		})
	}
}

func TestWithOperationErrors_NamesTheFailedOperation(t *testing.T) {
	ops := nbCfgOps(nil)
	results := []ovsdb.OperationResult{{Error: "syntax error", Details: "required where member is missing"}, {}}
	opErrs, err := ovsdb.CheckOperationResults(results, ops)
	require.Error(t, err)
	got := withOperationErrors(err, opErrs)
	assert.ErrorContains(t, got, "mutate on NB_Global")
	assert.ErrorContains(t, got, "required where member is missing")
}
