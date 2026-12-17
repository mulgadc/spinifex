package accountlifecycle

//test:in-package — the cluster wiring's reaper set is unexported, and the
// check is that no registered reaper reaches the Ochre endpoint service.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ochreResponder answers the endpoint list with one READY pinned endpoint
// keyed to the account and records every delete request it receives.
type ochreResponder struct {
	mu      sync.Mutex
	deletes []string
}

func (o *ochreResponder) serve(t *testing.T, nc *nats.Conn, record ochre.EndpointRecord) {
	t.Helper()
	list, err := nc.Subscribe(ochre.SubjectListEndpoints, func(msg *nats.Msg) {
		data, _ := json.Marshal(ochre.ListEndpointsOutput{Endpoints: []ochre.EndpointRecord{record}})
		_ = msg.Respond(data)
	})
	require.NoError(t, err)
	del, err := nc.Subscribe(ochre.SubjectDeleteEndpoint, func(msg *nats.Msg) {
		o.mu.Lock()
		o.deletes = append(o.deletes, string(msg.Data))
		o.mu.Unlock()
		_ = msg.Respond([]byte(`{}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = list.Unsubscribe(); _ = del.Unsubscribe() })
	require.NoError(t, nc.Flush())
}

func (o *ochreResponder) deleted() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.deletes...)
}

// Model endpoints are platform-owned under Q-327, including a pinned endpoint
// keyed to an account: the account key scopes the serving record, and the VM,
// ENI and weights belong to the system account. Account termination has no
// authority over them, so no registered reaper may list or delete one.
// Verifies: ADR-0003:S7.
func TestS7_AccountTerminationKeepsPinnedEndpoint(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)

	endpoints := &ochreResponder{}
	endpoints.serve(t, nc, ochre.EndpointRecord{
		AccountID: testAccountID, ModelID: "mistral-7b", State: ochre.StateReady, Pinned: true,
		InstanceID: "i-serving", ENIID: "eni-serving", WeightsVolumeID: "vol-weights",
		Members: map[string]ochre.MemberEndpoint{"mistral-7b": {Port: 8000, WeightsVolumeID: "vol-weights"}},
	})

	engine, err := NewClusterEngine(t.Context(), nc, testClusterNodes(), svc, newFakeBuckets(), &stubCleaner{})
	require.NoError(t, err)

	// Every registered reaper runs its list and delete as a stage sweep would.
	// Reapers whose owners are not running here fail their list and are skipped.
	for _, stage := range Stages() {
		for _, reaper := range engine.reapersFor(stage) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			found, err := reaper.List(ctx, testAccountID)
			if err != nil {
				cancel()
				continue
			}
			for _, resource := range found {
				assert.NotEqual(t, "mistral-7b", resource.ID,
					"ADR-0003:S7: reaper %s lists the platform endpoint, so finalization would wait on it", reaper.Kind())
				_ = reaper.Delete(ctx, testAccountID, resource, false)
			}
			cancel()
		}
	}

	assert.Empty(t, endpoints.deleted(),
		"ADR-0003:S7: account termination sends no Ochre delete; the record, VM, ENI and weights stay")
}
