package predastore_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/conformance"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func metaNode(id int, leader string) predastore.MetaNode {
	return predastore.MetaNode{ID: id, Host: "10.0.0.1", Port: 6000 + id, Healthy: true, State: "Follower", Leader: leader, Term: "3", CommitIdx: "10", AppliedIdx: "10"}
}

func healthyCluster() *predastore.ClusterStatus {
	return &predastore.ClusterStatus{
		Encoding:  predastore.Encoding{Type: "reed-solomon", DataShards: 3, ParityShards: 2},
		MetaNodes: []predastore.MetaNode{metaNode(1, "node-1"), metaNode(2, "node-1"), metaNode(3, "node-1")},
		BlobNodes: []predastore.BlobNode{{ID: 4, Host: "10.0.0.2", Port: 7000}},
	}
}

func fixedSource(cluster *predastore.ClusterStatus, err error) predastore.StatusSource {
	return func(context.Context) (*predastore.ClusterStatus, error) { return cluster, err }
}

func TestStoreConformanceAgainstPredastore(t *testing.T) {
	fx := testpredastore.Start(t)
	store, err := predastore.New(t.Context(), predastore.Config{
		Host:         fx.Host,
		Region:       fx.Region,
		AccessKey:    fx.AccessKey,
		SecretKey:    fx.SecretKey,
		CABundle:     os.Getenv("SSL_CERT_FILE"),
		StatusSource: fixedSource(healthyCluster(), nil),
	})
	require.NoError(t, err)
	conformance.RunSuite(t, conformance.Harness{Store: store, MakeBucket: makeBucket(fx)})
}

// TestGetStatusMakesNoS3Request points the store at an endpoint that records
// every request: a health probe must not scan the bucket table.
func TestGetStatusMakesNoS3Request(t *testing.T) {
	var requests, calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	store, err := predastore.New(t.Context(), predastore.Config{
		Host: server.URL, Region: "ap-southeast-2", AccessKey: "AKID", SecretKey: "secret",
		StatusSource: func(context.Context) (*predastore.ClusterStatus, error) {
			calls.Add(1)
			return healthyCluster(), nil
		},
	})
	require.NoError(t, err)

	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthHealthy, status.Health)
	assert.Equal(t, "predastore", status.Provider)
	assert.Equal(t, server.URL, status.Endpoint)
	assert.Equal(t, int32(1), calls.Load())
	assert.Zero(t, requests.Load())
}

func TestGetStatusHealth(t *testing.T) {
	downMeta := healthyCluster()
	downMeta.MetaNodes[1].Healthy = false

	splitLeaders := healthyCluster()
	splitLeaders.MetaNodes[2].Leader = "node-2"

	noLeader := healthyCluster()
	noLeader.MetaNodes[0].Leader = ""

	cases := []struct {
		name    string
		cluster *predastore.ClusterStatus
		err     error
		health  objectprovider.Health
		badge   string
	}{
		{name: "one leader, all nodes up", cluster: healthyCluster(), health: objectprovider.HealthHealthy, badge: predastore.ClusterHealthy},
		{name: "meta node down", cluster: downMeta, health: objectprovider.HealthDegraded, badge: predastore.ClusterDegraded},
		{name: "split leaders", cluster: splitLeaders, health: objectprovider.HealthDegraded, badge: predastore.ClusterDegraded},
		{name: "no leader", cluster: noLeader, health: objectprovider.HealthDegraded, badge: predastore.ClusterDegraded},
		{name: "no meta nodes", cluster: &predastore.ClusterStatus{}, health: objectprovider.HealthDegraded, badge: predastore.ClusterUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newStatusStore(t, fixedSource(tc.cluster, nil))
			status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
			require.NoError(t, err)
			assert.Equal(t, tc.health, status.Health)
			require.NotEmpty(t, status.Details)
			assert.Equal(t, "Predastore", status.Details[0].Title)
			assert.Contains(t, status.Details[0].Fields, objectprovider.StatusField{Name: "Cluster Health", Value: tc.badge})
		})
	}
}

func TestGetStatusSections(t *testing.T) {
	cluster := healthyCluster()
	cluster.MetaNodes = append(cluster.MetaNodes, predastore.MetaNode{ID: 9, Host: "10.0.0.9", Port: 6009})
	store := newStatusStore(t, fixedSource(cluster, nil))

	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	require.Len(t, status.Details, 3)
	assert.Equal(t, []objectprovider.StatusField{
		{Name: "Encoding", Value: "reed-solomon RS(3,2)"},
		{Name: "Meta Nodes", Value: "4"},
		{Name: "Blob Nodes", Value: "1"},
		{Name: "Cluster Health", Value: predastore.ClusterDegraded},
	}, status.Details[0].Fields)

	meta := status.Details[1]
	assert.Equal(t, "Meta Nodes", meta.Title)
	require.NotNil(t, meta.Table)
	assert.Equal(t, []string{"1", "10.0.0.1", "6001", "Healthy", "Follower", "node-1", "3", "10", "10"}, meta.Table.Rows[0])
	assert.Equal(t, []string{"9", "10.0.0.9", "6009", "Unreachable", "-", "-", "-", "-", "-"}, meta.Table.Rows[3])

	blob := status.Details[2]
	assert.Equal(t, "Blob Nodes", blob.Title)
	require.NotNil(t, blob.Table)
	assert.Equal(t, [][]string{{"4", "10.0.0.2", "7000"}}, blob.Table.Rows)
}

func TestGetStatusSourceFailureIsUnavailable(t *testing.T) {
	for name, source := range map[string]predastore.StatusSource{
		"error":       fixedSource(nil, errors.New("gateway did not answer")),
		"nil cluster": fixedSource(nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			store := newStatusStore(t, source)
			status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
			require.NoError(t, err, "an unreachable store is a status, not an error")
			assert.Equal(t, objectprovider.HealthUnavailable, status.Health)
			require.Len(t, status.Details, 1)
			assert.NotEmpty(t, status.Details[0].Fields[0].Value)
		})
	}
}

func TestNewRefusesIncompleteConfig(t *testing.T) {
	_, err := predastore.New(t.Context(), predastore.Config{Host: "127.0.0.1:1", Region: "r", AccessKey: "AKID", SecretKey: "s"})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, "a StatusSource is required")
	_, err = predastore.New(t.Context(), predastore.Config{Host: "127.0.0.1:1", Region: "r", StatusSource: fixedSource(nil, nil)})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, "credentials are required")
}

func newStatusStore(t *testing.T, source predastore.StatusSource) *predastore.Store {
	t.Helper()
	store, err := predastore.New(t.Context(), predastore.Config{
		Host: "127.0.0.1:1", Region: "ap-southeast-2", AccessKey: "AKID", SecretKey: "secret", StatusSource: source,
	})
	require.NoError(t, err)
	return store
}

// makeBucket creates a bucket on the fixture with a plain S3 client. The
// fixture Region is us-east-1, where the stores refuse CreateBucket.
func makeBucket(fx *testpredastore.Fixture) func(t *testing.T, name string) {
	client := s3.New(s3.Options{
		Region:       fx.Region,
		BaseEndpoint: aws.String("https://" + fx.Host),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(fx.AccessKey, fx.SecretKey, ""),
	})
	return func(t *testing.T, name string) {
		t.Helper()
		_, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err, "create bucket %s on the Predastore fixture", name)
	}
}

func TestReadStatusNeedsNoStore(t *testing.T) {
	status := predastore.ReadStatus(t.Context(), "https://gateway.example.test", fixedSource(healthyCluster(), nil))
	assert.Equal(t, objectprovider.HealthHealthy, status.Health)
	assert.Equal(t, "https://gateway.example.test", status.Endpoint)
	assert.Equal(t, "predastore", status.Provider)
}

func TestNewRefusesUserInfoInHost(t *testing.T) {
	_, err := predastore.New(t.Context(), predastore.Config{
		Host: "https://user:hunter2@10.0.0.1:8443", Region: "r", AccessKey: "AKID", SecretKey: "s", StatusSource: fixedSource(nil, nil),
	})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	assert.NotContains(t, err.Error(), "hunter2")
}

func TestReadStatusHidesPasswordInEndpointWithNoScheme(t *testing.T) {
	status := predastore.ReadStatus(t.Context(), "user:pass@host:8443", fixedSource(healthyCluster(), nil))
	assert.Equal(t, "https://host:8443", status.Endpoint)
	assert.NotContains(t, status.Endpoint, "pass")
}

func TestReadStatusHidesEndpointCredentials(t *testing.T) {
	endpoint := "https://user:hunter2@gateway.example.test:8443/status?token=s3cret#frag"
	status := predastore.ReadStatus(t.Context(), endpoint, fixedSource(healthyCluster(), nil))
	assert.Equal(t, "https://gateway.example.test:8443/status", status.Endpoint)

	failed := predastore.ReadStatus(t.Context(), endpoint, fixedSource(nil, errors.New("Get \"https://user:xxxxx@gateway.example.test:8443/status?token=s3cret\": connection refused")))
	assert.Equal(t, objectprovider.HealthUnavailable, failed.Health)
	require.Len(t, failed.Details, 1)
	detail := failed.Details[0].Fields[0].Value
	assert.Equal(t, "the status source failed", detail)
	for _, secret := range []string{"hunter2", "s3cret", "frag"} {
		assert.NotContains(t, detail, secret)
		assert.NotContains(t, failed.Endpoint, secret)
	}
}
