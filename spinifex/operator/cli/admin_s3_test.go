package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	operatorv1 "github.com/mulgadc/spinifex/contracts/operator/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/operator/cli"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storageStatusBody is a GetStorageStatus gateway reply with metas and one blob node.
func storageStatusBody(t *testing.T, metas []admin.MetaNodeStatus) string {
	t.Helper()
	out := admin.StorageStatusOutput{
		Encoding:  admin.StorageEncodingOutput{Type: "Reed-Solomon", DataShards: 2, ParityShards: 1},
		MetaNodes: metas,
		BlobNodes: []operatorv1.StorageBlobNode{{ID: 1, Host: "10.0.0.1", Port: 9991}},
	}
	b, err := json.Marshal(out)
	require.NoError(t, err)
	return string(b)
}

// tableRow returns the line of the meta node table whose first column is id.
func tableRow(t *testing.T, rendered, id string) []string {
	t.Helper()
	inMeta := false
	for line := range strings.SplitSeq(rendered, "\n") {
		switch {
		case line == "Meta Nodes":
			inMeta = true
		case line == "Blob Nodes":
			inMeta = false
		case inMeta:
			if fields := strings.Fields(line); len(fields) > 0 && fields[0] == id {
				return fields
			}
		}
	}
	t.Fatalf("no meta node row %s in:\n%s", id, rendered)
	return nil
}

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

// storageStatusGolden is the Predastore section for degradedCluster, in the
// format that the upgrade health gate and the operator collection parse.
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

// The Predastore section of s3 status keeps the lines and tables that scripts
// parse, for each cluster shape.
func TestS3StatusPredastoreSectionFormat(t *testing.T) {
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

// On a node, s3 status signs the GetStorageStatus action for the node's region
// and exits non-zero for a degraded cluster after printing the Predastore section.
func TestS3StatusOnNodeSignsTheGatewayRequest(t *testing.T) {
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
	err := cli.ExecuteRootIO([]string{"admin", "s3", "status", "--ca-bundle", ca}, &stdout, &stderr)
	require.Error(t, err, "s3 status fails for a degraded cluster")
	assert.Contains(t, got.Header.Get("Authorization"), "/us-west-1/spinifex/aws4_request")
	assert.Contains(t, stdout.String(), "Endpoint:  https://127.0.0.1:1\n")
	assert.True(t, strings.HasSuffix(stdout.String(), "\nPredastore\n"+storageStatusGolden), stdout.String())
	assert.Empty(t, stderr.String())
}

// s3 status sends the console's own request, the signed spinifex
// GetStorageStatus action, and prints each meta node's raft state from it.
func TestS3StatusRendersMetaNodeRaftState(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")

	response := storageStatusBody(t, []admin.MetaNodeStatus{
		{ID: 1, Host: "10.0.0.1", Port: 6660, Healthy: true, State: "Leader", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "119", IsLeader: true},
		{ID: 2, Host: "10.0.0.2", Port: 6660, Healthy: true, State: "Follower", Leader: "1", Term: "4", CommitIdx: "120", AppliedIdx: "120"},
		{ID: 3, Host: "10.0.0.3", Port: 6660},
	})
	var got http.Request
	var gotBody string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = *r, string(b)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(srv.Close)

	var buf bytes.Buffer
	err := cli.S3StatusRemote(t.Context(), cli.AdminTarget(srv.URL+"/", "us-west-1", writeServerCA(t, srv)), &buf)
	require.EqualError(t, err, "object store health is degraded")

	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "/", got.URL.Path)
	assert.Equal(t, "Action=GetStorageStatus", gotBody)
	assert.Equal(t, "application/x-www-form-urlencoded; charset=utf-8", got.Header.Get("Content-Type"))
	bodySum := sha256.Sum256([]byte(gotBody))
	assert.Equal(t, hex.EncodeToString(bodySum[:]), got.Header.Get("X-Amz-Content-Sha256"), "the signature must cover the body sent")

	out := buf.String()
	assert.Contains(t, out, "Reed-Solomon RS(2,1)")
	assert.Contains(t, out, "Cluster Health:  Degraded", "an unreachable meta node degrades the cluster")
	assert.Equal(t, []string{"1", "10.0.0.1", "6660", "Healthy", "Leader", "1", "4", "120", "119"}, tableRow(t, out, "1"))
	assert.Equal(t, []string{"2", "10.0.0.2", "6660", "Healthy", "Follower", "1", "4", "120", "120"}, tableRow(t, out, "2"))
	assert.Equal(t, []string{"3", "10.0.0.3", "6660", "Unreachable", "-", "-", "-", "-", "-"}, tableRow(t, out, "3"))
}

// Cluster health follows the console: every node must answer, and every node
// with raft state must agree on one known leader.
func TestS3StatusClusterHealth(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")

	tests := []struct {
		name  string
		metas []admin.MetaNodeStatus
		want  string
	}{
		{"no meta nodes", nil, "Unknown"},
		{"one agreed leader", []admin.MetaNodeStatus{
			{ID: 1, Healthy: true, State: "Leader", Leader: "1"},
			{ID: 2, Healthy: true, State: "Follower", Leader: "1"},
		}, "Healthy"},
		{"readyz-only nodes carry no raft state", []admin.MetaNodeStatus{
			{ID: 1, Healthy: true}, {ID: 2, Healthy: true},
		}, "Healthy"},
		{"split leaders", []admin.MetaNodeStatus{
			{ID: 1, Healthy: true, State: "Leader", Leader: "1"},
			{ID: 2, Healthy: true, State: "Leader", Leader: "2"},
		}, "Degraded"},
		{"leaderless candidate", []admin.MetaNodeStatus{
			{ID: 1, Healthy: true, State: "Candidate"},
		}, "Degraded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Request
			srv := newAdminTestServer(t, http.StatusOK, storageStatusBody(t, tc.metas), &got)
			var buf bytes.Buffer
			_ = cli.S3StatusRemote(t.Context(), cli.AdminTarget(srv.URL, "us-west-1", writeServerCA(t, srv)), &buf)
			assert.Contains(t, buf.String(), "Cluster Health:  "+tc.want+"\n")
		})
	}
}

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
// A missing AWS profile fails before the gateway call, so the error names the
// profile and not a storage outage.
func TestS3StatusOnNodeNamesAMissingProfile(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	t.Setenv("AWS_PROFILE", "spinifex")
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)

	var got http.Request
	srv := newAdminTestServer(t, http.StatusOK, storageStatusBody(t, nil), &got)
	ca := writeServerCA(t, srv)
	clusterNode(t, srv.URL, ca)

	err := cli.ExecuteRootIO([]string{"admin", "s3", "status", "--ca-bundle", ca}, &bytes.Buffer{}, &bytes.Buffer{})
	require.EqualError(t, err, `object store health is unavailable: AWS profile "spinifex" is not in the AWS config or credentials file`)
	assert.Empty(t, got.Method, "no request reaches the gateway")
}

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

func TestAdminHelpListsS3AndNoStorage(t *testing.T) {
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
