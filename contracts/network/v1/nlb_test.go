package networkv1_test

import (
	"encoding/json"
	"testing"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNLBIntentBucket(t *testing.T) {
	assert.Equal(t, "spinifex-vpc-nlb-intents", networkv1.NLBIntentBucket)
	assert.Equal(t, 1, networkv1.NLBIntentFormatVersion)
}

func TestNLBIntent_JSON(t *testing.T) {
	golden := `{"format_version":1,"account_id":"123456789012","vpc_id":"vpc-1","load_balancer_id":"abc123","generation":3,` +
		`"security_group_ids":["sg-1"],"inbound_rules":[{"protocol":"tcp","from_port":443,"to_port":443,"cidr":"10.0.0.0/16"},` +
		`{"protocol":"-1","from_port":0,"to_port":0,"source_security_group_id":"sg-2"},` +
		`{"protocol":"udp","from_port":53,"to_port":53,"prefix_list_id":"pl-63a5400a"}],"mappings":[{"subnet_id":"subnet-a","availability_zone":"ap-southeast-2a",` +
		`"private_vip":"10.0.1.10","public_vip":"","listeners":[{"protocol":"tcp","port":443,"target_group_id":"tg1",` +
		`"stickiness":{"enabled":true,"type":"source_ip"},` +
		`"health_check":{"enabled":true,"protocol":"TCP","port":"traffic-port","interval_seconds":30,"timeout_seconds":10,` +
		`"healthy_threshold":5,"unhealthy_threshold":2},"backends":[{"ip":"10.0.1.5","port":8443}]}]}]}`
	in := networkv1.NLBIntent{
		FormatVersion:    networkv1.NLBIntentFormatVersion,
		AccountID:        "123456789012",
		VpcID:            "vpc-1",
		LoadBalancerID:   "abc123",
		Generation:       3,
		SecurityGroupIDs: []string{"sg-1"},
		InboundRules: []networkv1.NLBRule{
			{Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "10.0.0.0/16"},
			{Protocol: "-1", SourceSecurityGroupID: "sg-2"},
			{Protocol: "udp", FromPort: 53, ToPort: 53, PrefixListID: "pl-63a5400a"},
		},
		Mappings: []networkv1.NLBMapping{{
			SubnetID: "subnet-a", AvailabilityZone: "ap-southeast-2a", PrivateVIP: "10.0.1.10",
			Listeners: []networkv1.NLBListener{{
				Protocol: "tcp", Port: 443, TargetGroupID: "tg1",
				Stickiness: networkv1.NLBStickiness{Enabled: true, Type: "source_ip"},
				HealthCheck: networkv1.NLBHealthCheck{
					Enabled: true, Protocol: "TCP", Port: "traffic-port",
					IntervalSeconds: 30, TimeoutSeconds: 10, HealthyThreshold: 5, UnhealthyThreshold: 2,
				},
				Backends: []networkv1.NLBBackend{{IP: "10.0.1.5", Port: 8443}},
			}},
		}},
	}

	marshaled, err := json.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(marshaled))

	decoded, err := networkv1.DecodeNLBIntent([]byte(golden))
	require.NoError(t, err)
	assert.Equal(t, in, decoded)
}

func TestDecodeNLBIntent_RefusesUnknownVersion(t *testing.T) {
	_, err := networkv1.DecodeNLBIntent([]byte(`{"format_version":2,"load_balancer_id":"abc123"}`))
	require.Error(t, err)
	_, err = networkv1.DecodeNLBIntent([]byte(`{"load_balancer_id":"abc123"}`))
	require.Error(t, err)
}

func TestNLBStickiness_SourceIPNeedsEnabledAndType(t *testing.T) {
	assert.True(t, networkv1.NLBStickiness{Enabled: true, Type: "source_ip"}.SourceIP())
	assert.False(t, networkv1.NLBStickiness{Enabled: false, Type: "source_ip"}.SourceIP())
	assert.False(t, networkv1.NLBStickiness{Enabled: true, Type: "source_ip_dest_ip"}.SourceIP())
}

func TestNLBApplied_JSON(t *testing.T) {
	golden := `{"format_version":1,"load_balancer_id":"abc123","vpc_id":"vpc-1","generation":7}`
	in := networkv1.NLBApplied{FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: "abc123", VpcID: "vpc-1", Generation: 7}

	marshaled, err := json.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(marshaled))

	decoded, err := networkv1.DecodeNLBApplied([]byte(golden))
	require.NoError(t, err)
	assert.Equal(t, in, decoded)
	assert.Equal(t, "spinifex-vpc-nlb-applied", networkv1.NLBAppliedBucket)
}

func TestDecodeNLBApplied_RefusesUnknownVersion(t *testing.T) {
	_, err := networkv1.DecodeNLBApplied([]byte(`{"format_version":2,"load_balancer_id":"abc123"}`))
	require.Error(t, err)
	_, err = networkv1.DecodeNLBApplied([]byte(`{"load_balancer_id":"abc123"}`))
	require.Error(t, err)
}

func TestNLBApplied_AbsentJSON(t *testing.T) {
	golden := `{"format_version":1,"load_balancer_id":"abc123","vpc_id":"vpc-1","generation":8,"absent":true}`
	in := networkv1.NLBApplied{FormatVersion: networkv1.NLBAppliedFormatVersion, LoadBalancerID: "abc123", VpcID: "vpc-1", Generation: 8, Absent: true}

	marshaled, err := json.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(marshaled))

	decoded, err := networkv1.DecodeNLBApplied([]byte(golden))
	require.NoError(t, err)
	assert.True(t, decoded.Absent)

	old, err := networkv1.DecodeNLBApplied([]byte(`{"format_version":1,"load_balancer_id":"abc123","vpc_id":"vpc-1","generation":7}`))
	require.NoError(t, err)
	assert.False(t, old.Absent, "a record without the field reads as present")
}

func TestNLBIntent_DeletingJSON(t *testing.T) {
	in := networkv1.NLBIntent{FormatVersion: networkv1.NLBIntentFormatVersion, LoadBalancerID: "abc123", VpcID: "vpc-1", Generation: 2, Deleting: true}
	marshaled, err := json.Marshal(in)
	require.NoError(t, err)
	assert.Contains(t, string(marshaled), `"deleting":true`)

	live, err := json.Marshal(networkv1.NLBIntent{FormatVersion: 1, LoadBalancerID: "abc123"})
	require.NoError(t, err)
	assert.NotContains(t, string(live), "deleting", "a live intent keeps its stored form")

	decoded, err := networkv1.DecodeNLBIntent([]byte(`{"format_version":1,"load_balancer_id":"abc123","vpc_id":"vpc-1"}`))
	require.NoError(t, err)
	assert.False(t, decoded.Deleting)
}

func TestNLBIntent_HealthJSON(t *testing.T) {
	golden := `{"format_version":1,"account_id":"1","vpc_id":"vpc-1","load_balancer_id":"abc","generation":1,` +
		`"security_group_ids":null,"inbound_rules":null,"mappings":null,` +
		`"health_sources":[{"subnet_id":"subnet-a","ip":"10.0.1.11"}],` +
		`"health_targets":[{"target_group_id":"tg1","ip":"10.0.1.5","port":8443,"subnet_id":"subnet-a"},` +
		`{"target_group_id":"tg1","ip":"192.0.2.9","port":80,"prober":true}],` +
		`"probe_sources":[{"subnet_id":"subnet-a","ip":"10.0.1.12"}]}`
	in := networkv1.NLBIntent{
		FormatVersion: networkv1.NLBIntentFormatVersion, AccountID: "1", VpcID: "vpc-1", LoadBalancerID: "abc", Generation: 1,
		HealthSources: []networkv1.NLBHealthSource{{SubnetID: "subnet-a", IP: "10.0.1.11"}},
		HealthTargets: []networkv1.NLBHealthTarget{
			{TargetGroupID: "tg1", IP: "10.0.1.5", Port: 8443, SubnetID: "subnet-a"},
			{TargetGroupID: "tg1", IP: "192.0.2.9", Port: 80, Prober: true},
		},
		ProbeSources: []networkv1.NLBHealthSource{{SubnetID: "subnet-a", IP: "10.0.1.12"}},
	}
	marshaled, err := json.Marshal(in)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(marshaled))

	decoded, err := networkv1.DecodeNLBIntent([]byte(golden))
	require.NoError(t, err)
	assert.Equal(t, in, decoded)

	plain, err := json.Marshal(networkv1.NLBIntent{FormatVersion: 1})
	require.NoError(t, err)
	assert.NotContains(t, string(plain), "health_")
	assert.NotContains(t, string(plain), "probe_")
}
