package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/operator/cli"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const storageDeprecationNote = "spx admin storage status is deprecated; use spx admin s3 status\n"

// withNodeConfig points the CLI at path as this node's config for one test.
func withNodeConfig(t *testing.T, path string) {
	t.Helper()
	viper.Set("config", path)
	t.Cleanup(viper.Reset)
}

func fixedSource(cluster *predastore.ClusterStatus, err error) predastore.StatusSource {
	return func(context.Context) (*predastore.ClusterStatus, error) { return cluster, err }
}

// fixedStore is a Predastore store whose status source returns cluster or err.
func fixedStore(t *testing.T, cluster *predastore.ClusterStatus, err error) *predastore.Store {
	t.Helper()
	store, buildErr := predastore.New(t.Context(), predastore.Config{
		Host: "https://predastore.invalid", Region: "us-west-1", AccessKey: "AKIATEST", SecretKey: "test",
		StatusSource: fixedSource(cluster, err),
	})
	require.NoError(t, buildErr)
	return store
}

func leaderCluster() *predastore.ClusterStatus {
	return &predastore.ClusterStatus{
		Encoding: predastore.Encoding{Type: "Reed-Solomon", DataShards: 2, ParityShards: 1},
		MetaNodes: []predastore.MetaNode{
			{ID: 1, Host: "10.0.0.1", Port: 6660, Healthy: true, State: "Leader", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "119"},
			{ID: 2, Host: "10.0.0.2", Port: 6660, Healthy: true, State: "Follower", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "120"},
		},
		BlobNodes: []predastore.BlobNode{{ID: 1, Host: "10.0.0.1", Port: 9991}},
	}
}

func degradedCluster() *predastore.ClusterStatus {
	c := leaderCluster()
	c.MetaNodes = append(c.MetaNodes, predastore.MetaNode{ID: 3, Host: "10.0.0.3", Port: 6660})
	return c
}

// storageStatusGolden is the output of spx admin storage status for
// degradedCluster before spx admin s3 status existed.
const storageStatusGolden = `Encoding:        Reed-Solomon RS(2,1)
Meta Nodes:      3
Blob Nodes:      1
Cluster Health:  Degraded

Meta Nodes
NODE  HOST      PORT  HEALTH       STATE     LEADER  TERM  COMMIT INDEX  APPLIED INDEX
1     10.0.0.1  6660  Healthy      Leader    1       4     120           119
2     10.0.0.2  6660  Healthy      Follower  1       4     120           120
3     10.0.0.3  6660  Unreachable  -         -       -     -             -

Blob Nodes
NODE  HOST      PORT
1     10.0.0.1  9991
`

// The Predastore section of s3 status, and the deprecated storage status, print
// what storage status printed for the same input before s3 status existed.
func TestS3StatusPredastoreSectionMatchesStorageStatus(t *testing.T) {
	noBlobs := leaderCluster()
	noBlobs.BlobNodes = nil
	tests := []struct {
		name    string
		cluster *predastore.ClusterStatus
		golden  string
	}{
		{"healthy", leaderCluster(), `Encoding:        Reed-Solomon RS(2,1)
Meta Nodes:      2
Blob Nodes:      1
Cluster Health:  Healthy

Meta Nodes
NODE  HOST      PORT  HEALTH   STATE     LEADER  TERM  COMMIT INDEX  APPLIED INDEX
1     10.0.0.1  6660  Healthy  Leader    1       4     120           119
2     10.0.0.2  6660  Healthy  Follower  1       4     120           120

Blob Nodes
NODE  HOST      PORT
1     10.0.0.1  9991
`},
		{"degraded", degradedCluster(), storageStatusGolden},
		{"no blob nodes", noBlobs, `Encoding:        Reed-Solomon RS(2,1)
Meta Nodes:      2
Blob Nodes:      0
Cluster Health:  Healthy

Meta Nodes
NODE  HOST      PORT  HEALTH   STATE     LEADER  TERM  COMMIT INDEX  APPLIED INDEX
1     10.0.0.1  6660  Healthy  Leader    1       4     120           119
2     10.0.0.2  6660  Healthy  Follower  1       4     120           120

Blob Nodes
No blob nodes configured.
`},
		{"no meta nodes or coding", &predastore.ClusterStatus{BlobNodes: []predastore.BlobNode{{ID: 4, Host: "blob.example", Port: 1}}}, `Encoding:        -
Meta Nodes:      0
Blob Nodes:      1
Cluster Health:  Unknown

Meta Nodes
NODE  HOST  PORT  HEALTH  STATE  LEADER  TERM  COMMIT INDEX  APPLIED INDEX

Blob Nodes
NODE  HOST          PORT
4     blob.example  1
`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var s3Out bytes.Buffer
			_ = cli.S3Status(t.Context(), fixedStore(t, tc.cluster, nil), &s3Out)
			_, section, found := strings.Cut(s3Out.String(), "\nPredastore\n")
			require.True(t, found, "no Predastore section in:\n%s", s3Out.String())
			assert.Equal(t, tc.golden, section)

			var storageOut bytes.Buffer
			require.NoError(t, cli.StorageStatus(t.Context(), "https://gateway.invalid", fixedSource(tc.cluster, nil), &storageOut))
			assert.Equal(t, tc.golden, storageOut.String())
		})
	}
}

func TestS3StatusExitStatusFollowsHealth(t *testing.T) {
	tests := []struct {
		name       string
		cluster    *predastore.ClusterStatus
		sourceErr  error
		wantHealth string
		wantErr    bool
	}{
		{"healthy", leaderCluster(), nil, "healthy", false},
		{"degraded", degradedCluster(), nil, "degraded", true},
		{"unavailable", nil, errors.New("dial tcp: connection refused"), "unavailable", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := cli.S3Status(t.Context(), fixedStore(t, tc.cluster, tc.sourceErr), &buf)
			assert.Contains(t, buf.String(), "Health:    "+tc.wantHealth+"\n")
			assert.Contains(t, buf.String(), "Provider:  predastore\n")
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantHealth)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// The deprecated command fails only when it cannot read the status, with the
// source's own error text.
func TestStorageStatusUnavailableIsError(t *testing.T) {
	var buf bytes.Buffer
	err := cli.StorageStatus(t.Context(), "https://gateway.invalid", fixedSource(nil, errors.New("AccessDenied: no")), &buf)
	require.EqualError(t, err, "AccessDenied: no")
	assert.Empty(t, buf.String())
}

// clusterNode makes this node's config one whose AWS gateway is gatewayURL and
// whose Predastore credentials are set.
func clusterNode(t *testing.T, gatewayURL, caPath string) {
	t.Helper()
	u, err := url.Parse(gatewayURL)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	body := fmt.Sprintf(`
version = "1.0"
epoch = 1
node = "node1"

[nodes.node1]
node = "node1"
region = "us-west-1"
az = "us-west-1a"
base_dir = %q

[nodes.node1.awsgw]
host = %q

[nodes.node1.predastore]
host = "https://127.0.0.1:1"
region = "us-west-1"
accesskey = "AKIAPREDASTORE"
secretkey = "predastore-secret"
`, filepath.Dir(caPath), u.Host)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	clustersize.RedeclareForTest(t, 1)
	withNodeConfig(t, path)
}

func TestStorageStatusOnNodeKeepsStdoutAndExitStatus(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")

	var got http.Request
	srv := newAdminTestServer(t, http.StatusOK, storageStatusBody(t, []admin.MetaNodeStatus{
		{ID: 1, Host: "10.0.0.1", Port: 6660, Healthy: true, State: "Leader", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "119", IsLeader: true},
		{ID: 2, Host: "10.0.0.2", Port: 6660, Healthy: true, State: "Follower", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "120"},
		{ID: 3, Host: "10.0.0.3", Port: 6660},
	}), &got)
	ca := writeServerCA(t, srv)
	clusterNode(t, srv.URL, ca)

	var stdout, stderr bytes.Buffer
	err := cli.ExecuteRootIO([]string{"admin", "storage", "status", "--ca-bundle", ca}, &stdout, &stderr)
	require.NoError(t, err, "a Degraded cluster is read, so the command succeeds")
	assert.Equal(t, storageStatusGolden, stdout.String())
	assert.Equal(t, storageDeprecationNote, stderr.String())
	assert.Contains(t, got.Header.Get("Authorization"), "/us-west-1/spinifex/aws4_request")

	stdout.Reset()
	stderr.Reset()
	err = cli.ExecuteRootIO([]string{"admin", "s3", "status", "--ca-bundle", ca}, &stdout, &stderr)
	require.Error(t, err, "s3 status fails for a degraded cluster")
	assert.Contains(t, stdout.String(), "Endpoint:  https://127.0.0.1:1\n")
	assert.True(t, strings.HasSuffix(stdout.String(), "\nPredastore\n"+storageStatusGolden), stdout.String())
	assert.Empty(t, stderr.String())
}

// On a node, s3 status reports a gateway refusal by its code and HTTP status
// only, because the message can hold a signed URL.
func TestS3StatusOnNodeReturnsGatewayError(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")

	var got http.Request
	srv := newAdminTestServer(t, http.StatusForbidden,
		`<?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>AccessDenied</Code><Message>see https://proxy.example/x?X-Amz-Signature=tok3n</Message></Error></Errors><RequestID>req-9</RequestID></Response>`, &got)
	ca := writeServerCA(t, srv)
	clusterNode(t, srv.URL, ca)

	var stdout, stderr bytes.Buffer
	err := cli.ExecuteRootIO([]string{"admin", "s3", "status", "--ca-bundle", ca}, &stdout, &stderr)
	require.EqualError(t, err, "object store health is unavailable: the gateway refused the status request with AccessDenied (HTTP 403)")
	assert.Contains(t, stdout.String(), "Health:    unavailable\n")
	assert.NotContains(t, stdout.String()+stderr.String(), "tok3n")
}

// A token in the endpoint path is not printed.
func TestS3StatusEndpointShowsSchemeAndHostOnly(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	var stdout bytes.Buffer
	err := cli.ExecuteRootIO([]string{"admin", "s3", "status", "--endpoint-url", "http://127.0.0.1:1/t0ken/", "--region", "us-west-2"}, &stdout, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, stdout.String(), "Endpoint:  http://127.0.0.1:1\n")
	assert.NotContains(t, stdout.String(), "t0ken")
}

func TestS3StatusEndpointURLUnreachableIsUnavailable(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	withNodeConfig(t, filepath.Join(t.TempDir(), "absent.toml"))

	var stdout bytes.Buffer
	err := cli.ExecuteRootIO([]string{"admin", "s3", "status", "--endpoint-url", "http://127.0.0.1:1", "--region", "us-west-2"}, &stdout, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, stdout.String(), "Provider:  s3\n")
	assert.Contains(t, stdout.String(), "Health:    unavailable\n")
}

func TestS3StatusWithoutNodeConfigNeedsEndpointURL(t *testing.T) {
	withNodeConfig(t, filepath.Join(t.TempDir(), "absent.toml"))
	err := cli.ExecuteRootIO([]string{"admin", "s3", "status"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--endpoint-url")
}

func TestAdminHelpListsS3AndHidesStorage(t *testing.T) {
	var stdout bytes.Buffer
	require.NoError(t, cli.ExecuteRootIO([]string{"admin", "--help"}, &stdout, &bytes.Buffer{}))
	var commands []string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if fields := strings.Fields(line); strings.HasPrefix(line, "  ") && len(fields) > 0 {
			commands = append(commands, fields[0])
		}
	}
	assert.Contains(t, commands, "s3")
	assert.NotContains(t, commands, "storage")
}
