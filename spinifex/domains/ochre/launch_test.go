package ochre

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bundleLaunchInput mirrors the real ochre-demo-bundle: one vLLM generative
// member plus two TEI members sharing the VM, standing in for what
// Service.runLaunch actually builds from LookupCoServeGroup.
func bundleLaunchInput() LaunchInput {
	return LaunchInput{
		GroupID:            "ochre-demo-bundle",
		InstanceType:       "g5.xlarge",
		AcknowledgeWeights: acceptWeights,
		WeightsParent:      "test-parent",
		Members: []LaunchMemberInput{
			{ModelID: "nomic-embed-text-v1.5", Family: FamilyTEI, Engine: engineTEI},
			{ModelID: testModelID, Family: FamilyMeta, Engine: engineVLLM, EngineArgs: []string{"--dtype=bfloat16", "--gpu-memory-utilization=0.45"}},
			{ModelID: "bge-reranker-v2-m3", Family: FamilyTEI, Engine: engineTEI},
		},
	}
}

// perModelWeightsResolver resolves only the model IDs in ok, standing in for
// a bundle where one member has no staged weights.
type perModelWeightsResolver struct {
	ok map[string]bool
}

func (r perModelWeightsResolver) Resolve(_ context.Context, modelID string) (string, bool, error) {
	if !r.ok[modelID] {
		return "", false, nil
	}
	return "snap-" + modelID, true, nil
}

func TestLaunchServingVM_WiresLaunchInput(t *testing.T) {
	h := newLaunchHarness()

	out, err := LaunchServingVM(t.Context(), h.deps(), testLaunchInput())
	require.NoError(t, err)
	require.NotNil(t, out)

	in := h.launcher.lastInput()
	require.NotNil(t, in)
	assert.Equal(t, tags.ManagedByBedrock, in.ManagedBy)
	assert.Equal(t, "ami-vllm-serving", in.ImageID)
	assert.Equal(t, "g5.xlarge", in.InstanceType)
	assert.NotEmpty(t, in.ENIID)
	assert.NotEmpty(t, in.ENIIP)
	assert.Contains(t, in.UserData, "BEDROCK_MODEL_ID="+testModelID)
	assert.Contains(t, in.UserData, "BEDROCK_ARGS=--dtype=bfloat16")

	assert.Equal(t, out.ENIID, in.ENIID)
	assert.Equal(t, out.PrivateIP, in.ENIIP)
	require.Contains(t, out.Members, testModelID)
	assert.Equal(t, "http://"+out.PrivateIP+":8000", out.MemberBaseURLs()[testModelID])
	assert.NotEmpty(t, out.Members[testModelID].WeightsVolumeID)
	assert.Equal(t, testModelID, out.PrimaryModelID)
	assert.NotEmpty(t, out.InstanceID)
}

func TestLaunchServingVM_ClonesWeightsSnapshotIntoAVolume(t *testing.T) {
	h := newLaunchHarness()
	h.weights = fakeWeightsResolver{snapshotID: "snap-abc123", resolvable: true}

	out, err := LaunchServingVM(t.Context(), h.deps(), testLaunchInput())
	require.NoError(t, err)

	require.Len(t, h.volumes.created, 1)
	assert.Equal(t, "snap-abc123", aws.StringValue(h.volumes.created[0].SnapshotId))
	assert.NotContains(t, h.volumes.deleted, out.Members[testModelID].WeightsVolumeID, "must not have been rolled back on success")
}

func TestLaunchServingVM_NoWeightsStaged(t *testing.T) {
	h := newLaunchHarness()
	h.weights = fakeWeightsResolver{resolvable: false}

	_, err := LaunchServingVM(t.Context(), h.deps(), testLaunchInput())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoWeightsStaged)
	assert.Empty(t, h.launcher.launches(), "no VM may be launched without staged weights")
}

func TestLaunchServingVM_RejectsIncompleteInput(t *testing.T) {
	for name, mutate := range map[string]func(*LaunchInput){
		"no group id":      func(in *LaunchInput) { in.GroupID = "" },
		"no instance type": func(in *LaunchInput) { in.InstanceType = "" },
		"no members":       func(in *LaunchInput) { in.Members = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newLaunchHarness()
			in := testLaunchInput()
			mutate(&in)

			_, err := LaunchServingVM(t.Context(), h.deps(), in)
			require.Error(t, err)
			assert.Zero(t, h.vpc.nextID, "must fail before touching any provisioner")
		})
	}
}

// A marked refusal releases the weights volume but keeps the confirmed serving
// ENI, which it returns alone with the pending-fence error.
func TestLaunchServingVM_MarkedRefusalKeepsServingENI(t *testing.T) {
	h := newLaunchHarness()
	h.launcher.failLaunch = systeminstance.NotLaunched(errors.New("no capacity"))

	out, err := LaunchServingVM(t.Context(), h.deps(), testLaunchInput())
	require.ErrorIs(t, err, systeminstance.ErrSystemInstanceNotLaunched)
	require.ErrorIs(t, err, errENIFencePending)
	require.NotNil(t, out)
	assert.Equal(t, LaunchOutput{ENIID: "eni-2", PrivateIP: "10.244.1.3"}, *out)
	assert.Empty(t, h.vpc.detached)
	assert.Empty(t, h.vpc.deleted)
	assert.Len(t, h.volumes.deleted, 1)
}

// An unmarked launcher error leaves the outcome unknown: nothing is removed
// and the known inventory is returned.
func TestLaunchServingVM_UnmarkedLaunchErrorRetainsInventory(t *testing.T) {
	h := newLaunchHarness()
	h.launcher.failLaunch = errors.New("did not reach running state")

	out, err := LaunchServingVM(t.Context(), h.deps(), bundleLaunchInput())
	require.ErrorContains(t, err, "did not reach running state")
	require.NotNil(t, out)
	assert.Empty(t, out.InstanceID)
	assert.Equal(t, "eni-2", out.ENIID)
	assert.Len(t, out.Members, 3)
	assert.Empty(t, h.vpc.deleted)
	assert.Empty(t, h.volumes.deleted)
}

// Stage sees the inventory before the launcher is called, and its error stops
// the launch before dispatch.
func TestLaunchServingVM_StageRunsBeforeDispatch(t *testing.T) {
	h := newLaunchHarness()
	in := bundleLaunchInput()
	var staged LaunchOutput
	var launchesAtStage int32
	in.Stage = func(_ context.Context, known *LaunchOutput) error {
		staged = *known
		launchesAtStage = h.launcher.launchCount.Load()
		return nil
	}

	_, err := LaunchServingVM(t.Context(), h.deps(), in)
	require.NoError(t, err)
	assert.Zero(t, launchesAtStage, "staging comes before dispatch")
	assert.Equal(t, "eni-2", staged.ENIID)
	assert.Empty(t, staged.InstanceID)
	assert.Len(t, staged.Members, 3)
}

func TestLaunchServingVM_StageErrorPreventsDispatch(t *testing.T) {
	h := newLaunchHarness()
	in := bundleLaunchInput()
	in.Stage = func(context.Context, *LaunchOutput) error {
		return fmt.Errorf("revision conflict: %w", kvstore.ErrConflict)
	}

	out, err := LaunchServingVM(t.Context(), h.deps(), in)
	require.ErrorContains(t, err, "revision conflict")
	require.ErrorIs(t, err, errENIFencePending)
	require.NotNil(t, out)
	assert.Equal(t, "eni-2", out.ENIID)
	assert.Empty(t, out.Members, "released volumes are not returned")
	assert.Zero(t, h.launcher.launchCount.Load())
	assert.Empty(t, h.vpc.deleted, "the serving ENI is kept")
	assert.Len(t, h.volumes.deleted, 3, "undispatched volumes are released")
}

// A Stage error other than a refused revision may have written the inventory,
// so the weights volumes it names are kept and returned, never undone.
func TestLaunchServingVM_UnknownStageOutcomeKeepsWeights(t *testing.T) {
	h := newLaunchHarness()
	in := bundleLaunchInput()
	in.Stage = func(context.Context, *LaunchOutput) error { return errors.New("kv write timed out") }

	out, err := LaunchServingVM(t.Context(), h.deps(), in)
	require.ErrorContains(t, err, "kv write timed out")
	require.ErrorIs(t, err, errStageUncertain)
	require.NotNil(t, out)
	assert.Equal(t, "eni-2", out.ENIID)
	assert.Len(t, out.Members, 3, "the possibly staged volumes are returned")
	assert.Zero(t, h.launcher.launchCount.Load())
	assert.Empty(t, h.vpc.deleted, "the serving ENI is kept")
	assert.Empty(t, h.volumes.deleted, "possibly staged volumes are kept")
}

// A marked refusal whose undo fails returns the inventory it could not release.
func TestLaunchServingVM_DefiniteRefusalWithFailedRollbackReturnsInventory(t *testing.T) {
	h := newLaunchHarness()
	h.launcher.failLaunch = systeminstance.NotLaunched(errors.New("no capacity"))
	deps := h.deps()
	deps.Volume = &failingVolumeDeletes{fakeVolume: h.volumes}

	out, err := LaunchServingVM(t.Context(), deps, bundleLaunchInput())
	require.ErrorContains(t, err, "rollback incomplete")
	require.ErrorIs(t, err, systeminstance.ErrSystemInstanceNotLaunched)
	require.NotNil(t, out)
	assert.Empty(t, out.InstanceID)
	assert.Equal(t, "eni-2", out.ENIID)
	assert.Len(t, out.Members, 3)
}

// nthFailAttacher attaches until its failOn'th call, which fails.
type nthFailAttacher struct {
	mu       sync.Mutex
	failOn   int
	calls    int
	attached []string
}

func (a *nthFailAttacher) AttachVolume(_ context.Context, _, _, volumeID, device string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.calls == a.failOn {
		return "", errors.New("no free hot-plug port")
	}
	a.attached = append(a.attached, volumeID)
	return device, nil
}

// A VM the launcher reported running has run, so a later attachment failure
// keeps it, its ENI and every weights volume, attached or not yet attached.
func TestLaunchServingVM_AttachFailureAfterStartRetainsVMAndVolumes(t *testing.T) {
	h := newLaunchHarness()
	attacher := &nthFailAttacher{failOn: 2}
	deps := h.deps()
	deps.Attacher = attacher

	out, err := LaunchServingVM(t.Context(), deps, bundleLaunchInput())
	require.ErrorContains(t, err, "no free hot-plug port")
	require.NotNil(t, out, "a started VM is reported with its known resources")
	assert.Equal(t, "i-1", out.InstanceID)
	assert.Equal(t, "eni-2", out.ENIID)
	var volumes []string
	for _, m := range out.Members {
		volumes = append(volumes, m.WeightsVolumeID)
	}
	assert.ElementsMatch(t, []string{"vol-1", "vol-2", "vol-3"}, volumes, "unattached volumes are reported too")

	require.Len(t, attacher.attached, 1, "the first member attached before the failure")
	assert.Empty(t, h.launcher.terminations(), "a started VM must not be terminated")
	assert.Empty(t, h.vpc.detached)
	assert.Empty(t, h.vpc.deleted, "its ENI must be kept")
	assert.Empty(t, h.volumes.deleted, "every weights volume must be kept")
}

// TestLaunchServingVM_BundleAssignsDeterministicPortsAndDistinctDevices covers
// the multi-service launch: the vLLM member always lands on the well-known
// port and every TEI member on a distinct port from it, each with its own
// weights volume on its own device, and the userData enumerates all three.
func TestLaunchServingVM_BundleAssignsDeterministicPortsAndDistinctDevices(t *testing.T) {
	h := newLaunchHarness()

	out, err := LaunchServingVM(t.Context(), h.deps(), bundleLaunchInput())
	require.NoError(t, err)

	require.Len(t, out.Members, 3)
	assert.Equal(t, vllmServePort, out.Members[testModelID].Port, "the vLLM member must take the well-known port")
	assert.Equal(t, engineVLLM, out.Members[testModelID].Engine)
	assert.Equal(t, engineTEI, out.Members["nomic-embed-text-v1.5"].Engine)
	assert.Equal(t, engineTEI, out.Members["bge-reranker-v2-m3"].Engine)
	assert.Equal(t, testModelID, out.PrimaryModelID)

	teiPorts := map[int]bool{}
	for _, modelID := range []string{"nomic-embed-text-v1.5", "bge-reranker-v2-m3"} {
		port := out.Members[modelID].Port
		assert.NotEqual(t, vllmServePort, port, "%s must not collide with the vLLM port", modelID)
		assert.False(t, teiPorts[port], "%s must not collide with another TEI member's port", modelID)
		teiPorts[port] = true
	}

	require.Len(t, h.volumes.created, 3, "every member clones its own weights volume")
	volumeIDs := map[string]bool{}
	for _, m := range out.Members {
		require.NotEmpty(t, m.WeightsVolumeID)
		assert.False(t, volumeIDs[m.WeightsVolumeID], "every member must get a distinct weights volume")
		volumeIDs[m.WeightsVolumeID] = true
	}

	in := h.launcher.lastInput()
	require.NotNil(t, in)
	for _, modelID := range []string{testModelID, "nomic-embed-text-v1.5", "bge-reranker-v2-m3"} {
		assert.Contains(t, in.UserData, "BEDROCK_MODEL_ID="+modelID)
	}
	assert.Contains(t, in.UserData, "BEDROCK_ENGINE=vllm")
	assert.Contains(t, in.UserData, "BEDROCK_ENGINE=tei")

	// Each member's readiness target must probe the route its own engine
	// actually serves: vLLM on /v1/models, every TEI member on /health.
	targets := out.MemberReadinessTargets()
	require.Contains(t, targets, testModelID)
	assert.Equal(t, "/v1/models", targets[testModelID].Path)
	for _, modelID := range []string{"nomic-embed-text-v1.5", "bge-reranker-v2-m3"} {
		require.Contains(t, targets, modelID)
		assert.Equal(t, "/health", targets[modelID].Path)
	}
}

// TestLaunchServingVM_BundlePartialWeightsRefusesWholeLaunch guards a bundle
// that cannot serve one of its members: the launch must refuse before
// creating anything rather than boot a VM that can only ever serve some of
// its models.
func TestLaunchServingVM_BundlePartialWeightsRefusesWholeLaunch(t *testing.T) {
	h := newLaunchHarness()
	h.weights = perModelWeightsResolver{ok: map[string]bool{testModelID: true, "bge-reranker-v2-m3": true}}

	_, err := LaunchServingVM(t.Context(), h.deps(), bundleLaunchInput())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoWeightsStaged)
	assert.Empty(t, h.launcher.launches(), "no VM may be launched with any member unstaged")
	assert.Empty(t, h.volumes.created, "no weights volume may be cloned for a launch that will be refused")
}

func TestTerminateServingVM_TerminatesDetachesAndDeletes(t *testing.T) {
	h := newLaunchHarness()
	rec := EndpointRecord{
		InstanceID: "i-42",
		ENIID:      "eni-42",
		Members: map[string]MemberEndpoint{
			testModelID: {Port: 8000, WeightsVolumeID: "vol-42"},
		},
	}
	err := TerminateServingVM(t.Context(), h.deps(), rec)
	require.NoError(t, err)

	assert.Equal(t, []string{"i-42"}, h.launcher.terminated)
	assert.Contains(t, h.vpc.detached, "eni-42")
	assert.Contains(t, h.vpc.deleted, "eni-42")
	assert.Contains(t, h.volumes.deleted, "vol-42")
}

func TestTerminateServingVM_EmptyRecordIsANoop(t *testing.T) {
	h := newLaunchHarness()
	err := TerminateServingVM(t.Context(), h.deps(), EndpointRecord{})
	require.NoError(t, err)
	assert.Empty(t, h.launcher.terminated)
	assert.Empty(t, h.vpc.deleted)
	assert.Empty(t, h.volumes.deleted)
}

func TestTerminateServingVM_RefusedTerminateLeavesEverything(t *testing.T) {
	for _, sentinel := range []error{systeminstance.ErrSystemInstanceOwnershipUnknown, systeminstance.ErrSystemInstanceNotSystem} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			h := newLaunchHarness()
			h.launcher.terminateErr = fmt.Errorf("%w: i-42", sentinel)
			rec := EndpointRecord{
				InstanceID: "i-42",
				ENIID:      "eni-42",
				Members:    map[string]MemberEndpoint{testModelID: {Port: 8000, WeightsVolumeID: "vol-42"}},
			}

			err := TerminateServingVM(t.Context(), h.deps(), rec)
			require.ErrorIs(t, err, sentinel)
			assert.Empty(t, h.vpc.deleted)
			assert.Empty(t, h.volumes.deleted)
		})
	}
}

func TestLaunchServingVM_RollbackKeepsResourcesWhenTerminateRefused(t *testing.T) {
	for _, sentinel := range []error{systeminstance.ErrSystemInstanceOwnershipUnknown, systeminstance.ErrSystemInstanceNotSystem} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			h := newLaunchHarness()
			h.attacher = &fakeAttacher{failErr: errors.New("no free hot-plug port")}
			h.launcher.terminateErr = fmt.Errorf("%w: vm", sentinel)

			_, err := LaunchServingVM(t.Context(), h.deps(), testLaunchInput())
			require.Error(t, err)
			assert.Empty(t, h.vpc.deleted, "the VM may still be running; its ENI must be left alone")
			assert.Empty(t, h.volumes.deleted)
		})
	}
}

func TestLaunchServingVM_BootsTheEnginesImage(t *testing.T) {
	for engine, role := range map[Engine]string{engineVLLM: "vllm-serving", engineSGLang: "sglang-serving"} {
		t.Run(string(engine), func(t *testing.T) {
			images := &stubImageDescriber{images: []*ec2.Image{image("ami-serving", "2026-01-01T00:00:00.000Z")}}
			h := newLaunchHarness()
			deps := h.deps()
			deps.Image = images
			in := testLaunchInput()
			in.Members[0].Engine = engine

			_, err := LaunchServingVM(t.Context(), deps, in)
			require.NoError(t, err)
			assert.Contains(t, images.input.Filters, &ec2.Filter{
				Name: aws.String("tag:" + servingAMIRoleTag), Values: aws.StringSlice([]string{role}),
			})
			assert.Equal(t, "ami-serving", h.launcher.lastInput().ImageID)
			assert.Contains(t, h.launcher.lastInput().UserData, "BEDROCK_ENGINE="+string(engine))
		})
	}
}

func TestLaunchServingVM_RefusesEnginesFromDifferentImages(t *testing.T) {
	h := newLaunchHarness()
	in := bundleLaunchInput()
	in.Members[1].Engine = engineSGLang

	_, err := LaunchServingVM(t.Context(), h.deps(), in)
	require.ErrorContains(t, err, "no single serving AMI")
	assert.Nil(t, h.launcher.lastInput())
}
