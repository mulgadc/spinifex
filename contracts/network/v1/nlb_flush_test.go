package networkv1_test

import (
	"encoding/json"
	"testing"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNLBFlush_JSON(t *testing.T) {
	golden := `{"format_version":1,"vpc_id":"vpc-1","load_balancer_id":"abc123","nb_cfg":7,"flows":[` +
		`{"vip":"10.0.1.4","port":443,"protocol":"tcp","target_ip":"10.0.1.5","target_port":8443}]}`
	f := networkv1.NLBFlush{
		FormatVersion: networkv1.NLBFlushFormatVersion, VpcID: "vpc-1", LoadBalancerID: "abc123", NbCfg: 7,
		Flows: []networkv1.NLBFlushFlow{{VIP: "10.0.1.4", Port: 443, Protocol: "tcp", TargetIP: "10.0.1.5", TargetPort: 8443}},
	}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(data))

	got, err := networkv1.DecodeNLBFlush([]byte(golden))
	require.NoError(t, err)
	assert.Equal(t, f, got)
}

func TestNLBFlushSubject(t *testing.T) {
	assert.Equal(t, "vpc.nlb-flush", networkv1.NLBFlushSubject)
}

func TestDecodeNLBFlush_RefusesUnknownVersion(t *testing.T) {
	_, err := networkv1.DecodeNLBFlush([]byte(`{"format_version":2,"load_balancer_id":"abc123"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown format version 2")
}
