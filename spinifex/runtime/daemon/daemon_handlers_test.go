package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awss3 "github.com/aws/aws-sdk-go/service/s3"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/ebsfake"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ec2account "github.com/mulgadc/spinifex/spinifex/domains/ec2/account"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ebsobligation "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/obligation"
	ec2eigw "github.com/mulgadc/spinifex/spinifex/domains/ec2/eigw"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2image "github.com/mulgadc/spinifex/spinifex/domains/ec2/image"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	ec2key "github.com/mulgadc/spinifex/spinifex/domains/ec2/key"
	ec2placementgroup "github.com/mulgadc/spinifex/spinifex/domains/ec2/placementgroup"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2snapshot "github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	ec2tags "github.com/mulgadc/spinifex/spinifex/domains/ec2/tags"
	ec2volume "github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testAccountID is the default account ID used in daemon tests.
const testAccountID = "123456789012"

// testTagsKV returns a tag bucket on a JetStream of its own. The daemon tests'
// shared NATS server runs without JetStream, and the tag store needs a real one
// because its writes are compare-and-swap rather than plain puts. A server per
// test also keeps one test's tags out of the next one's listing.
func testTagsKV(t *testing.T) jetstream.KeyValue {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	kv, err := ec2tags.GetOrCreateTagsBucket(t.Context(), js)
	require.NoError(t, err)
	return kv
}

// natsRequest sends a NATS request with the X-Account-ID header set.
func natsRequest(nc *nats.Conn, subject string, data []byte, timeout time.Duration) (*nats.Msg, error) {
	msg := nats.NewMsg(subject)
	msg.Data = data
	msg.Header.Set("X-Account-ID", testAccountID)
	return nc.RequestMsg(msg, timeout)
}

// createFullTestDaemonWithStore creates a test daemon with ALL services initialized
// and returns the shared memory store for seeding test data.
func createFullTestDaemonWithStore(t *testing.T, natsURL string) (*Daemon, *objectstore.MemoryObjectStore) {
	daemon := createTestDaemon(t, natsURL)

	memStore := objectstore.NewMemoryObjectStore()
	cfg := daemon.config

	daemon.keyService = ec2key.NewKeyServiceImplWithStore(memStore, cfg.Predastore.Bucket)
	daemon.imageService = ec2image.NewImageServiceImplWithStore(memStore, cfg.Predastore.Bucket)
	daemon.volumeService = ec2volume.NewVolumeServiceImplWithStore(cfg, memStore, daemon.natsConn)
	daemon.vmMgr.SetDeps(vm.Deps{
		NodeID:               daemon.node,
		VolumeMounter:        newNATSMounter(daemon.natsConn, daemon.node),
		VolumeStateUpdater:   daemon.volumeService,
		DetachDelay:          daemon.detachDelay,
		DeviceDeletedTimeout: daemon.deviceDeletedTimeout,
	})
	daemon.snapshotService = ec2snapshot.NewSnapshotServiceImplWithStore(cfg, memStore, daemon.natsConn)
	daemon.tagsService = ec2tags.NewTagsServiceImplWithStore(cfg, memStore, testTagsKV(t))
	wireTestEBSProvider(daemon, memStore)
	initAccountServiceForTest(t, daemon)

	// Wire RunInstances deps now that image/key services exist. vpcService and
	// externalIPAM are nil in tests, so PrepareRunInstances will skip the
	// subnet/ENI/public-IP code paths.
	daemon.instanceService.SetRunInstancesDeps(daemon.imageService, daemon.keyService, nil, nil)

	return daemon, memStore
}

// wireTestEBSProvider mirrors configureEBSProvider for the test daemon: one
// in-memory provider behind every EBS-adjacent service.
func wireTestEBSProvider(daemon *Daemon, store objectstore.ObjectStore) {
	provider := ebsfake.New(store, daemon.config.Predastore.Bucket)
	daemon.ebsProvider = provider
	daemon.instanceService.SetEBSProvider(provider)
	daemon.imageService.SetEBSProvider(provider)
	daemon.snapshotService.SetEBSProvider(provider)
	daemon.volumeService.SetEBSProvider(provider)
}

// wireTestUnpublishObligations gives the daemon's volume service an obligation
// bucket on a JetStream of its own, so no other test's obligations are seen.
func wireTestUnpublishObligations(t *testing.T, daemon *Daemon) *ebsobligation.Store {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	store := ebsobligation.NewStore(js)
	require.NoError(t, store.Open(t.Context()))
	daemon.volumeService.SetUnpublishObligations(store, nil, daemon.clusterMembers)
	return store
}

// seedVolumeDocument registers a volume the only way the control plane knows
// one: as an ebsmetadata document. Tests that need a volume to exist seed it
// here rather than writing storage state the control plane never reads.
func seedVolumeDocument(t *testing.T, store objectstore.ObjectStore, volume ebsmetadata.Volume) {
	t.Helper()
	// The owning account is a key segment, so a fixture that does not care
	// which account owns it still has to have one.
	if volume.TenantID == "" {
		volume.TenantID = testAccountID
	}
	require.NoError(t, ebsmetadata.NewStore(store, "test-bucket").CreateVolume(t.Context(), volume))
}

// createFullTestDaemon creates a test daemon with ALL services initialized (including
// key, image, snapshot, tags, eigw, account) using in-memory object stores.
func createFullTestDaemon(t *testing.T, natsURL string) *Daemon {
	daemon, _ := createFullTestDaemonWithStore(t, natsURL)
	return daemon
}

// createFullTestDaemonWithJetStream creates a test daemon with JetStream KV enabled,
// needed for tests involving state transitions (TransitionState calls WriteState).
func createFullTestDaemonWithJetStream(t *testing.T, natsURL string) *Daemon {
	daemon := createFullTestDaemon(t, natsURL)

	var err error
	daemon.jsManager, err = NewJetStreamManager(daemon.natsConn)
	require.NoError(t, err)
	err = daemon.jsManager.InitKVBucket()
	require.NoError(t, err)
	err = daemon.jsManager.InitTerminatedInstanceBucket()
	require.NoError(t, err)
	daemon.stateStore = newStateStoreAdapter(daemon.jsManager, daemon.persistState)

	// Re-bind the instance service so describe-stopped/terminated handlers see
	// the KV that was just initialised.
	daemon.instanceService = ec2instance.NewInstanceServiceImpl(
		daemon.config, daemon.resourceMgr.instanceTypes, daemon.natsConn,
		objectstore.NewMemoryObjectStore(),
		daemon.vmMgr, daemon.resourceMgr, daemon.jsManager,
	)
	daemon.instanceService.SetRunInstancesDeps(daemon.imageService, daemon.keyService, nil, nil)

	return daemon
}

// initAccountServiceForTest initializes a JetStream-backed account service on the daemon
// using an isolated embedded NATS JetStream server per test to avoid shared KV state.
func initAccountServiceForTest(t *testing.T, daemon *Daemon) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)

	svc, err := ec2account.NewAccountSettingsServiceImplWithNATS(t.Context(), nil, nc)
	require.NoError(t, err)
	daemon.accountService = svc
}

// --- handleNATSRequest generic tests ---

type testInput struct {
	Name string `json:"name"`
}

type testOutput struct {
	Greeting string `json:"greeting"`
}

func TestHandleNATSRequest_ValidRequest(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	defer nc.Close()

	serviceFn := func(_ context.Context, in *testInput, accountID string) (*testOutput, error) {
		return &testOutput{Greeting: "hello " + in.Name}, nil
	}

	sub, err := nc.Subscribe("test.greet", asMsgHandler(handleNATSRequest("test-node", serviceFn)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(testInput{Name: "world"})
	reply, err := nc.Request("test.greet", reqData, 5*time.Second)
	require.NoError(t, err)

	var out testOutput
	err = json.Unmarshal(reply.Data, &out)
	require.NoError(t, err)
	assert.Equal(t, "hello world", out.Greeting)
}

func TestHandleNATSRequest_MalformedJSON(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	defer nc.Close()

	serviceFn := func(_ context.Context, in *testInput, accountID string) (*testOutput, error) {
		return &testOutput{Greeting: "hello"}, nil
	}

	sub, err := nc.Subscribe("test.malformed", asMsgHandler(handleNATSRequest("test-node", serviceFn)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := nc.Request("test.malformed", []byte(`{not valid json}`), 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorValidationError, errResp["Code"])
}

func TestHandleNATSRequest_ServiceError(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	defer nc.Close()

	serviceFn := func(_ context.Context, in *testInput, accountID string) (*testOutput, error) {
		return nil, fmt.Errorf("something went wrong")
	}

	sub, err := nc.Subscribe("test.err", asMsgHandler(handleNATSRequest("test-node", serviceFn)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(testInput{Name: "world"})
	reply, err := nc.Request("test.err", reqData, 5*time.Second)
	require.NoError(t, err)

	// "something went wrong" is not in awserrors.ErrorLookup, so
	// ValidErrorCodeFromError falls back to ServerInternal.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, errResp["Code"])
}

func TestHandleNATSRequest_WrappedAWSServiceError(t *testing.T) {
	t.Parallel()
	nc, err := nats.Connect(sharedNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	serviceFn := func(_ context.Context, _ *testInput, _ string) (*testOutput, error) {
		cause := errors.New(awserrors.ErrorInsufficientAddressCapacity)
		return nil, fmt.Errorf("allocate public address: %w", cause)
	}

	sub, err := nc.Subscribe("test.err.wrapped", asMsgHandler(handleNATSRequest("test-node", serviceFn)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, err := json.Marshal(testInput{Name: "world"})
	require.NoError(t, err)
	reply, err := nc.Request("test.err.wrapped", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	require.NoError(t, json.Unmarshal(reply.Data, &errResp))
	assert.Equal(t, awserrors.ErrorInsufficientAddressCapacity, errResp["Code"])
}

// --- Handler wrapper tests (representative set via NATS round-trip) ---

func TestHandleEC2CreateKeyPair_RoundTrip(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.CreateKeyPair", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.keyService.CreateKeyPair)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateKeyPairInput{
		KeyName: aws.String("test-key-001"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateKeyPair", reqData, 5*time.Second)
	require.NoError(t, err)
	require.NotNil(t, reply)

	var output ec2.CreateKeyPairOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, "test-key-001", *output.KeyName)
	assert.NotEmpty(t, *output.KeyFingerprint)
	assert.NotEmpty(t, *output.KeyMaterial)
}

// --- handleHealthCheck tests ---

func TestHandleHealthCheck(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	topic := clusterv1.NodeHealthSubject(daemon.node)
	sub, err := daemon.natsConn.Subscribe(topic, asMsgHandler(daemon.handleHealthCheck))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Before ready is set, status should be "starting"
	reply, err := daemon.natsConn.Request(topic, nil, 5*time.Second)
	require.NoError(t, err)
	require.NotNil(t, reply)

	var resp clusterv1.NodeHealthResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, daemon.node, resp.Node)
	assert.Equal(t, "starting", resp.Status)
	assert.NotEmpty(t, resp.ConfigHash)
	assert.GreaterOrEqual(t, resp.Uptime, int64(0))

	// After marking ready, status should be "running"
	daemon.ready.Store(true)
	reply, err = daemon.natsConn.Request(topic, nil, 5*time.Second)
	require.NoError(t, err)

	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)
	assert.Equal(t, "running", resp.Status)
}

// --- handleNodeDiscover tests ---

func TestHandleNodeDiscover(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe(clusterv1.NodesDiscoverSubject, asMsgHandler(daemon.handleNodeDiscover))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request(clusterv1.NodesDiscoverSubject, nil, 5*time.Second)
	require.NoError(t, err)
	require.NotNil(t, reply)

	var resp clusterv1.NodeDiscoverResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, daemon.node, resp.Node)
}

// --- handleEC2RunInstances AMI validation tests ---

func TestHandleEC2RunInstances_InvalidAMI(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-nonexistent"),
		InstanceType: aws.String(getTestInstanceType(t)),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	// Should return InvalidAMIID.NotFound, not ServerInternal
	assert.Contains(t, string(reply.Data), "InvalidAMIID.NotFound")
}

func TestHandleEC2RunInstances_InvalidKeyPair(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon, memStore := createFullTestDaemonWithStore(t, natsURL)

	// Seed a valid AMI so AMI validation passes
	seedTestAMI(t, memStore, daemon.config.Predastore.Bucket, "ami-test123")

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-test123"),
		InstanceType: aws.String(getTestInstanceType(t)),
		KeyName:      aws.String("nonexistent-keypair"),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	// Should return InvalidKeyPair.NotFound, not proceed to launch
	assert.Contains(t, string(reply.Data), "InvalidKeyPair.NotFound")
}

// TestHandleEC2RunInstances_MessageParsing locks the three rejection paths
// that don't get past initial input validation: malformed JSON, an
// unrecognised instance type, and a missing ImageId. Each must surface a
// specific awserrors code on the NATS reply rather than crashing the handler
// or falling through to ErrorServerInternal.
func TestHandleEC2RunInstances_MessageParsing(t *testing.T) {
	tests := []struct {
		name    string
		payload []byte
		wantErr string
	}{
		{
			name:    "Malformed JSON",
			payload: []byte(`{"invalid": json}`),
			wantErr: awserrors.ErrorValidationError,
		},
		{
			name: "Invalid Instance Type",
			payload: mustMarshal(t, &ec2.RunInstancesInput{
				ImageId:      aws.String("ami-0abcdef1234567890"),
				InstanceType: aws.String("invalid.type"),
				MinCount:     aws.Int64(1),
				MaxCount:     aws.Int64(1),
			}),
			wantErr: awserrors.ErrorInvalidInstanceType,
		},
		{
			name: "Missing ImageId",
			payload: mustMarshal(t, &ec2.RunInstancesInput{
				InstanceType: aws.String(getTestInstanceType(t)),
				MinCount:     aws.Int64(1),
				MaxCount:     aws.Int64(1),
			}),
			wantErr: awserrors.ErrorMissingParameter,
		},
	}

	daemon := createFullTestDaemon(t, privateNATSURL(t))
	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", tt.payload, 5*time.Second)
			require.NoError(t, err)
			assert.Contains(t, string(reply.Data), tt.wantErr)
		})
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestHandleEC2RunInstances_ValidKeyPairPassesValidation(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon, memStore := createFullTestDaemonWithStore(t, natsURL)

	// Seed a valid AMI
	seedTestAMI(t, memStore, daemon.config.Predastore.Bucket, "ami-test456")

	// Seed a valid key pair (public key + metadata)
	bucket := daemon.config.Predastore.Bucket
	_, err := memStore.PutObject(t.Context(), &awss3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String("keys/" + testAccountID + "/my-key"),
		Body:   strings.NewReader("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest"),
	})
	require.NoError(t, err)

	metadataJSON := `{"KeyPairId":"key-abc123","KeyName":"my-key","KeyFingerprint":"SHA256:test"}`
	_, err = memStore.PutObject(t.Context(), &awss3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String("keys/" + testAccountID + "/key-abc123.json"),
		Body:   strings.NewReader(metadataJSON),
	})
	require.NoError(t, err)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-test456"),
		InstanceType: aws.String(getTestInstanceType(t)),
		KeyName:      aws.String("my-key"),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	// Should NOT contain InvalidKeyPair.NotFound — key pair validation should pass
	assert.NotContains(t, string(reply.Data), "InvalidKeyPair.NotFound")
}

func TestHandleEC2RunInstances_EmptyKeyNameSkipsValidation(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon, memStore := createFullTestDaemonWithStore(t, natsURL)
	seedTestAMI(t, memStore, daemon.config.Predastore.Bucket, "ami-test789")

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// No KeyName at all — should skip validation
	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-test789"),
		InstanceType: aws.String(getTestInstanceType(t)),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	// Should NOT contain InvalidKeyPair.NotFound
	assert.NotContains(t, string(reply.Data), "InvalidKeyPair.NotFound")
}

// --- handleEC2RunInstances service-layer error propagation ---

func TestHandleEC2RunInstances_ServiceErrorPropagated(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon, memStore := createFullTestDaemonWithStore(t, natsURL)
	seedTestAMI(t, memStore, daemon.config.Predastore.Bucket, "ami-propatest")

	// Override instanceService with one that has an empty instance types map.
	// The resourceMgr still has instance types, so the daemon-level check passes,
	// but RunInstance() will fail with ErrorInvalidInstanceType.
	emptyTypes := map[string]*ec2.InstanceTypeInfo{}
	daemon.instanceService = ec2instance.NewInstanceServiceImpl(
		daemon.config, emptyTypes, daemon.natsConn,
		objectstore.NewMemoryObjectStore(),
		daemon.vmMgr, daemon.resourceMgr, nil,
	)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-propatest"),
		InstanceType: aws.String(getTestInstanceType(t)),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	// Should propagate the specific AWS error from the service layer,
	// not swallow it into ServerInternal
	assert.Contains(t, string(reply.Data), "InvalidInstanceType")
	assert.NotContains(t, string(reply.Data), "ServerInternal")
}

// --- handleEC2RunInstances SG propagation to ENI ---

// runInstancesAndCheckENISGs drives handleEC2RunInstances with the given
// input shape and returns the (sg1, sg2, eniGroupIds) triple so callers can
// assert membership. The test sets up a VPC + subnet + SGs first, then
// fires RunInstances. Volume/VM provisioning runs in a background goroutine
// and fails (no real predastore/QEMU) — but the ENI is created synchronously
// before the NATS reply, so the assertion fires on the persisted KV record.
func runInstancesAndCheckENISGs(t *testing.T, mutator func(input *ec2.RunInstancesInput, subnetID, sg1, sg2 string)) (sg1, sg2 string, eniGroups []string) {
	t.Helper()
	daemon := createVPCTestDaemon(t)

	memStore := objectstore.NewMemoryObjectStore()
	bucket := daemon.config.Predastore.Bucket
	daemon.imageService = ec2image.NewImageServiceImplWithStore(memStore, bucket)
	daemon.keyService = ec2key.NewKeyServiceImplWithStore(memStore, bucket)
	seedTestAMI(t, memStore, bucket, "ami-sgprop")
	daemon.instanceService.SetRunInstancesDeps(daemon.imageService, daemon.keyService, &daemonENICreator{d: daemon}, nil)

	vpcOut, err := daemon.vpcService.CreateVpc(t.Context(), &ec2.CreateVpcInput{
		CidrBlock: aws.String("10.99.0.0/16"),
	}, testAccountID)
	require.NoError(t, err)
	vpcID := *vpcOut.Vpc.VpcId

	subnetOut, err := daemon.vpcService.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
		VpcId:     aws.String(vpcID),
		CidrBlock: aws.String("10.99.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	subnetID := *subnetOut.Subnet.SubnetId

	sg1Out, err := daemon.vpcService.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String("grp-prop-1"),
		Description: aws.String("test"),
		VpcId:       aws.String(vpcID),
	}, testAccountID)
	require.NoError(t, err)
	sg1 = *sg1Out.GroupId

	sg2Out, err := daemon.vpcService.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String("grp-prop-2"),
		Description: aws.String("test"),
		VpcId:       aws.String(vpcID),
	}, testAccountID)
	require.NoError(t, err)
	sg2 = *sg2Out.GroupId

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-sgprop"),
		InstanceType: aws.String(getTestInstanceType(t)),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	mutator(input, subnetID, sg1, sg2)
	reqData, _ := json.Marshal(input)
	_, err = natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 10*time.Second)
	require.NoError(t, err)

	// The ENI is durable in KV by the time the handler responds. Inspect it
	// via the canonical Describe path so we exercise the same record shape
	// callers see, not internal state.
	enis, err := daemon.vpcService.DescribeNetworkInterfaces(t.Context(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{
			Name:   aws.String("subnet-id"),
			Values: []*string{aws.String(subnetID)},
		}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, enis.NetworkInterfaces, 1, "expected exactly one ENI in the test subnet")

	eniGroups = make([]string, 0, len(enis.NetworkInterfaces[0].Groups))
	for _, g := range enis.NetworkInterfaces[0].Groups {
		eniGroups = append(eniGroups, *g.GroupId)
	}
	return sg1, sg2, eniGroups
}

// TestRunInstances_PropagatesSGsToENI locks the daemon-layer call site
// (daemon_handlers_instance.go: `Groups: runInstancesInput.SecurityGroupIds`
// passed into CreateNetworkInterface). A regression dropping that field
// would silently put the ENI on the default SG and not be caught by the
// existing service-layer tests.
func TestRunInstances_PropagatesSGsToENI(t *testing.T) {
	t.Parallel()
	sg1, sg2, got := runInstancesAndCheckENISGs(t, func(input *ec2.RunInstancesInput, subnetID, sg1, sg2 string) {
		input.SubnetId = aws.String(subnetID)
		input.SecurityGroupIds = []*string{aws.String(sg1), aws.String(sg2)}
	})
	assert.ElementsMatch(t, []string{sg1, sg2}, got)
}

// TestRunInstances_PropagatesSGsToENI_TerraformShape covers the same
// invariant for the Terraform path that puts SubnetId + SGs inside
// NetworkInterfaces[0] instead of the top-level fields. The extraction
// happens in handleEC2RunInstances (around the NIC[0]→top-level copy
// block); a regression there would let SGs through but lose the subnet,
// or vice versa.
func TestRunInstances_PropagatesSGsToENI_TerraformShape(t *testing.T) {
	t.Parallel()
	sg1, sg2, got := runInstancesAndCheckENISGs(t, func(input *ec2.RunInstancesInput, subnetID, sg1, sg2 string) {
		input.NetworkInterfaces = []*ec2.InstanceNetworkInterfaceSpecification{{
			SubnetId: aws.String(subnetID),
			Groups:   []*string{aws.String(sg1), aws.String(sg2)},
		}}
	})
	assert.ElementsMatch(t, []string{sg1, sg2}, got)
}

// --- handleStopOrTerminateInstance tests (JetStream required for TransitionState) ---

func TestHandleEC2Events_StopInstance(t *testing.T) {
	t.Parallel()
	natsURL := sharedJSNATSURL

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	instanceID := "i-test-stop-001"
	instance := &vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{StopInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, reply)

	// Should get immediate {} response
	assert.Equal(t, `{}`, string(reply.Data))

	// The ack comes first and the transition runs detached, so the state is a
	// later fact than the reply — and it does not stop at stopping.
	assertLeavesRunning(t, daemon, instance, vm.StateStopping, vm.StateStopped)
}

// assertLeavesRunning waits for a detached stop or terminate to move the
// instance out of running. Asserting on the transient state alone is a race in
// both directions: too early reads running, too late reads the final state.
func assertLeavesRunning(t *testing.T, daemon *Daemon, instance *vm.VM, want ...vm.InstanceState) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var status vm.InstanceState
		if !daemon.vmMgr.UpdateState(instance.ID, func(v *vm.VM) { status = v.Status }) {
			// A finished stop or terminate drops the instance from the manager
			// under the same lock, so the dropped VM holds the state it left in.
			status = instance.Status
		}
		assert.Contains(c, want, status)
	}, 10*time.Second, 10*time.Millisecond)
}

func TestHandleEC2Events_TerminateInstance(t *testing.T) {
	t.Parallel()
	natsURL := sharedJSNATSURL

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	instanceID := "i-test-term-001"
	instance := &vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{TerminateInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, reply)

	assert.Equal(t, `{}`, string(reply.Data))

	assertLeavesRunning(t, daemon, instance, vm.StateShuttingDown, vm.StateTerminated)
}

func TestHandleEC2Events_RebootRunningInstance(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	instanceID := "i-test-reboot-001"
	daemon.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	})

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{RebootInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, reply)

	// The daemon admits the reboot and runs it in the background, so the reply
	// carries no error even though this guest's QMP client cannot be reset. A
	// reply that waited for the guest would arrive after the caller gave up.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.NotContains(t, errResp, "Code", "an admitted reboot must not answer with an error")
	t.Cleanup(daemon.vmMgr.WaitForBackgroundWork)

	// Instance should remain in running state (reboot doesn't change state)
	var status vm.InstanceState
	daemon.vmMgr.UpdateState(instanceID, func(v *vm.VM) { status = v.Status })
	assert.Equal(t, vm.StateRunning, status)
}

func TestHandleEC2Events_RebootStoppedInstance(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	instanceID := "i-test-reboot-stopped"
	daemon.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateStopped,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	})

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{RebootInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, reply)

	// vm.Reboot wraps ErrInvalidTransition for non-Running instances;
	// handleRebootInstance maps that to IncorrectInstanceState.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, errResp["Code"])
}

func TestHandleEC2Events_RebootTerminatedInstance(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	instanceID := "i-test-reboot-terminated"
	daemon.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateTerminated,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	})

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{RebootInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, reply)

	// vm.Reboot wraps ErrInvalidTransition for terminated instances;
	// handleRebootInstance maps that to IncorrectInstanceState.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, errResp["Code"])
}

func TestHandleEC2Events_InstanceNotFound(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.cmd.i-nonexistent", daemon.handleEC2Events)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	cmd := ec2v1.EC2InstanceCommand{
		ID:         "i-nonexistent",
		Attributes: ec2v1.EC2CommandAttributes{StopInstance: true},
	}
	cmdData, _ := json.Marshal(cmd)

	reply, err := daemon.natsConn.Request("ec2.cmd.i-nonexistent", cmdData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"])
}

func TestHandleEC2Events_MalformedJSON(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.cmd.test", daemon.handleEC2Events)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("ec2.cmd.test", []byte(`{bad json}`), 5*time.Second)
	require.NoError(t, err)

	// handleEC2Events uses json.Unmarshal directly (not UnmarshalJsonPayload),
	// so a parse failure surfaces as ServerInternal rather than ValidationError.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, errResp["Code"])
}

// --- respondWithVolumeAttachment tests ---

func TestRespondWithVolumeAttachment(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL

	daemon := createTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("test.volume.attach", func(msg *nats.Msg) {
		daemon.respondWithVolumeAttachment(msg, "vol-123", "i-456", "/dev/sdf", "attached")
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("test.volume.attach", nil, 5*time.Second)
	require.NoError(t, err)

	var attachment ec2.VolumeAttachment
	err = json.Unmarshal(reply.Data, &attachment)
	require.NoError(t, err)

	assert.Equal(t, "vol-123", *attachment.VolumeId)
	assert.Equal(t, "i-456", *attachment.InstanceId)
	assert.Equal(t, "/dev/sdf", *attachment.Device)
	assert.Equal(t, "attached", *attachment.State)
	assert.NotNil(t, attachment.AttachTime)
	assert.Nil(t, attachment.DeleteOnTermination, "AWS omits DeleteOnTermination from AttachVolume and DetachVolume")
}

// --- handleEC2ModifyVolume tests ---

func TestHandleEC2ModifyVolume_MalformedInput(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.ModifyVolume", "spinifex-workers", asMsgHandler(daemon.handleEC2ModifyVolume))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("ec2.ModifyVolume", []byte(`{bad}`), 5*time.Second)
	require.NoError(t, err)

	// awserrors.UnmarshalJsonPayload returns ValidationError on parse failure.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorValidationError, errResp["Code"])
}

func TestHandleEC2ModifyVolume_VolumeNotFound(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.ModifyVolume", "spinifex-workers", asMsgHandler(daemon.handleEC2ModifyVolume))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.ModifyVolumeInput{
		VolumeId: aws.String("vol-nonexistent"),
		Size:     aws.Int64(16),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequestAs(daemon.natsConn, "ec2.ModifyVolume", reqData, testAccountID, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidVolumeNotFound, errResp["Code"])
}

// --- handleEC2CreateImage tests ---

func TestHandleEC2CreateImage_InstanceNotFound(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String("i-nonexistent"),
		Name:       aws.String("my-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request("ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"])
}

func TestHandleEC2CreateImage_MissingInstanceId(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		Name: aws.String("my-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request("ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, errResp["Code"])
}

func TestHandleEC2CreateImage_InvalidState(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	// Add an instance in "pending" state (not running or stopped)
	daemon.vmMgr.Insert(&vm.VM{
		ID:        "i-pending123",
		Status:    vm.StatePending,
		AccountID: testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String("i-pending123"),
			ImageId:    aws.String("ami-source"),
			BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{
				{
					DeviceName: aws.String("/dev/sda1"),
					Ebs:        &ec2.EbsInstanceBlockDevice{VolumeId: aws.String("vol-root123")},
				},
			},
		},
	})
	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String("i-pending123"),
		Name:       aws.String("my-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, errResp["Code"])
}

func TestHandleEC2CreateImage_NoRootVolume(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	// Add instance with no block device mappings
	daemon.vmMgr.Insert(&vm.VM{
		ID:        "i-novol123",
		Status:    vm.StateRunning,
		AccountID: testAccountID,
		Instance: &ec2.Instance{
			InstanceId:          aws.String("i-novol123"),
			ImageId:             aws.String("ami-source"),
			BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{},
		},
	})
	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String("i-novol123"),
		Name:       aws.String("my-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	// No root volume on the instance — handleEC2CreateImage logs an
	// error and returns ServerInternal (data-integrity guard).
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, errResp["Code"])
}

func TestHandleEC2CreateImage_MalformedJSON(t *testing.T) {
	t.Parallel()
	natsURL := privateNATSURL(t)

	daemon := createFullTestDaemon(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("ec2.CreateImage", []byte(`{bad json}`), 5*time.Second)
	require.NoError(t, err)

	// awserrors.UnmarshalJsonPayload returns ValidationError on parse failure.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorValidationError, errResp["Code"])
}

// --- handleEC2StartStoppedInstance tests ---

func TestHandleEC2StartStoppedInstance_MissingInstance(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.start", "spinifex-workers", asMsgHandler(daemon.handleEC2StartStoppedInstance))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Request to start a non-existent instance
	reqData, _ := json.Marshal(map[string]string{"instance_id": "i-nonexistent"})
	reply, err := daemon.natsConn.Request("ec2.start", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"])
}

func TestHandleEC2StartStoppedInstance_MissingInstanceID(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.start", "spinifex-workers", asMsgHandler(daemon.handleEC2StartStoppedInstance))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Request with empty instance_id
	reqData, _ := json.Marshal(map[string]string{"instance_id": ""})
	reply, err := daemon.natsConn.Request("ec2.start", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorMissingParameter, errResp["Code"])
}

// Starting an instance that is not stopped is IncorrectInstanceState rather
// than NotFound, which is the distinction a caller retries on.
//
// The instance is put in the vmMgr and nowhere else on purpose. Writing a
// running instance through WriteStoppedInstance no longer constructs this: one
// key holds an instance for its whole life, so that write stamps the state it
// means instead of storing a record the listing would then decline to find.
// What is left is the race the taxonomy was written for — the stopped record is
// gone because a claim already started the instance here.
func TestHandleEC2StartStoppedInstance_NotStoppedState(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	daemon.vmMgr.Insert(&vm.VM{
		ID:           "i-running-shared",
		Status:       vm.StateRunning,
		InstanceType: getTestInstanceType(t),
		AccountID:    testAccountID,
	})

	sub, err := daemon.natsConn.QueueSubscribe("ec2.start", "spinifex-workers", asMsgHandler(daemon.handleEC2StartStoppedInstance))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(map[string]string{"instance_id": "i-running-shared"})
	reply, err := natsRequest(daemon.natsConn, "ec2.start", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectInstanceState, errResp["Code"])
}

// --- handleEC2DescribeStoppedInstances tests ---

func TestHandleEC2DescribeStoppedInstances_ReturnsStoppedInstances(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	// Write stopped instances to shared KV with full reservation/instance metadata
	stoppedVM := &vm.VM{
		ID:           "i-describe-stopped-001",
		Status:       vm.StateStopped,
		InstanceType: getTestInstanceType(t),
		LastNode:     "node-1",
		AccountID:    testAccountID,
		Reservation: &ec2.Reservation{
			ReservationId: aws.String("r-test-001"),
			OwnerId:       aws.String("123456789012"),
		},
		Instance: &ec2.Instance{
			InstanceId:   aws.String("i-describe-stopped-001"),
			InstanceType: aws.String(getTestInstanceType(t)),
		},
	}
	err := daemon.jsManager.WriteStoppedInstance(stoppedVM.ID, stoppedVM)
	require.NoError(t, err)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeStoppedInstances", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeStoppedInstances)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstancesInput{}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeStoppedInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstancesOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)

	// Find our stopped instance in the output
	found := false
	for _, res := range output.Reservations {
		for _, inst := range res.Instances {
			if inst.InstanceId != nil && *inst.InstanceId == "i-describe-stopped-001" {
				found = true
				assert.Equal(t, "stopped", *inst.State.Name)
				assert.Equal(t, int64(80), *inst.State.Code)
			}
		}
	}
	assert.True(t, found, "Should find stopped instance in DescribeStoppedInstances output")

	// Cleanup
	_ = daemon.jsManager.DeleteStoppedInstance(stoppedVM.ID)
}

func TestHandleEC2DescribeStoppedInstances_WithFilter(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	// Write two stopped instances
	for _, id := range []string{"i-filter-001", "i-filter-002"} {
		v := &vm.VM{
			ID:        id,
			Status:    vm.StateStopped,
			LastNode:  "node-1",
			AccountID: testAccountID,
			Reservation: &ec2.Reservation{
				ReservationId: aws.String("r-filter"),
				OwnerId:       aws.String("123456789012"),
			},
			Instance: &ec2.Instance{
				InstanceId: aws.String(id),
			},
		}
		err := daemon.jsManager.WriteStoppedInstance(id, v)
		require.NoError(t, err)
	}

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeStoppedInstances", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeStoppedInstances)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Filter for only one instance
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []*string{aws.String("i-filter-001")},
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeStoppedInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstancesOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)

	// Count matching instances
	var matchCount int
	for _, res := range output.Reservations {
		for _, inst := range res.Instances {
			if inst.InstanceId != nil && *inst.InstanceId == "i-filter-001" {
				matchCount++
			}
			// Should NOT contain i-filter-002
			if inst.InstanceId != nil && *inst.InstanceId == "i-filter-002" {
				t.Error("Should not contain i-filter-002 when filtering for i-filter-001")
			}
		}
	}
	assert.Equal(t, 1, matchCount, "Should find exactly one filtered instance")

	// Cleanup
	_ = daemon.jsManager.DeleteStoppedInstance("i-filter-001")
	_ = daemon.jsManager.DeleteStoppedInstance("i-filter-002")
}

// --- handleEC2TerminateStoppedInstance wrapper smoke test ---
//
// Detailed logic coverage lives in
// domains/ec2/instance/service_impl_test.go (TestTerminateStoppedInstance_*).
// The wrapper smoke case is TestHandleEC2TerminateStoppedInstance_WritesToTerminatedKV
// further below; it confirms the NATS → handleNATSRequest → service round-trip
// stays intact end-to-end against real JetStream KV.

func TestHandleEC2GetConsoleOutput(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL
	daemon := createFullTestDaemon(t, natsURL)

	instanceID := "i-console-test-001"

	// Create a temp console log file
	tmpDir := t.TempDir()
	logPath := tmpDir + "/console-" + instanceID + ".log"
	require.NoError(t, os.WriteFile(logPath, []byte("Hello from serial console\nBoot complete."), 0644))

	// Add an instance with console log path
	daemon.vmMgr.Insert(&vm.VM{
		ID:        instanceID,
		Status:    vm.StateRunning,
		AccountID: testAccountID,
		Config: vm.Config{
			ConsoleLogPath: logPath,
		},
	})
	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", instanceID)
	sub, err := daemon.natsConn.Subscribe(topic, daemon.handleEC2GetConsoleOutput)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetConsoleOutputInput{
		InstanceId: aws.String(instanceID),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, topic, reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.GetConsoleOutputOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	assert.NotNil(t, output.Output)
	assert.NotEmpty(t, *output.Output)
	assert.NotNil(t, output.Timestamp)

	// Decode base64 output and verify content
	decoded, err := base64.StdEncoding.DecodeString(*output.Output)
	require.NoError(t, err)
	assert.Contains(t, string(decoded), "Boot complete.")
}

func TestHandleEC2GetConsoleOutput_ReadsRetiredFileWhenLiveNameIsGone(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-console-retired-001"
	logPath := t.TempDir() + "/console-" + instanceID + ".log"
	var body bytes.Buffer
	for i := 0; body.Len() < 200<<10; i++ {
		fmt.Fprintf(&body, "l%014d\n", i)
	}
	require.NoError(t, os.WriteFile(vm.RetiredConsolePath(logPath), body.Bytes(), 0o644))

	daemon.vmMgr.Insert(&vm.VM{
		ID:        instanceID,
		Status:    vm.StateShuttingDown,
		AccountID: testAccountID,
		Config:    vm.Config{ConsoleLogPath: logPath},
	})

	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", instanceID)
	sub, err := daemon.natsConn.Subscribe(topic, daemon.handleEC2GetConsoleOutput)
	require.NoError(t, err)
	defer sub.Unsubscribe()
	reqData, _ := json.Marshal(&ec2.GetConsoleOutputInput{InstanceId: aws.String(instanceID)})
	reply, err := natsRequest(daemon.natsConn, topic, reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.GetConsoleOutputOutput
	require.NoError(t, json.Unmarshal(reply.Data, &output))
	decoded, err := base64.StdEncoding.DecodeString(*output.Output)
	require.NoError(t, err)
	want := body.Bytes()[body.Len()-64*1024:]
	decodedSize := len(decoded)
	assert.Equal(t, 64*1024, decodedSize)
	assert.True(t, bytes.Equal(want, decoded), "the newest 64 KiB of the retired file")
}

func TestHandleEC2GetConsoleOutput_AfterTrimReturnsNewest64KiB(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-console-trim-001"
	dir := t.TempDir()
	logPath := dir + "/console-" + instanceID + ".log"
	var body bytes.Buffer
	for i := 0; body.Len() < 5<<20; i++ {
		fmt.Fprintf(&body, "l%014d\n", i)
	}
	require.NoError(t, os.WriteFile(logPath, body.Bytes(), 0o644))

	daemon.vmMgr.Insert(&vm.VM{
		ID:        instanceID,
		Status:    vm.StateRunning,
		AccountID: testAccountID,
		Config:    vm.Config{ConsoleLogPath: logPath},
	})
	reaper := vm.NewConsoleLogReaper(dir)
	_, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	info, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Equal(t, int64(1<<20), info.Size(), "the console must have been trimmed before it is read")

	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", instanceID)
	sub, err := daemon.natsConn.Subscribe(topic, daemon.handleEC2GetConsoleOutput)
	require.NoError(t, err)
	defer sub.Unsubscribe()
	reqData, _ := json.Marshal(&ec2.GetConsoleOutputInput{InstanceId: aws.String(instanceID)})
	reply, err := natsRequest(daemon.natsConn, topic, reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.GetConsoleOutputOutput
	require.NoError(t, json.Unmarshal(reply.Data, &output))
	decoded, err := base64.StdEncoding.DecodeString(*output.Output)
	require.NoError(t, err)
	want := body.Bytes()[body.Len()-64*1024:]
	decodedSize := len(decoded)
	assert.Equal(t, 64*1024, decodedSize)
	assert.True(t, bytes.Equal(want, decoded), "the response is the newest 64 KiB of the original console")
}

func TestHandleEC2GetConsoleOutput_EmptyLog(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL
	daemon := createFullTestDaemon(t, natsURL)

	instanceID := "i-console-empty-001"

	// Instance exists but no log file yet
	daemon.vmMgr.Insert(&vm.VM{
		ID:        instanceID,
		Status:    vm.StateRunning,
		AccountID: testAccountID,
		Config: vm.Config{
			ConsoleLogPath: "/nonexistent/console.log",
		},
	})
	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", instanceID)
	sub, err := daemon.natsConn.Subscribe(topic, daemon.handleEC2GetConsoleOutput)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetConsoleOutputInput{
		InstanceId: aws.String(instanceID),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, topic, reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.GetConsoleOutputOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	assert.NotNil(t, output.Output)
	assert.Empty(t, *output.Output)
}

func TestHandleEC2GetConsoleOutput_NotFound(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL
	daemon := createFullTestDaemon(t, natsURL)

	instanceID := "i-nonexistent-console"
	topic := fmt.Sprintf("ec2.%s.GetConsoleOutput", instanceID)
	sub, err := daemon.natsConn.Subscribe(topic, daemon.handleEC2GetConsoleOutput)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetConsoleOutputInput{
		InstanceId: aws.String(instanceID),
	}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request(topic, reqData, 5*time.Second)
	require.NoError(t, err)

	// Should get an error response (instance not found)
	assert.Contains(t, string(reply.Data), "InvalidInstanceID.NotFound")
}

// TestAttachVolume_ZoneMismatch verifies that attaching a volume in a different AZ
// returns InvalidVolume.ZoneMismatch instead of proceeding.
func TestAttachVolume_ZoneMismatch(t *testing.T) {
	t.Parallel()
	natsURL := sharedNATSURL
	daemon, store := createFullTestDaemonWithStore(t, natsURL)

	// Set the daemon's AZ
	daemon.config.AZ = "us-east-1a"

	instanceID := "i-test-az-mismatch"
	volumeID := "vol-az-mismatch"

	// Create a running instance
	instance := &vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	// Create a volume in a different AZ
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:         volumeID,
		CapacityGiB:      10,
		State:            "available",
		AvailabilityZone: "us-west-2a",
		TenantID:         testAccountID,
	})

	// Subscribe handler
	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: &ec2v1.AttachVolumeData{
			VolumeID: volumeID,
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "InvalidVolume.ZoneMismatch")
}

// --- handleEC2ModifyInstanceAttribute wrapper smoke test ---
//
// Detailed logic coverage lives in
// domains/ec2/instance/service_impl_test.go (TestModifyInstanceAttribute_*).
// This case keeps one end-to-end NATS → handleNATSRequest → service round-trip
// to confirm the daemon wiring stays intact.

func TestHandleEC2ModifyInstanceAttribute_WrapperRoundTrip(t *testing.T) {
	t.Parallel()
	natsURL := sharedJSNATSURL

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.ModifyInstanceAttribute", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.ModifyInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-modify-wrapper-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Config:       vm.Config{InstanceType: "t3.micro"},
		Instance: &ec2.Instance{
			InstanceId:   aws.String(instanceID),
			InstanceType: aws.String("t3.micro"),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.ModifyInstanceAttributeInput{
		InstanceId:   aws.String(instanceID),
		InstanceType: &ec2.AttributeValue{Value: aws.String("t3.medium")},
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.ModifyInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, `{}`, string(reply.Data))

	updated, err := daemon.jsManager.LoadStoppedInstance(instanceID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, "t3.medium", updated.InstanceType)
}

// --- DescribeInstanceAttribute daemon tests ---

func TestHandleEC2DescribeInstanceAttribute_RunningInstance_InstanceType(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-run-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId:   aws.String(instanceID),
			InstanceType: aws.String("t3.micro"),
		},
	}

	daemon.vmMgr.Insert(instance)
	t.Cleanup(func() {
		daemon.vmMgr.Delete(instanceID)
	})

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameInstanceType),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	require.NotNil(t, output.InstanceType)
	assert.Equal(t, "t3.micro", *output.InstanceType.Value)
}

func TestHandleEC2DescribeInstanceAttribute_StoppedInstance_InstanceType(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-stop-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.medium",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId:   aws.String(instanceID),
			InstanceType: aws.String("t3.medium"),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameInstanceType),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	require.NotNil(t, output.InstanceType)
	assert.Equal(t, "t3.medium", *output.InstanceType.Value)
}

func TestHandleEC2DescribeInstanceAttribute_UserData(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-ud-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		RunInstancesInput: &ec2.RunInstancesInput{
			// base64("#!/bin/bash") — DescribeInstanceAttribute returns user-data base64-encoded.
			UserData: aws.String("IyEvYmluL2Jhc2g="),
		},
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameUserData),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.UserData)
	assert.Equal(t, "IyEvYmluL2Jhc2g=", *output.UserData.Value)
}

func TestHandleEC2DescribeInstanceAttribute_DefaultAttribute_DisableApiTermination(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Smoke test the daemon→service delegate: write a stopped instance with
	// the protection flag set and confirm the round-trip surfaces the real
	// value (not the pre-migration hardcoded false).
	instanceID := "i-describe-def-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
		},
		RunInstancesInput: &ec2.RunInstancesInput{
			DisableApiTermination: aws.Bool(true),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameDisableApiTermination),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.DisableApiTermination)
	assert.True(t, *output.DisableApiTermination.Value)
}

func TestHandleEC2DescribeInstanceAttribute_DefaultAttribute_ShutdownBehavior(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-shut-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameInstanceInitiatedShutdownBehavior),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.InstanceInitiatedShutdownBehavior)
	assert.Equal(t, "stop", *output.InstanceInitiatedShutdownBehavior.Value)
}

func TestHandleEC2DescribeInstanceAttribute_GroupSet_WithSecurityGroups(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-gs-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
			SecurityGroups: []*ec2.GroupIdentifier{
				{GroupId: aws.String("sg-111"), GroupName: aws.String("default")},
				{GroupId: aws.String("sg-222"), GroupName: aws.String("web")},
			},
		},
	}

	daemon.vmMgr.Insert(instance)
	t.Cleanup(func() {
		daemon.vmMgr.Delete(instanceID)
	})

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameGroupSet),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	require.Len(t, output.Groups, 2)
	assert.Equal(t, "sg-111", *output.Groups[0].GroupId)
	assert.Equal(t, "sg-222", *output.Groups[1].GroupId)
}

func TestHandleEC2DescribeInstanceAttribute_GroupSet_NilInstance(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-gs-nil-001"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		InstanceType: "t3.micro",
		AccountID:    testAccountID,
		Instance:     nil,
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameGroupSet),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceAttributeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.Equal(t, instanceID, *output.InstanceId)
	require.NotNil(t, output.Groups, "Groups should be empty slice, not nil")
	assert.Empty(t, output.Groups)
}

func TestHandleEC2DescribeInstanceAttribute_InstanceNotFound(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String("i-nonexistent"),
		Attribute:  aws.String(ec2.InstanceAttributeNameInstanceType),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"])
}

func TestHandleEC2DescribeInstanceAttribute_UnsupportedAttribute(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	instanceID := "i-describe-unsup-001"
	instance := &vm.VM{
		ID:        instanceID,
		Status:    vm.StateStopped,
		AccountID: testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
		},
	}
	err = daemon.jsManager.WriteStoppedInstance(instanceID, instance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(instanceID) })

	input := &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  aws.String(ec2.InstanceAttributeNameEnaSupport),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceAttribute", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, errResp["Code"])
	assert.Equal(t, "Value (enaSupport) for parameter attribute is invalid. Unknown attribute.", errResp["Message"])
}

func TestHandleEC2DescribeInstanceAttribute_InvalidJSON(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceAttribute", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceAttribute)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("ec2.DescribeInstanceAttribute", []byte(`{invalid`), 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	// awserrors.UnmarshalJsonPayload returns ValidationError on parse failure.
	assert.Equal(t, awserrors.ErrorValidationError, errResp["Code"])
}

// --- Delegate handler round-trip tests (table-driven) ---
// Each of these handlers is a single line delegating to handleNATSRequest.
// This test verifies the wiring is correct by sending a NATS request and
// checking for a valid JSON response.

// delegateHandlerCase describes one delegate handler round-trip: subscribe
// handler on topic, request input, expect either expectedCode ("" → success)
// or a non-empty success object (allowEmpty → `{}` is acceptable).
type delegateHandlerCase struct {
	name         string
	topic        string
	handler      func(*nats.Msg)
	input        any
	expectedCode string
	allowEmpty   bool
}

// runDelegateHandlerCases drives each case as a subtest over nc, asserting the
// reply against assertExpectedResponse.
func runDelegateHandlerCases(t *testing.T, nc *nats.Conn, cases []delegateHandlerCase) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			sub, err := nc.QueueSubscribe(tt.topic, "spinifex-workers", tt.handler)
			require.NoError(t, err)
			defer sub.Unsubscribe()

			reqData, err := json.Marshal(tt.input)
			require.NoError(t, err)

			reply, err := natsRequest(nc, tt.topic, reqData, 5*time.Second)
			require.NoError(t, err)
			require.NotNil(t, reply)

			assertExpectedResponse(t, reply.Data, tt.expectedCode, tt.allowEmpty)
		})
	}
}

func TestDelegateHandlers_RoundTrip(t *testing.T) {
	daemon := createFullTestDaemon(t, sharedNATSURL)

	// DeleteTags' no-owner path falls back to the shared stopped store; give
	// the service an empty one so an absent instance resolves to NotFound.
	daemon.instanceService = ec2instance.NewInstanceServiceImpl(
		daemon.config, daemon.resourceMgr.instanceTypes, daemon.natsConn,
		objectstore.NewMemoryObjectStore(), daemon.vmMgr, daemon.resourceMgr,
		vmmock.New())
	daemon.instanceService.SetRunInstancesDeps(daemon.imageService, daemon.keyService, nil, nil)

	tests := []delegateHandlerCase{
		{
			name:    "DeleteKeyPair",
			topic:   "ec2.test.DeleteKeyPair",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.keyService.DeleteKeyPair)),
			input:   &ec2.DeleteKeyPairInput{KeyName: aws.String("nonexistent-key")},
			// Idempotent delete: missing key returns a success response.
		},
		{
			name:         "ImportKeyPair",
			topic:        "ec2.test.ImportKeyPair",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.keyService.ImportKeyPair)),
			input:        &ec2.ImportKeyPairInput{KeyName: aws.String("imported-key"), PublicKeyMaterial: []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test")},
			expectedCode: awserrors.ErrorInvalidKeyFormat,
		},
		{
			name:         "CreateVolume",
			topic:        "ec2.test.CreateVolume",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.volumeService.CreateVolume)),
			input:        &ec2.CreateVolumeInput{AvailabilityZone: aws.String("us-east-1a"), Size: aws.Int64(10)},
			expectedCode: awserrors.ErrorInvalidAvailabilityZone,
		},
		{
			name:    "DescribeVolumeStatus",
			topic:   "ec2.test.DescribeVolumeStatus",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.volumeService.DescribeVolumeStatus)),
			input:   &ec2.DescribeVolumeStatusInput{},
		},
		{
			name:         "DeleteVolume",
			topic:        "ec2.test.DeleteVolume",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.volumeService.DeleteVolume)),
			input:        &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-nonexistent")},
			expectedCode: awserrors.ErrorInvalidVolumeNotFound,
		},
		{
			name:         "CreateSnapshot",
			topic:        "ec2.test.CreateSnapshot",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.snapshotService.CreateSnapshot)),
			input:        &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-nonexistent")},
			expectedCode: awserrors.ErrorInvalidVolumeNotFound,
		},
		{
			name:    "DescribeSnapshots",
			topic:   "ec2.test.DescribeSnapshots",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.snapshotService.DescribeSnapshots)),
			input:   &ec2.DescribeSnapshotsInput{},
		},
		{
			name:         "DeleteSnapshot",
			topic:        "ec2.test.DeleteSnapshot",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.snapshotService.DeleteSnapshot)),
			input:        &ec2.DeleteSnapshotInput{SnapshotId: aws.String("snap-nonexistent")},
			expectedCode: awserrors.ErrorInvalidSnapshotNotFound,
		},
		{
			name:         "CopySnapshot",
			topic:        "ec2.test.CopySnapshot",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.snapshotService.CopySnapshot)),
			input:        &ec2.CopySnapshotInput{SourceRegion: aws.String("us-east-1"), SourceSnapshotId: aws.String("snap-nonexistent")},
			expectedCode: awserrors.ErrorInvalidSnapshotNotFound,
		},
		{
			name:    "DeleteTags",
			topic:   "ec2.test.DeleteTags",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.deleteTags)),
			// Instance IDs route to the owning daemon; with no owner
			// subscribed the mutation is rejected rather than written blind.
			input:        &ec2.DeleteTagsInput{Resources: []*string{aws.String("i-12345678")}},
			expectedCode: awserrors.ErrorInvalidInstanceIDNotFound,
		},
		{
			name:    "DescribeTags",
			topic:   "ec2.test.DescribeTags",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.tagsService.DescribeTags)),
			input:   &ec2.DescribeTagsInput{},
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// assertExpectedResponse decodes a NATS reply payload and asserts either
// the specified AWS error Code (when expectedCode is non-empty) or a
// non-empty success object. Rejects `null` unconditionally and rejects
// `{}` unless allowEmpty is true (some void no-op handlers legitimately
// reply `{}`). Catches the silent regression where a handler swallows an
// error and replies with `null` / `{}`.
func assertExpectedResponse(t *testing.T, data []byte, expectedCode string, allowEmpty bool) {
	t.Helper()
	require.NotEmpty(t, data, "handler must respond with a body, not an empty payload")

	var resp map[string]any
	require.NoError(t, json.Unmarshal(data, &resp),
		"response must be a JSON object: %s", string(data))
	require.NotNil(t, resp, "response must not be JSON null: %s", string(data))

	if expectedCode != "" {
		assert.Equal(t, expectedCode, resp["Code"],
			"response should carry the expected AWS error Code: %s", string(data))
		return
	}
	if !allowEmpty {
		require.NotEmpty(t, resp,
			"success response must not be an empty object `{}`: %s", string(data))
	}
	_, hasCode := resp["Code"]
	assert.False(t, hasCode,
		"success response should not carry a Code field: %s", string(data))
}

// --- daemonIP tests ---

func TestDaemonIP(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		expected string
	}{
		{"HostPort", "10.0.0.1:4432", "10.0.0.1"},
		{"HostOnly", "myhost", "myhost"},
		{"IPv6", "[::1]:4432", "::1"},
		{"EmptyString", "", ""},
		{"HostPortZero", "0.0.0.0:0", "127.0.0.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			daemon := createTestDaemon(t, sharedNATSURL)
			daemon.config.Daemon.Host = tt.host
			assert.Equal(t, tt.expected, daemon.daemonIP())
		})
	}
}

// --- handleNodeStatus tests ---

func TestHandleNodeStatus(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)

	// Set identifiable config values
	daemon.config.Region = "us-west-2"
	daemon.config.AZ = "us-west-2a"
	daemon.config.Daemon.Host = "10.0.0.5:4432"

	// Add some VMs (2 running, 1 stopped — only running counted)
	daemon.vmMgr.Insert(&vm.VM{ID: "i-run-1", Status: vm.StateRunning})
	daemon.vmMgr.Insert(&vm.VM{ID: "i-run-2", Status: vm.StateRunning})
	daemon.vmMgr.Insert(&vm.VM{ID: "i-stop-1", Status: vm.StateStopped})
	sub, err := daemon.natsConn.Subscribe("spinifex.node.status.test", asMsgHandler(daemon.handleNodeStatus))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("spinifex.node.status.test", nil, 5*time.Second)
	require.NoError(t, err)

	var resp clusterv1.NodeStatusResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, daemon.node, resp.Node)
	assert.Equal(t, "Ready", resp.Status)
	assert.Equal(t, "10.0.0.5", resp.Host)
	assert.Equal(t, "us-west-2", resp.Region)
	assert.Equal(t, "us-west-2a", resp.AZ)
	assert.GreaterOrEqual(t, resp.Uptime, int64(0))
	assert.Equal(t, 2, resp.VMCount)
	assert.Positive(t, resp.TotalVCPU)
	assert.Greater(t, resp.TotalMemGB, 0.0)
	assert.Equal(t, daemon.resourceMgr.reservedVCPU, resp.ReservedVCPU, "ReservedVCPU must be populated on wire")
	assert.InDelta(t, daemon.resourceMgr.reservedMem, resp.ReservedMemGB, 0.001, "ReservedMemGB must be populated on wire")
	assert.Positive(t, resp.ReservedVCPU, "default reserve is non-zero")
	assert.Greater(t, resp.ReservedMemGB, 0.0, "default reserve is non-zero")
}

func TestHandleNodeStatus_NoVMs(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)
	daemon.config.Daemon.Host = "192.168.1.1:4432"

	sub, err := daemon.natsConn.Subscribe("spinifex.node.status.empty", asMsgHandler(daemon.handleNodeStatus))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("spinifex.node.status.empty", nil, 5*time.Second)
	require.NoError(t, err)

	var resp clusterv1.NodeStatusResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, 0, resp.VMCount)
	assert.Equal(t, "Ready", resp.Status)
	assert.Positive(t, resp.ReservedVCPU, "default reserve is exposed even when no VMs")
	assert.Greater(t, resp.ReservedMemGB, 0.0, "default reserve is exposed even when no VMs")
}

// --- handleNodeVMs tests ---

func TestHandleNodeVMs(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)
	daemon.config.Daemon.Host = "10.0.0.5:4432"

	instanceType := getTestInstanceType(t)
	launchTime := time.Date(2025, 1, 15, 10, 0, 0, 0, time.UTC)

	daemon.vmMgr.Insert(&vm.VM{
		ID:           "i-vm-1",
		Status:       vm.StateRunning,
		InstanceType: instanceType,
		Instance: &ec2.Instance{
			LaunchTime: &launchTime,
		},
	})
	daemon.vmMgr.Insert(&vm.VM{
		ID:           "i-vm-2",
		Status:       vm.StateStopped,
		InstanceType: instanceType,
		Instance:     nil, // no launch time
	})
	sub, err := daemon.natsConn.Subscribe("spinifex.node.vms.test", asMsgHandler(daemon.handleNodeVMs))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("spinifex.node.vms.test", nil, 5*time.Second)
	require.NoError(t, err)

	var resp clusterv1.NodeVMsResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, daemon.node, resp.Node)
	assert.Equal(t, "10.0.0.5", resp.Host)
	assert.Len(t, resp.VMs, 2)

	// Build a lookup by instance ID
	vmsByID := make(map[string]clusterv1.VMInfo)
	for _, v := range resp.VMs {
		vmsByID[v.InstanceID] = v
	}

	vm1 := vmsByID["i-vm-1"]
	assert.Equal(t, "running", vm1.Status)
	assert.Equal(t, instanceType, vm1.InstanceType)
	assert.Positive(t, vm1.VCPU)
	assert.Greater(t, vm1.MemoryGB, 0.0)
	assert.Equal(t, launchTime.Unix(), vm1.LaunchTime)

	vm2 := vmsByID["i-vm-2"]
	assert.Equal(t, "stopped", vm2.Status)
	assert.Equal(t, int64(0), vm2.LaunchTime)
}

func TestHandleNodeVMs_Empty(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)
	daemon.config.Daemon.Host = "10.0.0.5:4432"

	sub, err := daemon.natsConn.Subscribe("spinifex.node.vms.empty", asMsgHandler(daemon.handleNodeVMs))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("spinifex.node.vms.empty", nil, 5*time.Second)
	require.NoError(t, err)

	var resp clusterv1.NodeVMsResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Equal(t, daemon.node, resp.Node)
	assert.Empty(t, resp.VMs)
}

func TestHandleNodeVMs_UnknownInstanceType(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)
	daemon.config.Daemon.Host = "10.0.0.5:4432"

	daemon.vmMgr.Insert(&vm.VM{
		ID:           "i-vm-unknown",
		Status:       vm.StateRunning,
		InstanceType: "z99.mega", // not in instanceTypes map
	})
	sub, err := daemon.natsConn.Subscribe("spinifex.node.vms.unknown", asMsgHandler(daemon.handleNodeVMs))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := daemon.natsConn.Request("spinifex.node.vms.unknown", nil, 5*time.Second)
	require.NoError(t, err)

	var resp clusterv1.NodeVMsResponse
	err = json.Unmarshal(reply.Data, &resp)
	require.NoError(t, err)

	assert.Len(t, resp.VMs, 1)
	assert.Equal(t, 0, resp.VMs[0].VCPU)
	assert.Equal(t, 0.0, resp.VMs[0].MemoryGB)
}

// --- VPC/IGW daemon handler round-trip tests ---

// createVPCTestDaemon creates a test daemon with VPC and IGW services initialized
// using an isolated JetStream server for KV storage.
func createVPCTestDaemon(t *testing.T) *Daemon {
	t.Helper()

	// The daemon shares the services' server, so subjects it serves stay private.
	ns, nc, _ := testutil.StartTestJetStream(t)
	daemon := createTestDaemon(t, ns.ClientURL())

	testutil.StubVpcdSGResponder(t, nc)

	vpcSvc, err := ec2vpc.NewVPCServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.vpcService = vpcSvc

	igwSvc, err := ec2igw.NewIGWServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.igwService = igwSvc

	return daemon
}

// Attaching an IGW is asynchronous, so nothing confirms the attachment during
// this test. Both regressions it guards were invisible while the default-VPC
// bootstrap derived "does this VPC have a gateway" from the describe
// projection, which reports only confirmed attachments.
func TestEnsureDefaultVPCInfrastructure_PendingAttachIsNotReDone(t *testing.T) {
	t.Parallel()
	daemon := createTestDaemon(t, sharedNATSURL)

	// One JetStream for all three services: CreateRoute validates the gateway
	// against the IGW bucket, so a separate store would fail the lookup.
	_, nc, _ := testutil.StartTestJetStream(t)
	testutil.StubVpcdSGResponder(t, nc)

	vpcSvc, err := ec2vpc.NewVPCServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.vpcService = vpcSvc
	igwSvc, err := ec2igw.NewIGWServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.igwService = igwSvc
	rtbSvc, err := ec2routetable.NewRouteTableServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.routeTableService = rtbSvc

	const accountID = "000000000042"
	_, err = vpcSvc.EnsureDefaultVPC(accountID)
	require.NoError(t, err)

	daemon.ensureDefaultVPCInfrastructureFor(t.Context(), accountID)

	// The route must be added in the same call: waiting for confirmation would
	// leave a new account's default VPC with no egress until a later restart.
	rtbs, err := rtbSvc.DescribeRouteTables(t.Context(), &ec2.DescribeRouteTablesInput{}, accountID)
	require.NoError(t, err)
	require.Len(t, rtbs.RouteTables, 1)
	var defaultRoutes int
	for _, r := range rtbs.RouteTables[0].Routes {
		if aws.StringValue(r.DestinationCidrBlock) == "0.0.0.0/0" {
			defaultRoutes++
			assert.NotEmpty(t, aws.StringValue(r.GatewayId))
		}
	}
	assert.Equal(t, 1, defaultRoutes, "the default VPC must get its 0.0.0.0/0 route even though the attach is unconfirmed")

	// A restart inside the pending window must reuse the gateway, not add one.
	daemon.ensureDefaultVPCInfrastructureFor(t.Context(), accountID)

	igws, err := igwSvc.DescribeInternetGateways(t.Context(), &ec2.DescribeInternetGatewaysInput{}, accountID)
	require.NoError(t, err)
	assert.Len(t, igws.InternetGateways, 1,
		"a second gateway was attached to the same VPC: intent.IGWs keys by VPC, so one of them orphans")
}

func TestDelegateHandlers_VPC(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	tests := []delegateHandlerCase{
		{
			name:    "CreateVpc",
			topic:   "ec2.test.CreateVpc",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)),
			input:   &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")},
		},
		{
			name:         "DeleteVpc",
			topic:        "ec2.test.DeleteVpc",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DeleteVpc)),
			input:        &ec2.DeleteVpcInput{VpcId: aws.String("vpc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidVpcIDNotFound,
		},
		{
			name:    "DescribeVpcs",
			topic:   "ec2.test.DescribeVpcs",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeVpcs)),
			input:   &ec2.DescribeVpcsInput{},
		},
		{
			name:    "CreateSubnet",
			topic:   "ec2.test.CreateSubnet",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateSubnet)),
			input: &ec2.CreateSubnetInput{
				VpcId:     aws.String("vpc-nonexistent"),
				CidrBlock: aws.String("10.0.1.0/24"),
			},
			expectedCode: awserrors.ErrorInvalidVpcIDNotFound,
		},
		{
			name:         "DeleteSubnet",
			topic:        "ec2.test.DeleteSubnet",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DeleteSubnet)),
			input:        &ec2.DeleteSubnetInput{SubnetId: aws.String("subnet-nonexistent")},
			expectedCode: awserrors.ErrorInvalidSubnetIDNotFound,
		},
		{
			name:    "DescribeSubnets",
			topic:   "ec2.test.DescribeSubnets",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeSubnets)),
			input:   &ec2.DescribeSubnetsInput{},
		},
		{
			name:         "CreateNetworkInterface",
			topic:        "ec2.test.CreateNetworkInterface",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateNetworkInterface)),
			input:        &ec2.CreateNetworkInterfaceInput{SubnetId: aws.String("subnet-nonexistent")},
			expectedCode: awserrors.ErrorInvalidSubnetIDNotFound,
		},
		{
			name:         "DeleteNetworkInterface",
			topic:        "ec2.test.DeleteNetworkInterface",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DeleteNetworkInterface)),
			input:        &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String("eni-nonexistent")},
			expectedCode: awserrors.ErrorInvalidNetworkInterfaceIDNotFound,
		},
		{
			name:    "DescribeNetworkInterfaces",
			topic:   "ec2.test.DescribeNetworkInterfaces",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeNetworkInterfaces)),
			input:   &ec2.DescribeNetworkInterfacesInput{},
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

func TestDelegateHandlers_IGW(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	tests := []delegateHandlerCase{
		{
			name:    "CreateInternetGateway",
			topic:   "ec2.test.CreateInternetGateway",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.CreateInternetGateway)),
			input:   &ec2.CreateInternetGatewayInput{},
		},
		{
			name:         "DeleteInternetGateway",
			topic:        "ec2.test.DeleteInternetGateway",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.DeleteInternetGateway)),
			input:        &ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String("igw-nonexistent")},
			expectedCode: awserrors.ErrorInvalidInternetGatewayIDNotFound,
		},
		{
			name:    "DescribeInternetGateways",
			topic:   "ec2.test.DescribeInternetGateways",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.DescribeInternetGateways)),
			input:   &ec2.DescribeInternetGatewaysInput{},
		},
		{
			name:    "AttachInternetGateway",
			topic:   "ec2.test.AttachInternetGateway",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.AttachInternetGateway)),
			input: &ec2.AttachInternetGatewayInput{
				InternetGatewayId: aws.String("igw-nonexistent"),
				VpcId:             aws.String("vpc-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidInternetGatewayIDNotFound,
		},
		{
			name:    "DetachInternetGateway",
			topic:   "ec2.test.DetachInternetGateway",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.DetachInternetGateway)),
			input: &ec2.DetachInternetGatewayInput{
				InternetGatewayId: aws.String("igw-nonexistent"),
				VpcId:             aws.String("vpc-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidInternetGatewayIDNotFound,
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

func TestHandleEC2CreateVpc_SuccessPath(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.CreateVpc", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateVpcInput{CidrBlock: aws.String("10.100.0.0/16")}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateVpc", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.CreateVpcOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.Vpc)
	assert.NotEmpty(t, *output.Vpc.VpcId)
	assert.Equal(t, "10.100.0.0/16", *output.Vpc.CidrBlock)
	assert.Equal(t, "available", *output.Vpc.State)
}

func TestHandleEC2CreateAndDescribeVpc_RoundTrip(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	createSub, err := daemon.natsConn.QueueSubscribe("ec2.CreateVpc", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)))
	require.NoError(t, err)
	defer createSub.Unsubscribe()

	describeSub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeVpcs", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeVpcs)))
	require.NoError(t, err)
	defer describeSub.Unsubscribe()

	// Create a VPC
	createInput := &ec2.CreateVpcInput{CidrBlock: aws.String("10.200.0.0/16")}
	reqData, _ := json.Marshal(createInput)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateVpc", reqData, 5*time.Second)
	require.NoError(t, err)

	var createOutput ec2.CreateVpcOutput
	require.NoError(t, json.Unmarshal(reply.Data, &createOutput))
	vpcID := *createOutput.Vpc.VpcId

	// Describe VPCs and verify the created VPC appears
	describeInput := &ec2.DescribeVpcsInput{}
	reqData, _ = json.Marshal(describeInput)
	reply, err = natsRequest(daemon.natsConn, "ec2.DescribeVpcs", reqData, 5*time.Second)
	require.NoError(t, err)

	var describeOutput ec2.DescribeVpcsOutput
	require.NoError(t, json.Unmarshal(reply.Data, &describeOutput))

	found := false
	for _, vpc := range describeOutput.Vpcs {
		if *vpc.VpcId == vpcID {
			found = true
			assert.Equal(t, "10.200.0.0/16", *vpc.CidrBlock)
		}
	}
	assert.True(t, found, "created VPC should appear in DescribeVpcs")
}

func TestHandleEC2CreateInternetGateway_SuccessPath(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.CreateInternetGateway", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.igwService.CreateInternetGateway)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateInternetGatewayInput{}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateInternetGateway", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.CreateInternetGatewayOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.InternetGateway)
	assert.NotEmpty(t, *output.InternetGateway.InternetGatewayId)
	assert.Greater(t, len(*output.InternetGateway.InternetGatewayId), 4)
}

func TestHandleEC2CreateSubnet_SuccessPath(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	createVpcSub, err := daemon.natsConn.QueueSubscribe("ec2.CreateVpc", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)))
	require.NoError(t, err)
	defer createVpcSub.Unsubscribe()

	createSubnetSub, err := daemon.natsConn.QueueSubscribe("ec2.CreateSubnet", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateSubnet)))
	require.NoError(t, err)
	defer createSubnetSub.Unsubscribe()

	// Create a VPC first
	vpcInput := &ec2.CreateVpcInput{CidrBlock: aws.String("10.50.0.0/16")}
	reqData, _ := json.Marshal(vpcInput)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateVpc", reqData, 5*time.Second)
	require.NoError(t, err)

	var vpcOutput ec2.CreateVpcOutput
	require.NoError(t, json.Unmarshal(reply.Data, &vpcOutput))
	vpcID := *vpcOutput.Vpc.VpcId

	// Create a subnet in the VPC
	subnetInput := &ec2.CreateSubnetInput{
		VpcId:     aws.String(vpcID),
		CidrBlock: aws.String("10.50.1.0/24"),
	}
	reqData, _ = json.Marshal(subnetInput)
	reply, err = natsRequest(daemon.natsConn, "ec2.CreateSubnet", reqData, 5*time.Second)
	require.NoError(t, err)

	var subnetOutput ec2.CreateSubnetOutput
	require.NoError(t, json.Unmarshal(reply.Data, &subnetOutput))
	require.NotNil(t, subnetOutput.Subnet)
	assert.NotEmpty(t, *subnetOutput.Subnet.SubnetId)
	assert.Equal(t, vpcID, *subnetOutput.Subnet.VpcId)
	assert.Equal(t, "10.50.1.0/24", *subnetOutput.Subnet.CidrBlock)
}

// TestDelegateHandlers_EIGW tests Egress-Only Internet Gateway delegate handlers.
// These need a JetStream-backed EIGW service since the service uses KV storage.
func TestDelegateHandlers_EIGW(t *testing.T) {
	daemon := createTestDaemon(t, sharedNATSURL)

	// Create an isolated JetStream NATS server for the EIGW service
	_, nc, _ := testutil.StartTestJetStream(t)

	eigwSvc, err := ec2eigw.NewEgressOnlyIGWServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.eigwService = eigwSvc

	tests := []delegateHandlerCase{
		{
			name:         "CreateEgressOnlyInternetGateway",
			topic:        "ec2.test.CreateEgressOnlyIGW",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.eigwService.CreateEgressOnlyInternetGateway)),
			input:        &ec2.CreateEgressOnlyInternetGatewayInput{VpcId: aws.String("vpc-123")},
			expectedCode: awserrors.ErrorInvalidVpcIDNotFound,
		},
		{
			name:         "DeleteEgressOnlyInternetGateway",
			topic:        "ec2.test.DeleteEgressOnlyIGW",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.eigwService.DeleteEgressOnlyInternetGateway)),
			input:        &ec2.DeleteEgressOnlyInternetGatewayInput{EgressOnlyInternetGatewayId: aws.String("eigw-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGatewayIDNotFound,
		},
		{
			name:    "DescribeEgressOnlyInternetGateways",
			topic:   "ec2.test.DescribeEgressOnlyIGWs",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.eigwService.DescribeEgressOnlyInternetGateways)),
			input:   &ec2.DescribeEgressOnlyInternetGatewaysInput{},
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- handleEC2ModifyVolume success path ---

func TestHandleEC2ModifyVolume_Success(t *testing.T) {
	t.Parallel()
	daemon, store := createFullTestDaemonWithStore(t, privateNATSURL(t))

	// Seed a volume in the store
	volumeID := "vol-modify-success"
	seedVolumeConfig(t, daemon, store, ebsmetadata.Volume{
		VolumeID:    volumeID,
		CapacityGiB: 10,
		State:       "available",
		VolumeType:  "gp3",
	})

	syncSub, err := daemon.natsConn.SubscribeSync("ebs.sync")
	require.NoError(t, err)
	defer syncSub.Unsubscribe()

	// The handler runs synchronously on a bound message, so anything it
	// publishes is on the connection before the absence check below.
	reqSub, err := daemon.natsConn.SubscribeSync("ec2.ModifyVolume")
	require.NoError(t, err)
	defer reqSub.Unsubscribe()
	inbox := nats.NewInbox()
	replySub, err := daemon.natsConn.SubscribeSync(inbox)
	require.NoError(t, err)
	defer replySub.Unsubscribe()

	input := &ec2.ModifyVolumeInput{
		VolumeId: aws.String(volumeID),
		Size:     aws.Int64(20),
	}
	reqData, _ := json.Marshal(input)
	req := nats.NewMsg("ec2.ModifyVolume")
	req.Reply = inbox
	req.Data = reqData
	req.Header.Set("X-Account-ID", testAccountID)
	require.NoError(t, daemon.natsConn.PublishMsg(req))

	bound, err := reqSub.NextMsg(5 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, outcomeSuccess, daemon.handleEC2ModifyVolume(bound))

	reply, err := replySub.NextMsg(5 * time.Second)
	require.NoError(t, err)
	require.NoError(t, daemon.natsConn.Flush())
	pending, _, err := syncSub.Pending()
	require.NoError(t, err)
	assert.Zero(t, pending, "ModifyVolume must not send ebs.sync")

	var output ec2.ModifyVolumeOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	require.NotNil(t, output.VolumeModification)
	assert.Equal(t, volumeID, *output.VolumeModification.VolumeId)
	assert.Equal(t, int64(10), *output.VolumeModification.OriginalSize)
	assert.Equal(t, int64(20), *output.VolumeModification.TargetSize)
	assert.Equal(t, "completed", *output.VolumeModification.ModificationState)
}

// --- handleEC2DescribeInstanceTypes with capacity filter ---

func TestHandleEC2DescribeInstanceTypes_CapacityFilter(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, privateNATSURL(t))

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeInstanceTypes", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceTypes)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Request with capacity=true filter
	input := &ec2.DescribeInstanceTypesInput{
		Filters: []*ec2.Filter{
			{
				Name:   aws.String("capacity"),
				Values: []*string{aws.String("true")},
			},
		},
	}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request("ec2.DescribeInstanceTypes", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceTypesOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	// Should return instance types that fit the node's available capacity
	assert.NotNil(t, output.InstanceTypes)
}

func TestHandleEC2DescribeInstanceTypes_NoFilter(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeInstanceTypes.nofilter", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceTypes)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstanceTypesInput{}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request("ec2.DescribeInstanceTypes.nofilter", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceTypesOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)
	assert.NotNil(t, output.InstanceTypes)
	assert.NotEmpty(t, output.InstanceTypes)
}

// --- handleEC2StartStoppedInstance: instance type not available ---

func TestHandleEC2StartStoppedInstance_InstanceTypeNotAvailable(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemonWithJetStream(t, privateJSNATSURL(t))

	stoppedVM := withBootVolume(&vm.VM{
		ID:           "i-start-badtype-001",
		Status:       vm.StateStopped,
		InstanceType: "z99.nonexistent",
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId:   aws.String("i-start-badtype-001"),
			InstanceType: aws.String("z99.nonexistent"),
		},
	})
	objects := objectstore.NewMemoryObjectStore()
	seedBootVolume(t, objects, daemon.config.Predastore.Bucket, testAccountID, stoppedVM.ID)
	daemon.instanceService = ec2instance.NewInstanceServiceImpl(
		daemon.config, daemon.resourceMgr.instanceTypes, daemon.natsConn,
		objects, daemon.vmMgr, daemon.resourceMgr, daemon.jsManager,
	)
	err := daemon.jsManager.WriteStoppedInstance(stoppedVM.ID, stoppedVM)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(stoppedVM.ID) })

	sub, err := daemon.natsConn.QueueSubscribe("ec2.start", "spinifex-workers", asMsgHandler(daemon.handleEC2StartStoppedInstance))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(map[string]string{"instance_id": "i-start-badtype-001"})
	reply, err := natsRequest(daemon.natsConn, "ec2.start", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, errResp["Code"])
}

// --- handleEC2CreateImage: running instance with valid root volume ---

func TestHandleEC2CreateImage_RunningInstanceReachesService(t *testing.T) {
	t.Parallel()
	daemon, store := createFullTestDaemonWithStore(t, sharedNATSURL)

	instanceID := "i-create-image-running"
	rootVolumeID := "vol-root-img-001"
	sourceImageID := "ami-source-001"

	// Seed a root volume config
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:    rootVolumeID,
		CapacityGiB: 8,
		State:       "in-use",
	})

	daemon.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		InstanceType: getTestInstanceType(t),
		AccountID:    testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String(instanceID),
			ImageId:    aws.String(sourceImageID),
			BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{
				{
					DeviceName: aws.String("/dev/sda1"),
					Ebs: &ec2.EbsInstanceBlockDevice{
						VolumeId: aws.String(rootVolumeID),
					},
				},
			},
		},
	})
	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.%s.CreateImage", instanceID),
		asMsgHandler(daemon.handleEC2CreateImage),
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String(instanceID),
		Name:       aws.String("test-image-snapshot"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.%s.CreateImage", instanceID),
		reqData,
		5*time.Second,
	)
	require.NoError(t, err)
	// The service call may fail (no real S3 backend), but we've exercised
	// the handler path up through service invocation: instance lookup,
	// state validation, root volume extraction, params construction.
	assert.NotEmpty(t, reply.Data)
}

// --- handleAttachVolume: missing volume data ---

func TestAttachVolume_MissingVolumeData(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-attach-missing-vol"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// AttachVolume with nil AttachVolumeData
	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: nil,
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "InvalidParameterValue")
}

func TestAttachVolume_InstanceNotRunning(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-attach-stopped"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: &ec2v1.AttachVolumeData{
			VolumeID: "vol-test-123",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "IncorrectInstanceState")
}

func TestAttachVolume_VolumeNotFound(t *testing.T) {
	t.Parallel()
	daemon, _ := createFullTestDaemonWithStore(t, sharedNATSURL)

	instanceID := "i-attach-vol-notfound"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: &ec2v1.AttachVolumeData{
			VolumeID: "vol-nonexistent-999",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "InvalidVolume.NotFound")
}

func TestAttachVolume_VolumeInUse(t *testing.T) {
	t.Parallel()
	daemon, store := createFullTestDaemonWithStore(t, sharedNATSURL)

	instanceID := "i-attach-vol-inuse"
	volumeID := "vol-in-use-001"

	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	// Seed a volume that is already in-use
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:    volumeID,
		CapacityGiB: 10,
		State:       "in-use",
		TenantID:    testAccountID,
	})

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			AttachVolume: true,
		},
		AttachVolumeData: &ec2v1.AttachVolumeData{
			VolumeID: volumeID,
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "VolumeInUse")
}

// --- handleEC2Events: detach volume validation ---

func TestDetachVolume_MissingVolumeData(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-detach-missing"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: nil,
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "InvalidParameterValue")
}

func TestDetachVolume_InstanceNotRunning(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-detach-stopped"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateStopped,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: &ec2v1.DetachVolumeData{
			VolumeID: "vol-test-123",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "IncorrectInstanceState")
}

func TestDetachVolume_VolumeNotAttached(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-detach-notattached"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: &ec2v1.DetachVolumeData{
			VolumeID: "vol-not-attached-999",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "IncorrectState")
}

func TestDetachVolume_BootVolumeRejected(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-detach-boot"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	instance.EBSRequests.Requests = []vm.EBSRequest{
		{Name: "vol-boot-001", Boot: true, DeviceName: "/dev/sda1"},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: &ec2v1.DetachVolumeData{
			VolumeID: "vol-boot-001",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "OperationNotPermitted")
}

func TestDetachVolume_DeviceMismatch(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	instanceID := "i-detach-devmismatch"
	instance := &vm.VM{
		ID:           instanceID,
		Status:       vm.StateRunning,
		AccountID:    testAccountID,
		InstanceType: getTestInstanceType(t),
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
	}
	instance.EBSRequests.Requests = []vm.EBSRequest{
		{Name: "vol-mismatch-001", DeviceName: "/dev/sdf"},
	}
	daemon.vmMgr.Insert(instance)

	sub, err := daemon.natsConn.Subscribe(
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		daemon.handleEC2Events,
	)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	command := ec2v1.EC2InstanceCommand{
		ID: instanceID,
		Attributes: ec2v1.EC2CommandAttributes{
			DetachVolume: true,
		},
		DetachVolumeData: &ec2v1.DetachVolumeData{
			VolumeID: "vol-mismatch-001",
			Device:   "/dev/sdg",
		},
	}
	cmdData, _ := json.Marshal(command)

	resp, err := natsRequest(daemon.natsConn,
		fmt.Sprintf("ec2.cmd.%s", instanceID),
		cmdData,
		5*time.Second,
	)
	require.NoError(t, err)
	assert.Contains(t, string(resp.Data), "InvalidParameterValue")
}

// --- handleEC2RunInstances: insufficient capacity ---

func TestHandleEC2RunInstances_InsufficientCapacity(t *testing.T) {
	t.Parallel()
	daemon, memStore := createFullTestDaemonWithStore(t, privateNATSURL(t))
	seedTestAMI(t, memStore, daemon.config.Predastore.Bucket, "ami-test")

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Request a very large instance count that can't be satisfied
	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-test"),
		InstanceType: aws.String(getTestInstanceType(t)),
		MinCount:     aws.Int64(9999),
		MaxCount:     aws.Int64(9999),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInsufficientInstanceCapacity, errResp["Code"])
}

func TestHandleEC2RunInstances_UnsupportedInstanceType(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances.badtype", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String("ami-test"),
		InstanceType: aws.String("z99.nonexistent"),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances.badtype", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceType, errResp["Code"])
}

func TestHandleEC2RunInstances_MalformedInput(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.RunInstances.bad", "spinifex-workers", asMsgHandler(daemon.handleEC2RunInstances))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := natsRequest(daemon.natsConn, "ec2.RunInstances.bad", []byte(`{not valid}`), 5*time.Second)
	require.NoError(t, err)

	// awserrors.UnmarshalJsonPayload returns ValidationError on parse failure.
	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorValidationError, errResp["Code"])
}

// --- handleEC2DescribeInstances: malformed instance ID ---

func TestHandleEC2DescribeInstances_MalformedInstanceID(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstances.malformed", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstances)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstancesInput{
		InstanceIds: []*string{aws.String("not-an-instance-id")},
	}
	reqData, _ := json.Marshal(input)
	reply, err := daemon.natsConn.Request("ec2.DescribeInstances.malformed", reqData, 5*time.Second)
	require.NoError(t, err)

	assert.Contains(t, string(reply.Data), "InvalidInstanceID.Malformed")
}

// --- handleEC2DescribeInstanceStatus round-trip ---

func TestHandleEC2DescribeInstanceStatus_RoundTrip(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	runningVM := &vm.VM{
		ID:        "i-status-001",
		Status:    vm.StateRunning,
		AccountID: testAccountID,
		Reservation: &ec2.Reservation{
			ReservationId: aws.String("r-status-001"),
			OwnerId:       aws.String(testAccountID),
		},
		Instance: &ec2.Instance{InstanceId: aws.String("i-status-001")},
	}
	daemon.vmMgr.Insert(runningVM)
	t.Cleanup(func() { daemon.vmMgr.Delete(runningVM.ID) })

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceStatus.rt", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceStatus)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(&ec2.DescribeInstanceStatusInput{})
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceStatus.rt", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstanceStatusOutput
	require.NoError(t, json.Unmarshal(reply.Data, &output))

	found := false
	for _, s := range output.InstanceStatuses {
		if s.InstanceId != nil && *s.InstanceId == "i-status-001" {
			found = true
			assert.Equal(t, "running", *s.InstanceState.Name)
			assert.Equal(t, "ok", *s.InstanceStatus.Status)
			assert.Equal(t, "ok", *s.SystemStatus.Status)
		}
	}
	assert.True(t, found, "expected running instance in DescribeInstanceStatus output")
}

func TestHandleEC2DescribeInstanceStatus_MalformedInstanceID(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemon(t, sharedNATSURL)

	sub, err := daemon.natsConn.Subscribe("ec2.DescribeInstanceStatus.malformed", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeInstanceStatus)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstanceStatusInput{InstanceIds: []*string{aws.String("not-an-id")}}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeInstanceStatus.malformed", reqData, 5*time.Second)
	require.NoError(t, err)

	assert.Contains(t, string(reply.Data), "InvalidInstanceID.Malformed")
}

// --- Terminated instance handler tests ---

func TestHandleEC2DescribeTerminatedInstances_ReturnsTerminatedInstances(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemonWithJetStream(t, privateJSNATSURL(t))

	terminatedVM := &vm.VM{
		ID:           "i-describe-term-001",
		Status:       vm.StateTerminated,
		InstanceType: getTestInstanceType(t),
		LastNode:     "node-1",
		AccountID:    testAccountID,
		Reservation: &ec2.Reservation{
			ReservationId: aws.String("r-term-001"),
			OwnerId:       aws.String("123456789012"),
		},
		Instance: &ec2.Instance{
			InstanceId:   aws.String("i-describe-term-001"),
			InstanceType: aws.String(getTestInstanceType(t)),
		},
	}
	err := daemon.jsManager.WriteTerminatedInstance(terminatedVM.ID, terminatedVM)
	require.NoError(t, err)

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeTerminatedInstances", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeTerminatedInstances)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.DescribeInstancesInput{}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeTerminatedInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstancesOutput
	err = json.Unmarshal(reply.Data, &output)
	require.NoError(t, err)

	found := false
	for _, res := range output.Reservations {
		for _, inst := range res.Instances {
			if inst.InstanceId != nil && *inst.InstanceId == "i-describe-term-001" {
				found = true
				assert.Equal(t, "terminated", *inst.State.Name)
				assert.Equal(t, int64(48), *inst.State.Code)
			}
		}
	}
	assert.True(t, found, "Should find terminated instance in DescribeTerminatedInstances output")

	_ = daemon.jsManager.DeleteTerminatedInstance(terminatedVM.ID)
}

func TestHandleEC2DescribeTerminatedInstances_WithFilter(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemonWithJetStream(t, privateJSNATSURL(t))

	for _, id := range []string{"i-tfilter-001", "i-tfilter-002"} {
		v := &vm.VM{
			ID:        id,
			Status:    vm.StateTerminated,
			LastNode:  "node-1",
			AccountID: testAccountID,
			Reservation: &ec2.Reservation{
				ReservationId: aws.String("r-tfilter"),
				OwnerId:       aws.String("123456789012"),
			},
			Instance: &ec2.Instance{
				InstanceId:   aws.String(id),
				InstanceType: aws.String(getTestInstanceType(t)),
			},
		}
		require.NoError(t, daemon.jsManager.WriteTerminatedInstance(v.ID, v))
	}

	sub, err := daemon.natsConn.QueueSubscribe("ec2.DescribeTerminatedInstances", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.DescribeTerminatedInstances)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// Filter for only one instance
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []*string{aws.String("i-tfilter-001")},
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.DescribeTerminatedInstances", reqData, 5*time.Second)
	require.NoError(t, err)

	var output ec2.DescribeInstancesOutput
	require.NoError(t, json.Unmarshal(reply.Data, &output))

	instanceCount := 0
	for _, res := range output.Reservations {
		instanceCount += len(res.Instances)
	}
	assert.Equal(t, 1, instanceCount, "Filter should return only the requested instance")

	_ = daemon.jsManager.DeleteTerminatedInstance("i-tfilter-001")
	_ = daemon.jsManager.DeleteTerminatedInstance("i-tfilter-002")
}

func TestHandleEC2TerminateStoppedInstance_WritesToTerminatedKV(t *testing.T) {
	t.Parallel()
	daemon := createFullTestDaemonWithJetStream(t, privateJSNATSURL(t))

	stoppedVM := &vm.VM{
		ID:           "i-stop-to-term-001",
		Status:       vm.StateStopped,
		InstanceType: getTestInstanceType(t),
		AccountID:    testAccountID,
	}
	require.NoError(t, daemon.jsManager.WriteStoppedInstance(stoppedVM.ID, stoppedVM))

	sub, err := daemon.natsConn.QueueSubscribe("ec2.terminate", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.instanceService.TerminateStoppedInstance)))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reqData, _ := json.Marshal(ec2instance.TerminateStoppedInstanceInput{InstanceID: stoppedVM.ID})
	reply, err := natsRequest(daemon.natsConn, "ec2.terminate", reqData, 30*time.Second)
	require.NoError(t, err)
	assert.Contains(t, string(reply.Data), "terminated")

	// Verify instance is in terminated KV
	terminatedInst, err := daemon.jsManager.LoadTerminatedInstance(stoppedVM.ID)
	require.NoError(t, err)
	require.NotNil(t, terminatedInst, "terminated instance should exist in terminated KV")
	assert.Equal(t, vm.StateTerminated, terminatedInst.Status)

	// Verify instance is removed from stopped KV
	stoppedInst, err := daemon.jsManager.LoadStoppedInstance(stoppedVM.ID)
	require.NoError(t, err)
	assert.Nil(t, stoppedInst, "instance should be removed from stopped KV")

	_ = daemon.jsManager.DeleteTerminatedInstance(stoppedVM.ID)
}

// --- Bead 5: EIP daemon handler tests ---

func TestDelegateHandlers_EIP(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	_, nc, js := testutil.StartTestJetStream(t)

	ipam, err := ec2vpc.NewExternalIPAM(t.Context(), js, []external.ExternalPoolConfig{
		{Name: "test-pool", RangeStart: "192.168.100.2", RangeEnd: "192.168.100.254", Gateway: "192.168.100.1", PrefixLen: 24},
	})
	require.NoError(t, err)

	eipSvc, err := ec2eip.NewEIPServiceImpl(t.Context(), nc, ipam, daemon.vpcService, "ap-southeast-2")
	require.NoError(t, err)
	daemon.eipService = eipSvc

	tests := []delegateHandlerCase{
		{
			name:    "AllocateAddress",
			topic:   "ec2.test.AllocateAddress",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.eipService.AllocateAddress)),
			input:   &ec2.AllocateAddressInput{},
		},
		{
			name:         "ReleaseAddress",
			topic:        "ec2.test.ReleaseAddress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.eipService.ReleaseAddress)),
			input:        &ec2.ReleaseAddressInput{AllocationId: aws.String("eipalloc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidAllocationIDNotFound,
		},
		{
			name:         "AssociateAddress",
			topic:        "ec2.test.AssociateAddress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.eipService.AssociateAddress)),
			input:        &ec2.AssociateAddressInput{AllocationId: aws.String("eipalloc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidAllocationIDNotFound,
		},
		{
			name:         "DisassociateAddress",
			topic:        "ec2.test.DisassociateAddress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.eipService.DisassociateAddress)),
			input:        &ec2.DisassociateAddressInput{AssociationId: aws.String("eipassoc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidAssociationIDNotFound,
		},
		{
			name:    "DescribeAddresses",
			topic:   "ec2.test.DescribeAddresses",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.eipService.DescribeAddresses)),
			input:   &ec2.DescribeAddressesInput{},
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- Bead 6: Security Group daemon handler tests ---

func TestDelegateHandlers_SecurityGroup(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	// Create a VPC first so SG operations have a valid target
	createVpcSub, err := daemon.natsConn.QueueSubscribe("ec2.CreateVpc", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)))
	require.NoError(t, err)
	defer createVpcSub.Unsubscribe()

	vpcInput := &ec2.CreateVpcInput{CidrBlock: aws.String("10.50.0.0/16")}
	reqData, _ := json.Marshal(vpcInput)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateVpc", reqData, 5*time.Second)
	require.NoError(t, err)

	var vpcOut ec2.CreateVpcOutput
	require.NoError(t, json.Unmarshal(reply.Data, &vpcOut))
	vpcID := *vpcOut.Vpc.VpcId

	tests := []delegateHandlerCase{
		{
			name:    "CreateSecurityGroup",
			topic:   "ec2.test.CreateSecurityGroup",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateSecurityGroup)),
			input: &ec2.CreateSecurityGroupInput{
				GroupName:   aws.String("test-sg"),
				Description: aws.String("test security group"),
				VpcId:       aws.String(vpcID),
			},
		},
		{
			name:    "DescribeSecurityGroups",
			topic:   "ec2.test.DescribeSecurityGroups",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeSecurityGroups)),
			input:   &ec2.DescribeSecurityGroupsInput{},
		},
		{
			name:         "AuthorizeSecurityGroupIngress",
			topic:        "ec2.test.AuthorizeSecurityGroupIngress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.AuthorizeSecurityGroupIngress)),
			input:        &ec2.AuthorizeSecurityGroupIngressInput{GroupId: aws.String("sg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGroupNotFound,
		},
		{
			name:         "AuthorizeSecurityGroupEgress",
			topic:        "ec2.test.AuthorizeSecurityGroupEgress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.AuthorizeSecurityGroupEgress)),
			input:        &ec2.AuthorizeSecurityGroupEgressInput{GroupId: aws.String("sg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGroupNotFound,
		},
		{
			name:         "RevokeSecurityGroupIngress",
			topic:        "ec2.test.RevokeSecurityGroupIngress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.RevokeSecurityGroupIngress)),
			input:        &ec2.RevokeSecurityGroupIngressInput{GroupId: aws.String("sg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGroupNotFound,
		},
		{
			name:         "RevokeSecurityGroupEgress",
			topic:        "ec2.test.RevokeSecurityGroupEgress",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.RevokeSecurityGroupEgress)),
			input:        &ec2.RevokeSecurityGroupEgressInput{GroupId: aws.String("sg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGroupNotFound,
		},
		{
			name:         "DeleteSecurityGroup",
			topic:        "ec2.test.DeleteSecurityGroup",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DeleteSecurityGroup)),
			input:        &ec2.DeleteSecurityGroupInput{GroupId: aws.String("sg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidGroupNotFound,
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- Bead 7: Route Table daemon handler tests ---

func TestDelegateHandlers_RouteTable(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	// Route table service needs its own JetStream for KV buckets
	_, nc, _ := testutil.StartTestJetStream(t)

	rtbSvc, err := ec2routetable.NewRouteTableServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.routeTableService = rtbSvc

	tests := []delegateHandlerCase{
		{
			name:         "CreateRouteTable",
			topic:        "ec2.test.CreateRouteTable",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.CreateRouteTable)),
			input:        &ec2.CreateRouteTableInput{VpcId: aws.String("vpc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidVpcIDNotFound,
		},
		{
			name:         "DeleteRouteTable",
			topic:        "ec2.test.DeleteRouteTable",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.DeleteRouteTable)),
			input:        &ec2.DeleteRouteTableInput{RouteTableId: aws.String("rtb-nonexistent")},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
		{
			name:    "DescribeRouteTables",
			topic:   "ec2.test.DescribeRouteTables",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.DescribeRouteTables)),
			input:   &ec2.DescribeRouteTablesInput{},
		},
		{
			name:    "CreateRoute",
			topic:   "ec2.test.CreateRoute",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.CreateRoute)),
			input: &ec2.CreateRouteInput{
				RouteTableId:         aws.String("rtb-nonexistent"),
				DestinationCidrBlock: aws.String("0.0.0.0/0"),
				GatewayId:            aws.String("igw-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
		{
			name:    "DeleteRoute",
			topic:   "ec2.test.DeleteRoute",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.DeleteRoute)),
			input: &ec2.DeleteRouteInput{
				RouteTableId:         aws.String("rtb-nonexistent"),
				DestinationCidrBlock: aws.String("0.0.0.0/0"),
			},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
		{
			name:    "ReplaceRoute",
			topic:   "ec2.test.ReplaceRoute",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.ReplaceRoute)),
			input: &ec2.ReplaceRouteInput{
				RouteTableId:         aws.String("rtb-nonexistent"),
				DestinationCidrBlock: aws.String("0.0.0.0/0"),
				GatewayId:            aws.String("igw-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
		{
			name:    "AssociateRouteTable",
			topic:   "ec2.test.AssociateRouteTable",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.AssociateRouteTable)),
			input: &ec2.AssociateRouteTableInput{
				RouteTableId: aws.String("rtb-nonexistent"),
				SubnetId:     aws.String("subnet-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
		{
			name:         "DisassociateRouteTable",
			topic:        "ec2.test.DisassociateRouteTable",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.DisassociateRouteTable)),
			input:        &ec2.DisassociateRouteTableInput{AssociationId: aws.String("rtbassoc-nonexistent")},
			expectedCode: awserrors.ErrorInvalidAssociationIDNotFound,
		},
		{
			name:    "ReplaceRouteTableAssociation",
			topic:   "ec2.test.ReplaceRouteTableAssociation",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.routeTableService.ReplaceRouteTableAssociation)),
			input: &ec2.ReplaceRouteTableAssociationInput{
				AssociationId: aws.String("rtbassoc-nonexistent"),
				RouteTableId:  aws.String("rtb-nonexistent"),
			},
			expectedCode: awserrors.ErrorInvalidRouteTableIDNotFound,
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- Bead 8: Placement Group daemon handler tests ---

func TestDelegateHandlers_PlacementGroup(t *testing.T) {
	daemon := createTestDaemon(t, sharedNATSURL)

	_, nc, _ := testutil.StartTestJetStream(t)

	pgSvc, err := ec2placementgroup.NewPlacementGroupServiceImplWithNATS(t.Context(), daemon.config, nc)
	require.NoError(t, err)
	daemon.placementGroupService = pgSvc

	tests := []delegateHandlerCase{
		{
			name:    "CreatePlacementGroup",
			topic:   "ec2.test.CreatePlacementGroup",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.CreatePlacementGroup)),
			input: &ec2.CreatePlacementGroupInput{
				GroupName: aws.String("test-pg"),
				Strategy:  aws.String("spread"),
			},
		},
		{
			name:    "DescribePlacementGroups",
			topic:   "ec2.test.DescribePlacementGroups",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.DescribePlacementGroups)),
			input:   &ec2.DescribePlacementGroupsInput{},
		},
		{
			name:         "DeletePlacementGroup",
			topic:        "ec2.test.DeletePlacementGroup",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.DeletePlacementGroup)),
			input:        &ec2.DeletePlacementGroupInput{GroupName: aws.String("pg-nonexistent")},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
		{
			name:    "ReserveSpreadNodes",
			topic:   "ec2.test.ReserveSpreadNodes",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.ReserveSpreadNodes)),
			input: &ec2placementgroup.ReserveSpreadNodesInput{
				GroupName:     "pg-nonexistent",
				EligibleNodes: []string{"node-1"},
				MinCount:      1,
				MaxCount:      1,
			},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
		{
			name:    "FinalizeSpreadInstances",
			topic:   "ec2.test.FinalizeSpreadInstances",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.FinalizeSpreadInstances)),
			input: &ec2placementgroup.FinalizeSpreadInstancesInput{
				GroupName:     "pg-nonexistent",
				NodeInstances: map[string][]string{"node-1": {"i-123"}},
			},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
		{
			name:    "ReleaseSpreadNodes",
			topic:   "ec2.test.ReleaseSpreadNodes",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.ReleaseSpreadNodes)),
			input: &ec2placementgroup.ReleaseSpreadNodesInput{
				GroupName: "pg-nonexistent",
				Nodes:     []string{"node-1"},
			},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
		{
			name:    "RemoveInstanceFromPlacementGroup",
			topic:   "ec2.test.RemoveInstanceFromPlacementGroup",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.RemoveInstance)),
			input: &ec2placementgroup.RemoveInstanceInput{
				GroupName:  "pg-nonexistent",
				NodeName:   "node-1",
				InstanceID: "i-123",
			},
			// RemoveInstance is best-effort: removing a nonexistent instance
			// is a silent no-op that legitimately returns `{}`.
			allowEmpty: true,
		},
		{
			name:    "ReserveClusterNode",
			topic:   "ec2.test.ReserveClusterNode",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.ReserveClusterNode)),
			input: &ec2placementgroup.ReserveClusterNodeInput{
				GroupName:     "pg-nonexistent",
				EligibleNodes: []string{"node-1"},
			},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
		{
			name:    "FinalizeClusterInstances",
			topic:   "ec2.test.FinalizeClusterInstances",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.placementGroupService.FinalizeClusterInstances)),
			input: &ec2placementgroup.FinalizeClusterInstancesInput{
				GroupName:     "pg-nonexistent",
				NodeInstances: map[string][]string{"node-1": {"i-123"}},
			},
			expectedCode: awserrors.ErrorInvalidPlacementGroupUnknown,
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- Bead 9: VPC attribute daemon handler tests (untested handlers) ---

func TestDelegateHandlers_VPCAttributes(t *testing.T) {
	t.Parallel()
	daemon := createVPCTestDaemon(t)

	// Create a VPC first
	createVpcSub, err := daemon.natsConn.QueueSubscribe("ec2.CreateVpc", "spinifex-workers", asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.CreateVpc)))
	require.NoError(t, err)
	defer createVpcSub.Unsubscribe()

	vpcInput := &ec2.CreateVpcInput{CidrBlock: aws.String("10.60.0.0/16")}
	reqData, _ := json.Marshal(vpcInput)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateVpc", reqData, 5*time.Second)
	require.NoError(t, err)

	var vpcOut ec2.CreateVpcOutput
	require.NoError(t, json.Unmarshal(reply.Data, &vpcOut))
	vpcID := *vpcOut.Vpc.VpcId

	tests := []delegateHandlerCase{
		{
			name:         "ModifySubnetAttribute",
			topic:        "ec2.test.ModifySubnetAttribute",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.ModifySubnetAttribute)),
			input:        &ec2.ModifySubnetAttributeInput{SubnetId: aws.String("subnet-nonexistent")},
			expectedCode: awserrors.ErrorInvalidSubnetIDNotFound,
		},
		{
			// ModifyVpcAttribute requires exactly one of EnableDnsSupport /
			// EnableDnsHostnames; asserting on InvalidParameterValue pins
			// the validation contract.
			name:         "ModifyVpcAttribute",
			topic:        "ec2.test.ModifyVpcAttribute",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.ModifyVpcAttribute)),
			input:        &ec2.ModifyVpcAttributeInput{VpcId: aws.String(vpcID)},
			expectedCode: awserrors.ErrorInvalidParameterValue,
		},
		{
			name:    "DescribeVpcAttribute",
			topic:   "ec2.test.DescribeVpcAttribute",
			handler: asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.DescribeVpcAttribute)),
			input: &ec2.DescribeVpcAttributeInput{
				VpcId:     aws.String(vpcID),
				Attribute: aws.String("enableDnsSupport"),
			},
		},
		{
			// ModifyNetworkInterfaceAttribute with no attribute set fails the
			// "exactly one attribute" guard before the ENI lookup runs.
			name:         "ModifyNetworkInterfaceAttribute",
			topic:        "ec2.test.ModifyNetworkInterfaceAttribute",
			handler:      asMsgHandler(handleNATSRequest(daemon.node, daemon.vpcService.ModifyNetworkInterfaceAttribute)),
			input:        &ec2.ModifyNetworkInterfaceAttributeInput{NetworkInterfaceId: aws.String("eni-nonexistent")},
			expectedCode: awserrors.ErrorInvalidParameterValue,
		},
	}

	runDelegateHandlerCases(t, daemon.natsConn, tests)
}

// --- respondWithJSON tests ---

// captureSlogForTest redirects the default slog logger to a buffer for the
// duration of the test and restores it via t.Cleanup.
func captureSlogForTest(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestRespondWithJSON_MarshalSuccess(t *testing.T) {
	t.Parallel()
	nc, err := nats.Connect(sharedNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	want := testOutput{Greeting: "hello world"}

	sub, err := nc.Subscribe("test.respond.ok", func(msg *nats.Msg) {
		respondWithJSON("node-a", msg, want)
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := nc.Request("test.respond.ok", nil, 5*time.Second)
	require.NoError(t, err)

	var got testOutput
	require.NoError(t, json.Unmarshal(reply.Data, &got))
	assert.Equal(t, want, got)
	assert.Equal(t, "node-a", reply.Header.Get(natsmsg.NodeIDHeader))
}

func TestRespondWithJSON_MarshalFailureReturnsServerInternal(t *testing.T) {
	nc, err := nats.Connect(sharedNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	buf := captureSlogForTest(t)

	sub, err := nc.Subscribe("test.respond.marshalfail", func(msg *nats.Msg) {
		// Channels are not marshalable by encoding/json, forcing the
		// marshal-failure branch.
		respondWithJSON("node-a", msg, make(chan int))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	reply, err := nc.Request("test.respond.marshalfail", nil, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	require.NoError(t, json.Unmarshal(reply.Data, &errResp))
	assert.Equal(t, awserrors.ErrorServerInternal, errResp["Code"])
	assert.Contains(t, buf.String(), "Failed to marshal response")
}

func TestRespondWithJSON_RespondFailureLogs(t *testing.T) {
	buf := captureSlogForTest(t)

	// A bare *nats.Msg has no Sub binding; Respond returns ErrMsgNotBound
	// after a successful marshal, exercising the secondary log-only branch.
	msg := &nats.Msg{Subject: "test.respond.unbound"}

	assert.NotPanics(t, func() {
		respondWithJSON("node-a", msg, testOutput{Greeting: "ignored"})
	})

	logged := buf.String()
	assert.Contains(t, logged, "Failed to respond to NATS request")
	assert.NotContains(t, logged, "Failed to marshal response")
}

func TestVMHealthLabel(t *testing.T) {
	tests := []struct {
		name   string
		status vm.InstanceState
		health vm.InstanceHealthState
		want   string
	}{
		{"stopped", vm.StateStopped, vm.InstanceHealthState{}, "-"},
		{"running clean", vm.StateRunning, vm.InstanceHealthState{}, "ok"},
		{"running after crash", vm.StateRunning, vm.InstanceHealthState{CrashCount: 2}, "recovering"},
		{"qmp impaired", vm.StateRunning, vm.InstanceHealthState{QMPConsecutiveFailures: vm.QMPMaxConsecutiveFailures}, "impaired"},
		{"qmp impaired wins over crash", vm.StateRunning, vm.InstanceHealthState{CrashCount: 5, QMPConsecutiveFailures: vm.QMPMaxConsecutiveFailures}, "impaired"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &vm.VM{ID: "i-x", Status: tc.status, Health: tc.health}
			assert.Equal(t, tc.want, vmHealthLabel(v))
		})
	}
}

// --- handleEC2CreateImage stopped-instance KV fallback tests ---

func TestHandleEC2CreateImage_StoppedInstanceFoundInKV(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	stoppedVM := &vm.VM{
		ID:        "i-stopped-kv001",
		Status:    vm.StateStopped,
		AccountID: testAccountID,
		Instance: &ec2.Instance{
			InstanceId: aws.String("i-stopped-kv001"),
			ImageId:    aws.String("ami-source-stopped"),
			BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{
				{
					Ebs: &ec2.EbsInstanceBlockDevice{
						VolumeId: aws.String("vol-stopped001"),
					},
				},
			},
		},
	}
	err := daemon.jsManager.WriteStoppedInstance(stoppedVM.ID, stoppedVM)
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.jsManager.DeleteStoppedInstance(stoppedVM.ID) })

	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String("i-stopped-kv001"),
		Name:       aws.String("test-stopped-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	// Handler found the stopped instance in KV and proceeded past the lookup —
	// any error code other than InvalidInstanceIDNotFound is acceptable.
	assert.NotEqual(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"],
		"stopped instance found in KV must not return InvalidInstanceIDNotFound")
}

func TestHandleEC2CreateImage_StoppedInstanceNotInKV(t *testing.T) {
	t.Parallel()
	natsURL := privateJSNATSURL(t)

	daemon := createFullTestDaemonWithJetStream(t, natsURL)

	sub, err := daemon.natsConn.Subscribe("ec2.CreateImage", asMsgHandler(daemon.handleEC2CreateImage))
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.CreateImageInput{
		InstanceId: aws.String("i-nowhere-to-be-found"),
		Name:       aws.String("test-missing-image"),
	}
	reqData, _ := json.Marshal(input)
	reply, err := natsRequest(daemon.natsConn, "ec2.CreateImage", reqData, 5*time.Second)
	require.NoError(t, err)

	var errResp map[string]any
	err = json.Unmarshal(reply.Data, &errResp)
	require.NoError(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, errResp["Code"])
}

func TestHandleNATSRequestWithPrincipal(t *testing.T) {
	nc, err := nats.Connect(sharedNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	const principal = "arn:aws:iam::000000000001:user/alice"
	fn := func(_ context.Context, in *testInput, accountID, principalARN string) (*testOutput, error) {
		if in.Name == "fail" {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		return &testOutput{Greeting: in.Name + "@" + accountID + "/" + principalARN}, nil
	}
	sub, err := nc.Subscribe("test.principal", asMsgHandler(handleNATSRequestWithPrincipal("test-node", fn)))
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	request := func(body string) *nats.Msg {
		msg := nats.NewMsg("test.principal")
		msg.Data = []byte(body)
		msg.Header.Set(natsmsg.AccountIDHeader, testAccountID)
		msg.Header.Set(natsmsg.PrincipalARNHeader, principal)
		reply, err := nc.RequestMsg(msg, 5*time.Second)
		require.NoError(t, err)
		return reply
	}

	t.Run("caller identity reaches the service", func(t *testing.T) {
		var out testOutput
		require.NoError(t, json.Unmarshal(request(`{"name":"bob"}`).Data, &out))
		assert.Equal(t, "bob@"+testAccountID+"/"+principal, out.Greeting)
	})

	t.Run("service error", func(t *testing.T) {
		assert.Equal(t, awserrors.ErrorInvalidParameterValue, decodeError(t, request(`{"name":"fail"}`).Data)["Code"])
	})

	t.Run("malformed payload", func(t *testing.T) {
		assert.Equal(t, awserrors.ErrorValidationError, decodeError(t, request(`{`).Data)["Code"])
	})
}

func TestHandleEC2Events_CommandValidation(t *testing.T) {
	d := createTestDaemon(t, sharedNATSURL)
	instanceID := "i-p1-cmd-validate"
	d.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		AccountID:    testAccountID,
	})

	cases := []struct {
		name  string
		attrs ec2v1.EC2CommandAttributes
		want  string
	}{
		{"attach ENI without data", ec2v1.EC2CommandAttributes{AttachENI: true}, awserrors.ErrorInvalidParameterValue},
		{"detach ENI without data", ec2v1.EC2CommandAttributes{DetachENI: true}, awserrors.ErrorInvalidParameterValue},
		{"associate profile without data", ec2v1.EC2CommandAttributes{AssociateIamInstanceProfile: true}, awserrors.ErrorMissingParameter},
		{"no command set", ec2v1.EC2CommandAttributes{}, awserrors.ErrorServerInternal},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(ec2v1.EC2InstanceCommand{ID: instanceID, Attributes: tc.attrs})
			require.NoError(t, err)
			subject := fmt.Sprintf("ec2.cmd.p1-validate-%d", i)
			reply := requestHandler(t, d.natsConn, subject, d.handleEC2Events, testAccountID, body)
			assert.Equal(t, tc.want, decodeError(t, reply.Data)["Code"])
		})
	}

	var status vm.InstanceState
	d.vmMgr.UpdateState(instanceID, func(v *vm.VM) { status = v.Status })
	assert.Equal(t, vm.StateRunning, status, "rejected commands must leave the instance alone")
}

// Starting a running instance succeeds without touching it, and the reply says
// it was already running so the gateway can report running to running.
func TestDispatchEC2Command_StartRunningInstance(t *testing.T) {
	d := createTestDaemon(t, sharedNATSURL)
	instanceID := "i-p1-start-running"
	d.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		AccountID:    testAccountID,
	})

	body, err := json.Marshal(ec2v1.EC2InstanceCommand{ID: instanceID, Attributes: ec2v1.EC2CommandAttributes{StartInstance: true}})
	require.NoError(t, err)
	reply := requestHandler(t, d.natsConn, "ec2.cmd.p1-start-running", d.handleEC2Events, testAccountID, body)

	var out struct {
		PreviousStatus string `json:"previousStatus"`
	}
	require.NoError(t, json.Unmarshal(reply.Data, &out))
	assert.Equal(t, "running", out.PreviousStatus)
	var status vm.InstanceState
	d.vmMgr.UpdateState(instanceID, func(v *vm.VM) { status = v.Status })
	assert.Equal(t, vm.StateRunning, status)
}

// Stopping an instance a fence stopped succeeds without touching it, and the
// reply says it was already stopped so the gateway can report stopped to stopped.
func TestDispatchEC2Command_StopFencedInstance(t *testing.T) {
	d := createTestDaemon(t, sharedNATSURL)
	instanceID := "i-p1-stop-fenced"
	d.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateError,
		DesiredState: vm.DesiredRunning,
		Instance:     &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String("Server.VolumeFenced")}},
		AccountID:    testAccountID,
	})

	body, err := json.Marshal(ec2v1.EC2InstanceCommand{ID: instanceID, Attributes: ec2v1.EC2CommandAttributes{StopInstance: true}})
	require.NoError(t, err)
	reply := requestHandler(t, d.natsConn, "ec2.cmd.p1-stop-fenced", d.handleEC2Events, testAccountID, body)

	var out struct {
		Status         string `json:"status"`
		PreviousStatus string `json:"previousStatus"`
	}
	require.NoError(t, json.Unmarshal(reply.Data, &out), string(reply.Data))
	assert.Equal(t, "stopped", out.PreviousStatus, string(reply.Data))
	assert.Equal(t, "stopped", out.Status)
	var status vm.InstanceState
	d.vmMgr.UpdateState(instanceID, func(v *vm.VM) { status = v.Status })
	assert.Equal(t, vm.StateError, status)
}

// A requester that has gone away cannot be answered, but the admitted reboot
// still counts as a success rather than an error.
func TestDispatchEC2Command_RebootWithoutReplySubject(t *testing.T) {
	t.Parallel()
	d := createTestDaemon(t, sharedNATSURL)
	instanceID := "i-p1-reboot-noreply"
	d.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: getTestInstanceType(t),
		Status:       vm.StateRunning,
		Instance:     &ec2.Instance{},
		QMPClient:    &qmp.QMPClient{},
		AccountID:    testAccountID,
	})
	t.Cleanup(d.vmMgr.WaitForBackgroundWork)

	body, err := json.Marshal(ec2v1.EC2InstanceCommand{
		ID:         instanceID,
		Attributes: ec2v1.EC2CommandAttributes{RebootInstance: true},
	})
	require.NoError(t, err)
	msg := nats.NewMsg("ec2.cmd." + instanceID)
	msg.Data = body
	msg.Header.Set(natsmsg.AccountIDHeader, testAccountID)

	name, outcome := d.dispatchEC2Command(msg)
	assert.Equal(t, "RebootInstance", name)
	assert.Equal(t, outcomeSuccess, outcome)
}

func TestIsOVNDBQuorumMember_NoClusterConfig(t *testing.T) {
	t.Parallel()
	assert.False(t, (&Daemon{node: "node-1"}).isOVNDBQuorumMember())
}

func TestQueryNATSRole_NoNATSService(t *testing.T) {
	t.Parallel()
	d := &Daemon{config: &config.Config{Services: []string{"daemon"}}}
	assert.Empty(t, d.queryNATSRole(), "a node without NATS has no JetStream role to probe")
}
