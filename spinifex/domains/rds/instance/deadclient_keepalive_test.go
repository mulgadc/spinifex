package instance

//test:in-package — reads the resolved set off the stored record, which is the
// set the guest agent is handed at boot and installs as its include.

import (
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The longest a server may keep the sessions and row locks of a client whose
// host went silent, counted from the client's last packet.
const deadClientReleaseBound = 600

// Linux closes an idle socket whose peer is silent after idle + interval x count
// seconds. A 0 takes the kernel default, 7200 + 75 x 9.
func deadClientReleaseSeconds(t *testing.T, values map[string]string) int {
	t.Helper()
	kernel := map[string]int{"tcp_keepalives_idle": 7200, "tcp_keepalives_interval": 75, "tcp_keepalives_count": 9}
	got := map[string]int{}
	for name, fallback := range kernel {
		got[name] = fallback
		raw, ok := values[name]
		if !ok {
			continue
		}
		n, err := strconv.Atoi(raw)
		require.NoError(t, err, "%s = %q", name, raw)
		if n > 0 {
			got[name] = n
		}
	}
	return got["tcp_keepalives_idle"] + got["tcp_keepalives_interval"]*got["tcp_keepalives_count"]
}

func resolvedValues(params []Parameter) map[string]string {
	out := make(map[string]string, len(params))
	for _, p := range params {
		out[p.Name] = p.Value
	}
	return out
}

// An instance on the default group must free a dead client's sessions inside
// the bound, with the values AWS ships in default.postgres18.
func TestCreateDBInstance_DefaultGroupFreesADeadClientInsideTheBound(t *testing.T) {
	t.Parallel()
	h := newCreateHarness(t, testBaseDomain)

	_, err := h.svc.CreateDBInstance(t.Context(), validCreateInput(), testAccountID)
	require.NoError(t, err)

	values := resolvedValues(h.record(t, testDBInstanceID).Bootstrap.ResolvedParameters)
	want := map[string]string{
		"tcp_keepalives_idle":     "300",
		"tcp_keepalives_interval": "30",
		"tcp_keepalives_count":    "2",
	}
	for name, value := range want {
		assert.Equal(t, value, values[name], "the guest is handed %s", name)
	}
	release := deadClientReleaseSeconds(t, values)
	assert.LessOrEqual(t, release, deadClientReleaseBound,
		"a dead client's sessions are released %d s after its last packet", release)

	described := describedParameters(t, h, testDefaultPG)
	for name, value := range want {
		require.Contains(t, described, name)
		assert.Equal(t, value, aws.StringValue(described[name].ParameterValue), "DescribeDBParameters reports %s", name)
		assert.Equal(t, ParameterSourceEngineDefault, aws.StringValue(described[name].Source))
	}
}

// A customer group still decides the values, even ones that release a dead
// client later than the platform bound. PostgreSQL reads a leading 0 as octal,
// so the value the API parsed reaches the guest as plain decimal.
func TestCreateDBInstance_CustomerGroupOverridesTheKeepaliveDefaults(t *testing.T) {
	t.Parallel()
	h := newCreateHarness(t, testBaseDomain)
	_, err := h.svc.CreateDBParameterGroup(t.Context(), parameterGroupInput(testParameterGroup), testAccountID)
	require.NoError(t, err)
	_, err = h.svc.ModifyDBParameterGroup(t.Context(), modifyParameters(testParameterGroup,
		parameter("tcp_keepalives_idle", "3600", ""),
		parameter("tcp_keepalives_interval", "60", ""),
		parameter("tcp_keepalives_count", "08", ""),
	), testAccountID)
	require.NoError(t, err)

	input := validCreateInput()
	input.DBParameterGroupName = aws.String(testParameterGroup)
	_, err = h.svc.CreateDBInstance(t.Context(), input, testAccountID)
	require.NoError(t, err)

	values := resolvedValues(h.record(t, testDBInstanceID).Bootstrap.ResolvedParameters)
	assert.Equal(t, "3600", values["tcp_keepalives_idle"])
	assert.Equal(t, "60", values["tcp_keepalives_interval"])
	assert.Equal(t, "8", values["tcp_keepalives_count"])
}
