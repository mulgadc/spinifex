package connect_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

func TestCloudShellCommand_RoundTripsTemplate(t *testing.T) {
	body, _, _ := renderTestTemplate(t)
	cmd, err := connect.CloudShellCommand(testConnectionID, "ap-southeast-2", body)
	require.NoError(t, err)

	m := regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)' \| base64 -d \| gunzip`).FindStringSubmatch(cmd)
	require.Len(t, m, 2)
	raw, err := base64.StdEncoding.DecodeString(m[1])
	require.NoError(t, err)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	got, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, body, string(got), "the command must decode to the exact template")

	assert.Contains(t, cmd, "--stack-name "+connect.StackName(testConnectionID)+" ")
	assert.Equal(t, 2, strings.Count(cmd, "--region ap-southeast-2"))
	assert.Contains(t, cmd, "CAPABILITY_NAMED_IAM")
	assert.NotContains(t, cmd, "\n")
	assert.Less(t, len(cmd), 8000)
	t.Logf("command length: %d bytes, template %d bytes", len(cmd), len(body))
}

func TestCloudShellCommand_ParsesInBash(t *testing.T) {
	body, _, _ := renderTestTemplate(t)
	cmd, err := connect.CloudShellCommand(testConnectionID, "us-east-1", body)
	require.NoError(t, err)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	out, err := exec.Command(bash, "-n", "-c", cmd).CombinedOutput()
	require.NoError(t, err, string(out))
}

func TestCloudShellCommand_RejectsBadInput(t *testing.T) {
	for _, tc := range []struct{ id, region string }{
		{"a'; echo x", "us-east-1"},
		{"", "us-east-1"},
		{testConnectionID, "us-east-1; id"},
		{testConnectionID, ""},
	} {
		_, err := connect.CloudShellCommand(tc.id, tc.region, "x")
		assert.Error(t, err, "%q %q", tc.id, tc.region)
	}
}
