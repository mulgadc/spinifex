package dns

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two callers read this predicate in opposite directions: the terminate hook
// withdraws when it is false, and the reconcile's desired set omits — and so
// prunes — when it is false. They have to agree on every state.
func TestInstanceRetainsRecords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status vm.InstanceState
		want   bool
	}{
		{name: "running", status: vm.StateRunning, want: true},
		{name: "stopping", status: vm.StateStopping, want: true},
		{name: "stopped", status: vm.StateStopped, want: true},
		{name: "shutting down", status: vm.StateShuttingDown, want: false},
		{name: "terminated", status: vm.StateTerminated, want: false},
		{name: "error", status: vm.StateError, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, InstanceRetainsRecords(tt.status))
		})
	}
}

func TestEC2Names(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "ec2-1-2-3-4.ap-southeast-2.compute.spx3.net",
		EC2PublicName("1.2.3.4", "ap-southeast-2", "spx3.net"))
	assert.Equal(t, "ip-172-31-26-216.ap-southeast-2.compute.internal",
		EC2PrivateName("172.31.26.216", "ap-southeast-2", ""))
	// A configured internal domain overrides the compute.internal default.
	assert.Equal(t, "ip-172-31-26-216.ap-southeast-2.internal.example",
		EC2PrivateName("172.31.26.216", "ap-southeast-2", "internal.example"))
}

func TestEC2Changes(t *testing.T) {
	t.Parallel()
	// Public + private both present.
	changes := EC2Changes(ActionUpsert, "ap-southeast-2", "spx3.net", "", "1.2.3.4", "172.31.26.216")
	require.Len(t, changes, 2)
	assert.Equal(t, "spx3.net", changes[0].Zone)
	assert.Equal(t, "1.2.3.4", changes[0].Value)
	assert.Equal(t, PrivateZone, changes[1].Zone)
	assert.Equal(t, "172.31.26.216", changes[1].Value)

	// No public IP → only the private record.
	changes = EC2Changes(ActionUpsert, "ap-southeast-2", "spx3.net", "", "", "172.31.26.216")
	require.Len(t, changes, 1)
	assert.Equal(t, PrivateZone, changes[0].Zone)

	// A configured internal domain is used for the private zone + name.
	changes = EC2Changes(ActionUpsert, "ap-southeast-2", "spx3.net", "internal.example", "", "172.31.26.216")
	require.Len(t, changes, 1)
	assert.Equal(t, "internal.example", changes[0].Zone)
	assert.Equal(t, "ip-172-31-26-216.ap-southeast-2.internal.example", changes[0].Name)

	// No region → nothing.
	assert.Empty(t, EC2Changes(ActionUpsert, "", "spx3.net", "", "1.2.3.4", "172.31.26.216"))
}

func TestELBNameAndChanges(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "web-lb-abc123.ap-southeast-2.elb.spx3.net",
		ELBName("", "web-lb", "abc123", "ap-southeast-2", "spx3.net"))
	assert.Equal(t, "internal-web-lb-abc123.ap-southeast-2.elb.spx3.net",
		ELBName("internal-", "web-lb", "abc123", "ap-southeast-2", "spx3.net"))

	changes := ELBChanges(ActionUpsert, "internal-web-lb-abc123.ap-southeast-2.elb.spx3.net", "spx3.net", "10.0.0.5")
	require.Len(t, changes, 1)
	assert.Equal(t, "spx3.net", changes[0].Zone)
	assert.Equal(t, "A", changes[0].Type)
	assert.Equal(t, "10.0.0.5", changes[0].Value)

	// Missing zone or frontend IP → no change (launcher-less LB, northstar off).
	assert.Empty(t, ELBChanges(ActionUpsert, "web-lb-abc123.ap-southeast-2.elb.spx3.net", "", "10.0.0.5"))
	assert.Empty(t, ELBChanges(ActionUpsert, "web-lb-abc123.ap-southeast-2.elb.spx3.net", "spx3.net", ""))
}

func TestEKSNameAndChanges(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "my-cluster.111122223333.ap-southeast-2.eks.spx3.net",
		EKSName("my-cluster", "111122223333", "ap-southeast-2", "spx3.net"))
	assert.NotEqual(t,
		EKSName("my-cluster", "111122223333", "ap-southeast-2", "spx3.net"),
		EKSName("my-cluster", "444455556666", "ap-southeast-2", "spx3.net"),
		"same-name EKS clusters in different accounts require distinct RRsets")

	changes := EKSChanges(ActionDelete, "my-cluster.111122223333.ap-southeast-2.eks.spx3.net", "spx3.net", "10.0.0.9")
	require.Len(t, changes, 1)
	assert.Equal(t, ActionDelete, changes[0].Action)
	assert.Equal(t, "spx3.net", changes[0].Zone)
	assert.Equal(t, "10.0.0.9", changes[0].Value)

	assert.Empty(t, EKSChanges(ActionUpsert, "my-cluster.ap-southeast-2.eks.spx3.net", "spx3.net", ""))
}

func TestRDSNameAndChanges(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "orders-db.111122223333.ap-southeast-2.rds.spx3.net",
		RDSName("orders-db", "111122223333", "ap-southeast-2", "spx3.net"))
	assert.NotEqual(t,
		RDSName("orders-db", "111122223333", "ap-southeast-2", "spx3.net"),
		RDSName("orders-db", "444455556666", "ap-southeast-2", "spx3.net"),
		"DB instance identifiers are unique per account, so the RRsets must differ")

	// The target is the customer ENI's private IP: it survives a VM replace, so
	// the record does not have to be rewritten when the instance is rebuilt.
	changes := RDSChanges(ActionUpsert, "orders-db.111122223333.ap-southeast-2.rds.spx3.net", "spx3.net", "10.0.5.20")
	require.Len(t, changes, 1)
	assert.Equal(t, ActionUpsert, changes[0].Action)
	assert.Equal(t, "spx3.net", changes[0].Zone)
	assert.Equal(t, "A", changes[0].Type)
	assert.Equal(t, "10.0.5.20", changes[0].Value)

	// A deployment with no base domain, or an instance whose ENI IP is not known
	// yet, yields no change rather than a record pointing nowhere.
	assert.Empty(t, RDSChanges(ActionUpsert, "orders-db.111122223333.ap-southeast-2.rds.spx3.net", "", "10.0.5.20"))
	assert.Empty(t, RDSChanges(ActionUpsert, "orders-db.111122223333.ap-southeast-2.rds.spx3.net", "spx3.net", ""))
	assert.Empty(t, RDSChanges(ActionUpsert, "", "spx3.net", "10.0.5.20"))
}

func TestServiceEndpointNamesSharesTheAdminSANList(t *testing.T) {
	t.Parallel()
	got := ServiceEndpointNames("us-east-1", "spinifex.internal")
	assert.Equal(t, []string{
		"ecr.us-east-1.spinifex.internal",
		"ec2.us-east-1.spinifex.internal",
		"sts.us-east-1.spinifex.internal",
		"elasticloadbalancing.us-east-1.spinifex.internal",
		"ecs.us-east-1.spinifex.internal",
		"eks.us-east-1.spinifex.internal",
		"acm.us-east-1.spinifex.internal",
		"ssm.us-east-1.spinifex.internal",
		"servicequotas.us-east-1.spinifex.internal",
	}, got)

	assert.Nil(t, ServiceEndpointNames("", "spinifex.internal"))
	assert.Nil(t, ServiceEndpointNames("us-east-1", ""))
}

func TestServiceEndpointChanges(t *testing.T) {
	t.Parallel()
	addrs := []string{"10.0.0.1", "10.0.0.2"}
	changes := ServiceEndpointChanges("us-east-1", "spinifex.internal", addrs)
	require.Len(t, changes, len(ServiceEndpointNames("us-east-1", "spinifex.internal")))

	for _, c := range changes {
		assert.Equal(t, ActionUpsertSet, c.Action, "the multi-node target needs the set-valued action")
		assert.Equal(t, "spinifex.internal", c.Zone)
		assert.Equal(t, "A", c.Type)
		assert.Equal(t, addrs, c.Values)
		assert.Empty(t, c.Value, "the single-value field is unused for a set-valued change")
	}

	names := make([]string, 0, len(changes))
	for _, c := range changes {
		names = append(names, c.Name)
	}
	assert.Contains(t, names, "ec2.us-east-1.spinifex.internal")
	assert.Contains(t, names, "ecr.us-east-1.spinifex.internal")

	assert.Empty(t, ServiceEndpointChanges("", "spinifex.internal", addrs))
	assert.Empty(t, ServiceEndpointChanges("us-east-1", "", addrs))
	assert.Empty(t, ServiceEndpointChanges("us-east-1", "spinifex.internal", nil))
}

func TestRelativeLabel(t *testing.T) {
	t.Parallel()
	assert.Empty(t, relativeLabel("spx3.net", "spx3.net"))
	assert.Empty(t, relativeLabel("spx3.net.", "spx3.net"))
	assert.Equal(t, "ec2-1-2-3-4.ap-southeast-2.compute.",
		relativeLabel("ec2-1-2-3-4.ap-southeast-2.compute.spx3.net", "spx3.net"))
	assert.Equal(t, "ip-10-0-0-1.ap-southeast-2.",
		relativeLabel("ip-10-0-0-1.ap-southeast-2.compute.internal", "compute.internal"))
}
