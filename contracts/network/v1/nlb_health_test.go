package networkv1_test

import (
	"encoding/json"
	"testing"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNLBHealth_JSON(t *testing.T) {
	golden := `{"format_version":1,"load_balancer_id":"abc123","vpc_id":"vpc-1","generation":4,"targets":[` +
		`{"target_group_id":"tg1","ip":"10.0.1.5","port":8443,"status":"online","observed_at":"2026-01-02T03:04:05Z"},` +
		`{"target_group_id":"tg1","ip":"10.0.1.6","port":8443,"status":"unknown","observed_at":"2026-01-02T03:04:06Z"}]}`
	h := networkv1.NLBHealth{
		FormatVersion: networkv1.NLBHealthFormatVersion, LoadBalancerID: "abc123", VpcID: "vpc-1", Generation: 4,
		Targets: []networkv1.NLBTargetStatus{
			{TargetGroupID: "tg1", IP: "10.0.1.5", Port: 8443, Status: networkv1.NLBTargetOnline, ObservedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
			{TargetGroupID: "tg1", IP: "10.0.1.6", Port: 8443, Status: networkv1.NLBTargetUnknown, ObservedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)},
		},
	}
	data, err := json.Marshal(h)
	require.NoError(t, err)
	assert.JSONEq(t, golden, string(data))

	got, err := networkv1.DecodeNLBHealth([]byte(golden))
	require.NoError(t, err)
	assert.Equal(t, h, got)
}

func TestDecodeNLBHealth_RefusesUnknownVersion(t *testing.T) {
	_, err := networkv1.DecodeNLBHealth([]byte(`{"format_version":2,"load_balancer_id":"abc123"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown format version 2")
}
