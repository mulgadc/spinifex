package migrationv1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCapabilitySubjectsAreDistinctPerRole(t *testing.T) {
	require.Equal(t, "migration.v1.Capability.awsgw.node-1", CapabilitySubject(RoleGateway, "node-1"))
	require.Equal(t, "migration.v1.Capability.daemon.node-1", CapabilitySubject(RoleDaemon, "node-1"))
	require.True(t, ValidCapabilityRole(RoleGateway))
	require.True(t, ValidCapabilityRole(RoleDaemon))
	require.False(t, ValidCapabilityRole("vpcd"))
}

func TestValidCapabilityNode(t *testing.T) {
	require.True(t, ValidCapabilityNode("node-1"))
	for _, bad := range []string{"", "a.b", "*", ">", "a b"} {
		require.False(t, ValidCapabilityNode(bad), bad)
	}
}

func TestValidMissing(t *testing.T) {
	for _, ok := range []string{MissingAdmissionSeal, MissingParticipantComposition, MissingParticipantRoutes, MissingCleanupLoop, MissingOwnerWiring} {
		require.True(t, ValidMissing(ok), ok)
	}
	require.False(t, ValidMissing("bucket unreadable"))
}

func TestCapabilityJSONContract(t *testing.T) {
	data, err := json.Marshal(CapabilityRequest{Node: "node-1", Role: RoleDaemon, CorrelationRef: "r-1"})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":"node-1","role":"daemon","correlation_ref":"r-1"}`, string(data))

	data, err = json.Marshal(CapabilityReply{Node: "node-1", Role: RoleGateway, ContractVersion: 1, Missing: []string{MissingAdmissionSeal}})
	require.NoError(t, err)
	require.JSONEq(t, `{"node":"node-1","role":"awsgw","contract_version":1,"missing":["admission-seal"]}`, string(data))
}
