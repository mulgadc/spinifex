//go:build lambdatestlink

// test-link internals.
//
//test:in-package — the poller's reconcile pass and worker set are unexported
package awsgw

import (
	"context"
	"crypto/md5" //nolint:gosec // SQS defines MD5OfBody.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/aws/aws-sdk-go/service/sqs/sqsiface"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/require"
)

// relayQueue sends the poller's receive and delete calls through a real
// relay, one delete per batch entry as the gateway's DeleteMessageBatch does.
// The test plays the SQS worker with Take and Complete.
type relayQueue struct {
	sqsiface.SQSAPI
	r *relay.Relay
}

func (q relayQueue) ReceiveMessageWithContext(ctx aws.Context, in *sqs.ReceiveMessageInput, _ ...request.Option) (*sqs.ReceiveMessageOutput, error) {
	n := int(aws.Int64Value(in.MaxNumberOfMessages))
	got, err := q.r.Receive(ctx, message.ReceiveInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "in", MaxNumberOfMessages: &n})
	if err != nil {
		return nil, err
	}
	out := &sqs.ReceiveMessageOutput{}
	for _, m := range got {
		out.Messages = append(out.Messages, &sqs.Message{
			MessageId: aws.String(m.MessageID), ReceiptHandle: aws.String(m.ReceiptHandle), Body: aws.String(string(m.Body)),
		})
	}
	return out, nil
}

func (q relayQueue) DeleteMessageBatchWithContext(ctx aws.Context, in *sqs.DeleteMessageBatchInput, _ ...request.Option) (*sqs.DeleteMessageBatchOutput, error) {
	out := &sqs.DeleteMessageBatchOutput{}
	for _, e := range in.Entries {
		err := q.r.Delete(ctx, message.DeleteInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "in", ReceiptHandle: aws.StringValue(e.ReceiptHandle)})
		if err != nil {
			out.Failed = append(out.Failed, &sqs.BatchResultErrorEntry{Id: e.Id, Code: aws.String("ServiceUnavailable"), SenderFault: aws.Bool(false)})
			continue
		}
		out.Successful = append(out.Successful, &sqs.DeleteMessageBatchResultEntry{Id: e.Id})
	}
	return out, nil
}

var sqsWorker = relay.Taker{InstanceID: "i-0abc12345def67890", Generation: 1, ClaimID: "claim-0001"}

// newRelayESM is a poller whose SQS calls go through a relay with a present worker.
func newRelayESM(t *testing.T, rl *relay.Relay, inv *esmInvokes) (*esmRuntime, *eventsource.Store) {
	t.Helper()
	r, store, _ := newTestESM(t, &esmQueue{}, inv)
	r.queue = func(*credentials.Credentials) sqsiface.SQSAPI { return relayQueue{r: rl} }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rl.Take(ctx, sqsWorker, 1, 1)
	return r, store
}

// takeWork waits for the poller's next relayed call and takes it.
func takeWork(t *testing.T, rl *relay.Relay) relay.Work {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := rl.Take(ctx, sqsWorker, 1, 1<<20)
	require.Len(t, got, 1, "the poller made no relayed call")
	return got[0]
}

func complete(t *testing.T, rl *relay.Relay, w relay.Work, output string) relay.Outcome {
	t.Helper()
	out, err := rl.Complete(sqsWorker, w.ID, relay.Result{Output: json.RawMessage(output)})
	require.NoError(t, err)
	return out
}

// receivedOutput is the worker's answer to a receive that returns ids.
func receivedOutput(t *testing.T, ids ...string) string {
	t.Helper()
	now := time.Now().UTC()
	var out []map[string]any
	for _, id := range ids {
		body := "body-" + id
		sum := md5.Sum([]byte(body)) //nolint:gosec // SQS defines MD5OfBody.
		out = append(out, map[string]any{
			"MessageID": id, "ReceiptHandle": "rh-" + id, "Body": []byte(body), "MD5OfBody": hex.EncodeToString(sum[:]),
			"SenderID": "AIDAEXAMPLE", "SentAt": now, "ReceiveCount": 1, "FirstReceive": now, "Deadline": now.Add(time.Minute),
		})
	}
	b, err := json.Marshal(out)
	require.NoError(t, err)
	return string(b)
}

func setState(t *testing.T, store *eventsource.Store, id, state string) {
	t.Helper()
	m, rev, err := store.Get(t.Context(), id)
	require.NoError(t, err)
	m.State = state
	_, err = store.Update(t.Context(), m, rev)
	require.NoError(t, err)
}

func mappingState(t *testing.T, store *eventsource.Store, id string) eventsource.Mapping {
	t.Helper()
	m, _, err := store.Get(t.Context(), id)
	require.NoError(t, err)
	return m
}

func formatMapping(id string, format int) eventsource.Mapping {
	m := esmMapping(id)
	m.FormatVersion = format
	return m
}

func joinWorker(t *testing.T, w *esmWorker) {
	t.Helper()
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
}

func formats(t *testing.T, run func(t *testing.T, format int)) {
	for _, format := range []int{eventsource.FormatVersion, eventsource.FormatPartialBatch} {
		t.Run(fmt.Sprintf("format %d", format), func(t *testing.T) { run(t, format) })
	}
}

// A pause lets the receive the SQS worker had taken finish with its result.
// The returned batch is not invoked, and Disabled follows the result.
func TestESM_DisableWaitsForTheTakenReceive(t *testing.T) {
	formats(t, func(t *testing.T, format int) {
		rl := &relay.Relay{PollerStale: time.Hour}
		inv := &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST"}}
		r, store := newRelayESM(t, rl, inv)
		ctx := t.Context()
		workers := map[string]*esmWorker{}
		r.reconcile(ctx, workers)

		require.NoError(t, store.Create(ctx, formatMapping("u1", format)))
		r.reconcile(ctx, workers)
		w := workers["u1"]
		require.NotNil(t, w)
		receive := takeWork(t, rl)
		require.Equal(t, relay.OpReceiveMessage, receive.Op)

		setState(t, store, "u1", eventsource.StateDisabling)
		r.reconcile(ctx, workers)
		require.False(t, w.joined(), "the paused worker still waits for its accepted receive")
		r.reconcile(ctx, workers)
		m := mappingState(t, store, "u1")
		require.Equal(t, eventsource.StateDisabling, m.State)
		require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)

		require.Equal(t, relay.Delivered, complete(t, rl, receive, receivedOutput(t, "m1", "m2")))
		joinWorker(t, w)
		require.Zero(t, inv.count(), "a batch returned after the pause is not invoked")
		r.reconcile(ctx, workers)
		m = mappingState(t, store, "u1")
		require.Equal(t, eventsource.StateDisabled, m.State)
		require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
		require.Equal(t, format, m.FormatVersion)
		require.Equal(t, int64(10), m.BatchSize)
		require.Empty(t, workers)

		r.reconcile(ctx, workers)
		require.Empty(t, workers, "a Disabled mapping starts no worker")
		poll, stop := context.WithCancel(context.Background())
		stop()
		require.Empty(t, rl.Take(poll, sqsWorker, 1, 1<<20), "no SQS call follows Disabled")
	})
}

// When the relay deadline ends the paused worker's wait for a taken receive,
// the mapping stays Disabling until the SQS worker posts that receive's result.
func TestESM_ReceiveTimeoutHoldsDisablingUntilItsResult(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour, CallLimit: 200 * time.Millisecond}
	r, store := newRelayESM(t, rl, &esmInvokes{})
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, formatMapping("u6", eventsource.FormatPartialBatch)))
	r.reconcile(ctx, workers)
	w := workers["u6"]
	receive := takeWork(t, rl)
	setState(t, store, "u6", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	joinWorker(t, w)
	r.reconcile(ctx, workers)
	m := mappingState(t, store, "u6")
	require.Equal(t, eventsource.StateDisabling, m.State, "the taken receive has no result yet")
	require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason)

	require.Equal(t, relay.CallerGone, complete(t, rl, receive, "[]"))
	r.reconcile(ctx, workers)
	m = mappingState(t, store, "u6")
	require.Equal(t, eventsource.StateDisabled, m.State)
	require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
}

// A worker does not start its next SQS call while an earlier relayed call
// has no result, here a receipt delete whose caller timed out.
func TestESM_NextReceiveWaitsForEarlierWork(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour, CallLimit: 200 * time.Millisecond}
	r, store := newRelayESM(t, rl, &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST"}})
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, formatMapping("u7", eventsource.FormatVersion)))
	r.reconcile(ctx, workers)
	w := workers["u7"]
	require.Equal(t, relay.Delivered, complete(t, rl, takeWork(t, rl), receivedOutput(t, "m1")))
	del := takeWork(t, rl)
	require.Equal(t, relay.OpDeleteMessage, del.Op)

	idle, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	require.Empty(t, rl.Take(idle, sqsWorker, 1, 1<<20), "no call starts while the delete has no result")
	require.False(t, w.ctl.track.Settled())

	require.Equal(t, relay.CallerGone, complete(t, rl, del, "{}"))
	require.Equal(t, relay.OpReceiveMessage, takeWork(t, rl).Op, "the next receive follows the delete's result")
}

// A batch invoked before the disable finishes, and its receipt deletes, one
// per entry, settle before Disabled. No later event is invoked.
func TestESM_DisableWaitsForTheBatchDeletes(t *testing.T) {
	formats(t, func(t *testing.T, format int) {
		rl := &relay.Relay{PollerStale: time.Hour}
		inv := &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST", Payload: []byte(`{}`)},
			started: make(chan struct{}), release: make(chan struct{})}
		started := inv.started
		r, store := newRelayESM(t, rl, inv)
		ctx := t.Context()
		workers := map[string]*esmWorker{}
		r.reconcile(ctx, workers)
		require.NoError(t, store.Create(ctx, formatMapping("u2", format)))
		r.reconcile(ctx, workers)
		w := workers["u2"]

		require.Equal(t, relay.Delivered, complete(t, rl, takeWork(t, rl), receivedOutput(t, "m1", "m2")))
		<-started
		setState(t, store, "u2", eventsource.StateDisabling)
		r.reconcile(ctx, workers)
		close(inv.release)

		for _, handle := range []string{"rh-m1", "rh-m2"} {
			del := takeWork(t, rl)
			require.Equal(t, relay.OpDeleteMessage, del.Op)
			require.Contains(t, string(del.Input), handle)
			r.reconcile(ctx, workers)
			require.Equal(t, eventsource.StateDisabling, mappingState(t, store, "u2").State, "a receipt delete is outstanding")
			require.Equal(t, relay.Delivered, complete(t, rl, del, "{}"))
		}
		joinWorker(t, w)
		r.reconcile(ctx, workers)
		require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "u2").State)
		require.Equal(t, 1, inv.count())
	})
}

// An invocation whose outcome is unknown deletes nothing, and the stop still
// completes once the worker joins.
func TestESM_DisableAfterAmbiguousInvocationDeletesNothing(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour}
	inv := &esmInvokes{err: errors.New("the invocation outcome is unknown"),
		started: make(chan struct{}), release: make(chan struct{})}
	started := inv.started
	r, store := newRelayESM(t, rl, inv)
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, formatMapping("u3", eventsource.FormatPartialBatch)))
	r.reconcile(ctx, workers)
	w := workers["u3"]
	require.Equal(t, relay.Delivered, complete(t, rl, takeWork(t, rl), receivedOutput(t, "m1")))
	<-started
	setState(t, store, "u3", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	close(inv.release)
	joinWorker(t, w)
	r.reconcile(ctx, workers)
	require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "u3").State)
	poll, stop := context.WithCancel(context.Background())
	stop()
	require.Empty(t, rl.Take(poll, sqsWorker, 1, 1<<20), "no receipt was deleted")
}

// Taken work the relay forgets without a result never proves the stop.
func TestESM_LostRelayCompletionKeepsDisabling(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	rl := &relay.Relay{PollerStale: time.Hour, Now: clock, CallLimit: 200 * time.Millisecond}
	r, store := newRelayESM(t, rl, &esmInvokes{})
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, formatMapping("u4", eventsource.FormatVersion)))
	r.reconcile(ctx, workers)
	w := workers["u4"]
	receive := takeWork(t, rl)
	setState(t, store, "u4", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	joinWorker(t, w)

	now = receive.Deadline.Add(3 * time.Minute)
	expire, stopExpire := context.WithCancel(context.Background())
	stopExpire()
	_, _ = rl.Send(expire, message.SendInput{})
	out, err := rl.Complete(sqsWorker, receive.ID, relay.Result{Output: json.RawMessage("[]")})
	require.NoError(t, err)
	require.Equal(t, relay.Unknown, out)
	for range 2 {
		r.reconcile(ctx, workers)
	}
	m := mappingState(t, store, "u4")
	require.Equal(t, eventsource.StateDisabling, m.State)
	require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason)
}

// pauseAtDelete runs one received message to its receipt delete, which the
// test takes, and pauses the mapping while that delete is outstanding.
func pauseAtDelete(t *testing.T, rl *relay.Relay, id string) (*esmRuntime, *eventsource.Store, map[string]*esmWorker, relay.Work) {
	t.Helper()
	r, store := newRelayESM(t, rl, &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST"}})
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, formatMapping(id, eventsource.FormatVersion)))
	r.reconcile(ctx, workers)
	require.Equal(t, relay.Delivered, complete(t, rl, takeWork(t, rl), receivedOutput(t, "m1")))
	del := takeWork(t, rl)
	require.Equal(t, relay.OpDeleteMessage, del.Op)
	setState(t, store, id, eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	return r, store, workers, del
}

// A receipt delete result from the SQS worker settles the work. A result
// that leaves the receipt's state unknown keeps the mapping Disabling; an
// acknowledgement or an owner refusal lets it become Disabled.
func TestESM_DeleteResultDecidesTheStop(t *testing.T) {
	cases := []struct {
		name string
		res  relay.Result
		want string
	}{
		{name: "acknowledged", res: relay.Result{Output: json.RawMessage("{}")}, want: eventsource.StateDisabled},
		{name: "receipt refused", res: relay.Result{Error: &relay.WireError{Kind: "message.ReceiptInvalid"}}, want: eventsource.StateDisabled},
		{name: "owner unavailable", res: relay.Result{Error: &relay.WireError{Kind: "message.Unavailable"}}, want: eventsource.StateDisabling},
		{name: "worker fault", res: relay.Result{Error: &relay.WireError{Kind: "fault"}}, want: eventsource.StateDisabling},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rl := &relay.Relay{PollerStale: time.Hour}
			r, store, workers, del := pauseAtDelete(t, rl, "u5")
			w := workers["u5"]
			out, err := rl.Complete(sqsWorker, del.ID, tc.res)
			require.NoError(t, err)
			require.Equal(t, relay.Delivered, out)
			joinWorker(t, w)
			for range 2 {
				r.reconcile(t.Context(), workers)
			}
			m := mappingState(t, store, "u5")
			require.Equal(t, tc.want, m.State)
			if tc.want == eventsource.StateDisabling {
				require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason)
			} else {
				require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
			}
		})
	}
}

// A receipt delete whose caller timed out holds the stop until the SQS
// worker posts its result. A late acknowledgement completes the stop.
func TestESM_LateDeleteSuccessCompletesThePause(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour, CallLimit: 200 * time.Millisecond}
	r, store, workers, del := pauseAtDelete(t, rl, "u8")
	ctx := t.Context()
	w := workers["u8"]
	joinWorker(t, w)
	r.reconcile(ctx, workers)
	m := mappingState(t, store, "u8")
	require.Equal(t, eventsource.StateDisabling, m.State, "the timed-out delete has no result yet")
	require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason)

	require.Equal(t, relay.CallerGone, complete(t, rl, del, "{}"))
	r.reconcile(ctx, workers)
	m = mappingState(t, store, "u8")
	require.Equal(t, eventsource.StateDisabled, m.State)
	require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
}

// visibleQueue answers the source check's queue read.
type visibleQueue struct{ *esmQueue }

func (visibleQueue) GetQueueAttributesWithContext(aws.Context, *sqs.GetQueueAttributesInput, ...request.Option) (*sqs.GetQueueAttributesOutput, error) {
	return &sqs.GetQueueAttributesOutput{Attributes: map[string]*string{sqs.QueueAttributeNameVisibilityTimeout: aws.String("30")}}, nil
}

// The source check of a create or update is unavailable until the first
// inventory is captured, and it does not wait for that inventory.
func TestESM_SourceCheckWaitsForTheStartupInventory(t *testing.T) {
	r, store, sessions := newTestESM(t, &esmQueue{}, &esmInvokes{})
	r.queue = func(*credentials.Credentials) sqsiface.SQSAPI { return visibleQueue{&esmQueue{}} }
	faults := withFaults(r, store)
	faults.fault(func(f *faultStore) { f.listErr = errLostReply })
	rec, _, err := esmMeta{}.Get(t.Context(), "123456789012", "ap-southeast-2", "f")
	require.NoError(t, err)
	workers := map[string]*esmWorker{}
	r.reconcile(t.Context(), workers)

	_, err = r.QueueVisibilityTimeout(t.Context(), rec, esmQueueARN)
	code, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok, "err %v", err)
	require.Equal(t, awserrors.ErrorServiceException, code)
	sessions.mu.Lock()
	require.Zero(t, sessions.issued, "no session is issued before the inventory")
	sessions.mu.Unlock()

	faults.fault(func(f *faultStore) { f.listErr = nil })
	r.reconcile(t.Context(), workers)
	v, err := r.QueueVisibilityTimeout(t.Context(), rec, esmQueueARN)
	require.NoError(t, err)
	require.Equal(t, int64(30), v)
}

// Mappings that were Enabled or Disabling when the gateway started may have
// work from the earlier process, so their stop is never confirmed. A mapping
// created later and disabled before any worker ran is Disabled at once.
func TestESM_InheritedMappingsStayDisabling(t *testing.T) {
	q := &esmQueue{}
	r, store, _ := newTestESM(t, q, &esmInvokes{})
	ctx := t.Context()
	stopping := formatMapping("old-disabling", eventsource.FormatPartialBatch)
	stopping.State = eventsource.StateDisabling
	require.NoError(t, store.Create(ctx, stopping))
	require.NoError(t, store.Create(ctx, formatMapping("old-enabled", eventsource.FormatVersion)))
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.Nil(t, workers["old-disabling"], "a Disabling mapping starts no worker")
	require.NotNil(t, workers["old-enabled"])

	setState(t, store, "old-enabled", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	joinWorker(t, workers["old-enabled"])
	require.NoError(t, store.Create(ctx, func() eventsource.Mapping {
		m := formatMapping("new", eventsource.FormatVersion)
		m.State = eventsource.StateDisabling
		return m
	}()))
	r.reconcile(ctx, workers)
	for _, id := range []string{"old-disabling", "old-enabled"} {
		m := mappingState(t, store, id)
		require.Equal(t, eventsource.StateDisabling, m.State, id)
		require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason, id)
	}
	require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "new").State)

	setState(t, store, "old-disabling", eventsource.StateDeleting)
	r.reconcile(ctx, workers)
	_, _, err := store.Get(ctx, "old-disabling")
	require.ErrorIs(t, err, eventsource.ErrNotFound, "delete still removes a mapping held Disabling")
}

// The tracker set on the worker's context reaches the relay through the
// signed in-process transport and the gateway handler's request context.
func TestESM_HandlerTransportCarriesTheTracker(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour}
	present, stop := context.WithCancel(context.Background())
	stop()
	rl.Take(present, sqsWorker, 1, 1)
	r, _, _ := newTestESM(t, &esmQueue{}, &esmInvokes{})
	r.queue = nil
	r.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = rl.Receive(req.Context(), receiveOrdersInput)
		w.WriteHeader(http.StatusOK)
	})
	tr := relay.NewTracker()
	admitted := tr.Changed()
	ctx, cancel := context.WithCancel(relay.WithTracker(t.Context(), tr))
	defer cancel()
	go func() {
		_, _ = r.handlerQueue(credentials.NewStaticCredentials("ASIAEXAMPLE", "s", "t")).ReceiveMessageWithContext(ctx,
			&sqs.ReceiveMessageInput{QueueUrl: aws.String("https://gw.example:9999/123456789012/in")})
	}()
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay never saw the tracker")
	}
	require.False(t, tr.Settled())
	w := takeWork(t, rl)
	require.Equal(t, relay.Delivered, complete(t, rl, w, "[]"))
	require.True(t, tr.Settled())
}

var receiveOrdersInput = message.ReceiveInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "in"}

// blockingMeta holds the worker's first function lookup until release closes.
type blockingMeta struct {
	esmMeta
	once             *sync.Once
	started, release chan struct{}
}

func (b blockingMeta) Get(ctx context.Context, accountID, region, name string) (function.Record, uint64, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.esmMeta.Get(ctx, accountID, region, name)
}

// A pause while the worker looks up its function and role admits no receive.
func TestESM_PauseBeforeReceiveAdmitsNoReceive(t *testing.T) {
	formats(t, func(t *testing.T, format int) {
		rl := &relay.Relay{PollerStale: time.Hour}
		r, store := newRelayESM(t, rl, &esmInvokes{})
		meta := blockingMeta{once: &sync.Once{}, started: make(chan struct{}), release: make(chan struct{})}
		r.meta = meta
		ctx := t.Context()
		workers := map[string]*esmWorker{}
		r.reconcile(ctx, workers)
		require.NoError(t, store.Create(ctx, formatMapping("u8", format)))
		r.reconcile(ctx, workers)
		w := workers["u8"]
		<-meta.started

		setState(t, store, "u8", eventsource.StateDisabling)
		r.reconcile(ctx, workers)
		close(meta.release)
		joinWorker(t, w)
		require.True(t, w.ctl.track.Settled(), "no receive was admitted")
		r.reconcile(ctx, workers)
		require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "u8").State)
	})
}

// receivedBodies is the worker's answer to a receive that returns one message
// per body, with ids m1, m2 and so on.
func receivedBodies(t *testing.T, bodies ...string) string {
	t.Helper()
	now := time.Now().UTC()
	var out []map[string]any
	for i, body := range bodies {
		id := fmt.Sprintf("m%d", i+1)
		sum := md5.Sum([]byte(body)) //nolint:gosec // SQS defines MD5OfBody.
		out = append(out, map[string]any{
			"MessageID": id, "ReceiptHandle": "rh-" + id, "Body": []byte(body), "MD5OfBody": hex.EncodeToString(sum[:]),
			"SenderID": "AIDAEXAMPLE", "SentAt": now, "ReceiveCount": 1, "FirstReceive": now, "Deadline": now.Add(time.Minute),
		})
	}
	b, err := json.Marshal(out)
	require.NoError(t, err)
	return string(b)
}

// When the first split event's delete has no result, the next event is not
// invoked. A pause then stops the worker, and the mapping stays Disabling.
func TestESM_PauseSkipsSplitEventBehindAnUnsettledDelete(t *testing.T) {
	formats(t, func(t *testing.T, format int) {
		big := strings.Repeat("a", 3*1024*1024+512*1024)
		output := receivedBodies(t, big, big)
		rl := &relay.Relay{PollerStale: time.Hour, CallLimit: 500 * time.Millisecond}
		inv := &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST"}}
		r, store := newRelayESM(t, rl, inv)
		ctx := t.Context()
		workers := map[string]*esmWorker{}
		r.reconcile(ctx, workers)
		require.NoError(t, store.Create(ctx, formatMapping("u9", format)))
		r.reconcile(ctx, workers)
		w := workers["u9"]

		require.Equal(t, relay.Delivered, complete(t, rl, takeWork(t, rl), output))
		del := takeWork(t, rl)
		require.Equal(t, relay.OpDeleteMessage, del.Op)
		require.Contains(t, string(del.Input), "rh-m1")
		require.Never(t, func() bool { return inv.count() > 1 }, 1500*time.Millisecond, 10*time.Millisecond,
			"the second event waits for the first event's delete")

		setState(t, store, "u9", eventsource.StateDisabling)
		r.reconcile(ctx, workers)
		joinWorker(t, w)
		require.Equal(t, 1, inv.count(), "the second event is never invoked")
		poll, stop := context.WithCancel(context.Background())
		stop()
		require.Empty(t, rl.Take(poll, sqsWorker, 1, 1<<20), "the second event's message is not deleted")
		r.reconcile(ctx, workers)
		m := mappingState(t, store, "u9")
		require.Equal(t, eventsource.StateDisabling, m.State)
		require.Equal(t, esmStopUnconfirmed, m.StateTransitionReason)
	})
}

// faultStore is a mapping store whose List can omit a key, whose Get can fail,
// and whose Disabled write or Remove can commit and still return an error.
type faultStore struct {
	*eventsource.Store
	mu         sync.Mutex
	omit       string
	listErr    error
	getErr     error
	lostUpdate bool
	lostRemove bool
}

var errLostReply = errors.New("nats: timeout")

func (f *faultStore) fault(set func(f *faultStore)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	set(f)
}

func (f *faultStore) List(ctx context.Context) ([]eventsource.Entry, error) {
	entries, err := f.Store.List(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	kept := entries[:0]
	for _, e := range entries {
		if e.Mapping.UUID != f.omit {
			kept = append(kept, e)
		}
	}
	return kept, err
}

func (f *faultStore) Get(ctx context.Context, uuid string) (eventsource.Mapping, uint64, error) {
	f.mu.Lock()
	err := f.getErr
	f.mu.Unlock()
	if err != nil {
		return eventsource.Mapping{}, 0, err
	}
	return f.Store.Get(ctx, uuid)
}

func (f *faultStore) Update(ctx context.Context, m eventsource.Mapping, revision uint64) (uint64, error) {
	rev, err := f.Store.Update(ctx, m, revision)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && f.lostUpdate && m.State == eventsource.StateDisabled {
		f.lostUpdate = false
		return 0, errLostReply
	}
	return rev, err
}

func (f *faultStore) Remove(ctx context.Context, uuid string, revision uint64) error {
	err := f.Store.Remove(ctx, uuid, revision)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && f.lostRemove {
		f.lostRemove = false
		return errLostReply
	}
	return err
}

func withFaults(r *esmRuntime, store *eventsource.Store) *faultStore {
	f := &faultStore{Store: store}
	r.store = func(context.Context) (esmStore, error) { return f, nil }
	return f
}

// A listing that omits a paused mapping, or a keyed read that cannot confirm
// its absence, keeps the worker and its tracker. Disabled follows the result
// of the receive the SQS worker had taken.
func TestESM_ListingMissKeepsTheTakenReceive(t *testing.T) {
	rl := &relay.Relay{PollerStale: time.Hour}
	inv := &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST"}}
	r, store := newRelayESM(t, rl, inv)
	faults := withFaults(r, store)
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, esmMapping("u1")))
	r.reconcile(ctx, workers)
	w := workers["u1"]
	require.NotNil(t, w)
	receive := takeWork(t, rl)
	require.Equal(t, relay.OpReceiveMessage, receive.Op)
	setState(t, store, "u1", eventsource.StateDisabling)

	faults.fault(func(f *faultStore) { f.omit = "u1" })
	r.reconcile(ctx, workers)
	require.Same(t, w, workers["u1"], "a listing miss of a mapping that exists keeps its worker")
	faults.fault(func(f *faultStore) { f.getErr = errLostReply })
	r.reconcile(ctx, workers)
	require.Same(t, w, workers["u1"], "an inconclusive read keeps the worker")
	require.False(t, w.joined())
	faults.fault(func(f *faultStore) { f.omit, f.getErr = "", nil })

	r.reconcile(ctx, workers)
	r.reconcile(ctx, workers)
	require.Equal(t, eventsource.StateDisabling, mappingState(t, store, "u1").State)
	require.Equal(t, relay.Delivered, complete(t, rl, receive, receivedOutput(t, "m1")))
	joinWorker(t, w)
	r.reconcile(ctx, workers)
	require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "u1").State)
	require.Zero(t, inv.count(), "a batch returned after the pause is not invoked")
	require.Empty(t, workers)
}

// A confirmed removal retires the startup hold. The mapping recreated under
// the same UUID becomes Disabled once its own worker has stopped.
func TestESM_RecreatedMappingDropsTheStartupHold(t *testing.T) {
	for name, lost := range map[string]bool{"removed": false, "remove reply lost": true} {
		t.Run(name, func(t *testing.T) {
			r, store, _ := newTestESM(t, &esmQueue{}, &esmInvokes{})
			faults := withFaults(r, store)
			ctx := t.Context()
			require.NoError(t, store.Create(ctx, esmMapping("u1")))
			workers := map[string]*esmWorker{}
			r.reconcile(ctx, workers)
			require.NotNil(t, workers["u1"])

			faults.fault(func(f *faultStore) { f.lostRemove = lost })
			setState(t, store, "u1", eventsource.StateDeleting)
			r.reconcile(ctx, workers)
			_, _, err := store.Get(ctx, "u1")
			require.ErrorIs(t, err, eventsource.ErrNotFound)
			if lost {
				r.reconcile(ctx, workers)
			}

			require.NoError(t, store.Create(ctx, esmMapping("u1")))
			r.reconcile(ctx, workers)
			w := workers["u1"]
			require.NotNil(t, w)
			setState(t, store, "u1", eventsource.StateDisabling)
			r.reconcile(ctx, workers)
			joinWorker(t, w)
			r.reconcile(ctx, workers)
			m := mappingState(t, store, "u1")
			require.Equal(t, eventsource.StateDisabled, m.State)
			require.Equal(t, eventsource.ReasonUserInitiated, m.StateTransitionReason)
		})
	}
}

// A Disabled write that commits but loses its reply still frees the worker
// slot, so a resume before the next pass starts exactly one worker.
func TestESM_LostDisabledReplyResumesOneWorker(t *testing.T) {
	q := &esmQueue{}
	r, store, _ := newTestESM(t, q, &esmInvokes{})
	faults := withFaults(r, store)
	ctx := t.Context()
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	require.NoError(t, store.Create(ctx, esmMapping("u1")))
	r.reconcile(ctx, workers)
	w := workers["u1"]
	require.NotNil(t, w)
	setState(t, store, "u1", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	joinWorker(t, w)

	faults.fault(func(f *faultStore) { f.lostUpdate = true })
	r.reconcile(ctx, workers)
	require.Equal(t, eventsource.StateDisabled, mappingState(t, store, "u1").State)
	require.Empty(t, workers)

	setState(t, store, "u1", eventsource.StateEnabled)
	r.reconcile(ctx, workers)
	require.Len(t, workers, 1)
	resumed := workers["u1"]
	require.NotNil(t, resumed)
	require.NotSame(t, w, resumed)
	_, before := q.state()
	require.Eventually(t, func() bool { _, n := q.state(); return n > before }, 5*time.Second, 10*time.Millisecond,
		"the resumed worker polls the queue")
}

// The write that records Disabled stamps LastModified with the stop time.
func TestESM_DisabledStampsLastModified(t *testing.T) {
	r, store, _ := newTestESM(t, &esmQueue{}, &esmInvokes{})
	ctx := t.Context()
	paused := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	workers := map[string]*esmWorker{}
	r.reconcile(ctx, workers)
	m := esmMapping("u1")
	m.LastModified = paused
	require.NoError(t, store.Create(ctx, m))
	r.reconcile(ctx, workers)
	w := workers["u1"]
	require.NotNil(t, w)
	setState(t, store, "u1", eventsource.StateDisabling)
	r.reconcile(ctx, workers)
	joinWorker(t, w)

	stopped := paused.Add(90*time.Second + 1234567*time.Nanosecond)
	r.now = func() time.Time { return stopped }
	r.reconcile(ctx, workers)
	got := mappingState(t, store, "u1")
	require.Equal(t, eventsource.StateDisabled, got.State)
	require.True(t, got.LastModified.Equal(stopped.Truncate(time.Millisecond)), "LastModified %v", got.LastModified)
}
