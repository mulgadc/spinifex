//go:build lambdatestlink

//test:in-package — pauses and resumes the unexported poller through the
// composed gateway, relay and SQS worker.
package awsgw

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	sqsrelay "github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
)

// e2eChange closes its channel at each change and makes a new one.
type e2eChange struct {
	mu sync.Mutex
	ch chan struct{}
}

func (c *e2eChange) changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch == nil {
		c.ch = make(chan struct{})
	}
	return c.ch
}

func (c *e2eChange) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch != nil {
		close(c.ch)
	}
	c.ch = make(chan struct{})
}

// awaitEvent waits until cond holds, checking again at each change.
func awaitEvent(t *testing.T, what string, c *e2eChange, cond func() bool) {
	t.Helper()
	deadline := time.After(60 * time.Second)
	for {
		ch := c.changed()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// e2eGate counts the receive work the worker takes from the relay and, while
// armed, holds it at the worker boundary until released.
type e2eGate struct {
	e2eRelayWorker
	change   e2eChange
	mu       sync.Mutex
	hold     bool
	held     []sqsrelay.Work
	released []sqsrelay.Work
	receives int
}

func (g *e2eGate) PollWork(ctx context.Context) ([]sqsrelay.Work, error) {
	g.mu.Lock()
	out := g.released
	g.released = nil
	g.mu.Unlock()
	if len(out) > 0 {
		return out, nil
	}
	works, err := g.e2eRelayWorker.PollWork(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, w := range works {
		if w.Op == sqsrelay.OpReceiveMessage {
			g.receives++
			g.change.fire()
			if g.hold {
				g.held = append(g.held, w)
				continue
			}
		}
		out = append(out, w)
	}
	return out, err
}

func (g *e2eGate) arm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold = true
}

// release hands the held work to the worker and stops holding.
func (g *e2eGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold = false
	g.released = append(g.released, g.held...)
	g.held = nil
}

// counts returns the receives taken so far and those held now.
func (g *e2eGate) counts() (receives, held int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.receives, len(g.held)
}

// e2ePasses counts reconcile passes: each one starts with a List.
type e2ePasses struct {
	esmStore
	change e2eChange
	mu     sync.Mutex
	n      int
	// listed counts the Lists that returned, the first being the startup inventory.
	listed int
	// hold, when set, blocks every List until it is closed; waiting counts the
	// Lists blocked on it.
	hold    chan struct{}
	waiting int
}

func (p *e2ePasses) List(ctx context.Context) ([]eventsource.Entry, error) {
	if p.hold != nil {
		p.mu.Lock()
		p.waiting++
		p.mu.Unlock()
		p.change.fire()
		select {
		case <-p.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entries, err := p.esmStore.List(ctx)
	p.mu.Lock()
	p.n++
	if err == nil {
		p.listed++
	}
	p.mu.Unlock()
	p.change.fire()
	return entries, err
}

func (p *e2ePasses) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n
}

func (p *e2ePasses) blocked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiting > 0
}

func (p *e2ePasses) inventoried() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listed > 0
}

// awaitPasses waits until n more reconcile passes have started.
func (p *e2ePasses) awaitPasses(t *testing.T, n int) {
	t.Helper()
	from := p.count()
	awaitEvent(t, "reconcile passes", &p.change, func() bool { return p.count() >= from+n })
}

// e2eBodied gives a bodiless request the empty body a server would.
type e2eBodied struct{ next http.RoundTripper }

func (b e2eBodied) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		req = req.Clone(req.Context())
		req.Body = http.NoBody
	}
	return b.next.RoundTrip(req)
}

// e2eSessions counts the poller role sessions that are issued and not yet
// revoked. A running worker holds one; the update's source check returns its own.
type e2eSessions struct {
	lambdaEnvironmentRoleIssuer
	mu   sync.Mutex
	open map[string]bool
}

func (s *e2eSessions) AssumeRoleForLambdaEnvironment(ctx context.Context, req stsdomain.LambdaEnvironmentSessionRequest) (*sts.AssumeRoleOutput, error) {
	out, err := s.lambdaEnvironmentRoleIssuer.AssumeRoleForLambdaEnvironment(ctx, req)
	if err == nil {
		s.mu.Lock()
		s.open[aws.StringValue(out.Credentials.AccessKeyId)] = true
		s.mu.Unlock()
	}
	return out, err
}

func (s *e2eSessions) RevokeLambdaEnvironmentSession(ctx context.Context, accessKeyID string, scope stsdomain.LambdaEnvironmentSessionScope) error {
	err := s.lambdaEnvironmentRoleIssuer.RevokeLambdaEnvironmentSession(ctx, accessKeyID, scope)
	if err == nil {
		s.mu.Lock()
		delete(s.open, accessKeyID)
		s.mu.Unlock()
	}
	return err
}

func (s *e2eSessions) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.open)
}

func e2eLambda(h http.Handler, endpoint string, cred *credentials.Credentials) *lambda.Lambda {
	return lambda.New(session.Must(session.NewSession(&aws.Config{
		Region: aws.String("ap-southeast-2"), Endpoint: aws.String(endpoint), Credentials: cred,
		HTTPClient: &http.Client{Transport: e2eBodied{next: handlerTransport{h: h}}}, MaxRetries: aws.Int(0),
	})))
}

// A signed public update pauses the mapping: it stays Disabling while the
// worker holds its receive and becomes Disabled after the result. A message
// sent while disabled is not received, invoked or deleted by the poller. A
// signed resume of the same mapping delivers and deletes that message.
// requireServiceException expects the 500 ServiceException a write gets while
// the mapping runtime has not captured its startup inventory.
func requireServiceException(t *testing.T, err error) {
	t.Helper()
	var rf awserr.RequestFailure
	require.ErrorAs(t, err, &rf)
	require.Equal(t, http.StatusInternalServerError, rf.StatusCode())
	require.Equal(t, "ServiceException", rf.Code())
}

func TestESM_SignedPauseAndResumeThroughTheGateway(t *testing.T) {
	ctx := t.Context()
	s := newE2EStack(t)
	inner, err := s.runtime.store(ctx)
	require.NoError(t, err)
	passes := &e2ePasses{esmStore: inner, hold: make(chan struct{})}
	s.runtime.store = func(context.Context) (esmStore, error) { return passes, nil }
	sessions := &e2eSessions{lambdaEnvironmentRoleIssuer: s.runtime.sessions, open: map[string]bool{}}
	s.runtime.sessions = sessions
	gate := &e2eGate{e2eRelayWorker: e2eRelayWorker{r: s.relay, taker: e2eTaker}, hold: true}
	_, _, workerJS := testutil.StartTestJetStream(t)
	startE2EGateway(t, gate, workerJS)

	producer := e2eClient(s.tap, s.endpoint, s.cred)
	fns := e2eLambda(s.tap, s.endpoint, s.cred)
	url := s.createQueue(t, producer, "in")
	s.start(t)
	awaitEvent(t, "the startup inventory to begin", &passes.change, passes.blocked)

	// Before the first inventory completes a write is refused and stores nothing.
	seed := eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: "0b1c2d3e-0000-4000-8000-000000000001", AccountID: e2eAccount,
		Region: "ap-southeast-2", FunctionName: "f", EventSourceARN: esmQueueARN, BatchSize: 1,
		State: eventsource.StateEnabled, StateTransitionReason: eventsource.ReasonUserInitiated,
	}
	require.NoError(t, inner.(*eventsource.Store).Create(ctx, seed))
	_, seedRev, err := inner.Get(ctx, seed.UUID)
	require.NoError(t, err)
	_, err = fns.CreateEventSourceMappingWithContext(ctx, &lambda.CreateEventSourceMappingInput{
		FunctionName: aws.String("f"), EventSourceArn: aws.String(esmQueueARN), BatchSize: aws.Int64(1),
	})
	requireServiceException(t, err)
	_, err = fns.UpdateEventSourceMappingWithContext(ctx, &lambda.UpdateEventSourceMappingInput{
		UUID: aws.String(seed.UUID), Enabled: aws.Bool(false),
	})
	requireServiceException(t, err)
	entries, err := inner.List(ctx)
	require.NoError(t, err)
	require.Len(t, entries, 1, "a refused create stores no record")
	stored, rev, err := inner.Get(ctx, seed.UUID)
	require.NoError(t, err)
	require.Equal(t, seed, stored, "a refused update leaves the record unchanged")
	require.Equal(t, seedRev, rev)
	require.NoError(t, inner.Remove(ctx, seed.UUID, seedRev))

	close(passes.hold)
	awaitEvent(t, "the startup inventory", &passes.change, passes.inventoried)
	require.Eventually(t, s.runtime.ready.Load, 60*time.Second, 5*time.Millisecond, "the runtime never became ready for writes")

	created, err := fns.CreateEventSourceMappingWithContext(ctx, &lambda.CreateEventSourceMappingInput{
		FunctionName: aws.String("f"), EventSourceArn: aws.String(esmQueueARN), BatchSize: aws.Int64(1),
	})
	require.NoError(t, err)
	require.Equal(t, "Creating", aws.StringValue(created.State))
	uuid := aws.StringValue(created.UUID)
	get := func() *lambda.EventSourceMappingConfiguration {
		t.Helper()
		out, err := fns.GetEventSourceMappingWithContext(ctx, &lambda.GetEventSourceMappingInput{UUID: aws.String(uuid)})
		require.NoError(t, err)
		return out
	}
	awaitEvent(t, "the poller's first receive", &gate.change, func() bool { _, held := gate.counts(); return held == 1 })

	paused, err := fns.UpdateEventSourceMappingWithContext(ctx, &lambda.UpdateEventSourceMappingInput{
		UUID: aws.String(uuid), Enabled: aws.Bool(false),
	})
	require.NoError(t, err)
	require.Equal(t, uuid, aws.StringValue(paused.UUID))
	require.Equal(t, "Disabling", aws.StringValue(paused.State))
	passes.awaitPasses(t, 2)
	got := get()
	require.Equal(t, "Disabling", aws.StringValue(got.State), "the stop waits for the held receive")
	require.Equal(t, eventsource.ReasonUserInitiated, aws.StringValue(got.StateTransitionReason))
	receives, held := gate.counts()
	require.Equal(t, [2]int{1, 1}, [2]int{receives, held})

	gate.release()
	awaitEvent(t, "Disabled", &passes.change, func() bool { return aws.StringValue(get().State) == "Disabled" })
	receives, _ = gate.counts()
	require.Equal(t, 1, receives, "a paused worker starts no receive")
	require.Zero(t, sessions.count(), "the stopped worker returned its session")

	sent, err := producer.SendMessageWithContext(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(url), MessageBody: aws.String("paused-5f3a")})
	require.NoError(t, err)
	sentID := aws.StringValue(sent.MessageId)
	passes.awaitPasses(t, 3)
	receives, _ = gate.counts()
	require.Equal(t, 1, receives, "no poller receive while disabled")
	ds, bad := s.guest.deliveries()
	require.NoError(t, bad)
	require.Empty(t, ds, "no invoke while disabled")
	deletes, bad := s.tap.deletes()
	require.NoError(t, bad)
	require.Empty(t, deletes, "no delete while disabled")
	require.Zero(t, sessions.count(), "no worker runs while disabled")

	peek, err := producer.ReceiveMessageWithContext(ctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(url),
		MaxNumberOfMessages: aws.Int64(10), VisibilityTimeout: aws.Int64(0), AttributeNames: aws.StringSlice([]string{"All"})})
	require.NoError(t, err)
	require.Len(t, peek.Messages, 1, "the message stays available")
	require.Equal(t, sentID, aws.StringValue(peek.Messages[0].MessageId))
	require.Equal(t, "1", aws.StringValue(peek.Messages[0].Attributes["ApproximateReceiveCount"]))
	require.Equal(t, "Disabled", aws.StringValue(get().State))

	gate.arm()
	resumed, err := fns.UpdateEventSourceMappingWithContext(ctx, &lambda.UpdateEventSourceMappingInput{
		UUID: aws.String(uuid), Enabled: aws.Bool(true),
	})
	require.NoError(t, err)
	require.Equal(t, "Enabling", aws.StringValue(resumed.State))
	for _, cfg := range []*lambda.EventSourceMappingConfiguration{resumed, get()} {
		require.Equal(t, uuid, aws.StringValue(cfg.UUID))
		require.Equal(t, int64(1), aws.Int64Value(cfg.BatchSize))
		require.Equal(t, esmQueueARN, aws.StringValue(cfg.EventSourceArn))
		require.Equal(t, aws.StringValue(created.FunctionArn), aws.StringValue(cfg.FunctionArn))
		require.Empty(t, cfg.FunctionResponseTypes)
	}
	require.Equal(t, "Enabled", aws.StringValue(get().State))
	awaitEvent(t, "the resumed receive", &gate.change, func() bool { _, held := gate.counts(); return held >= 1 })
	passes.awaitPasses(t, 10)
	_, held = gate.counts()
	require.Equal(t, 1, held, "one worker polls the resumed mapping")
	require.Equal(t, 1, sessions.count(), "one worker holds a session")

	gate.release()
	awaitEvent(t, "the delivery and its delete", &passes.change, func() bool {
		ds, _ := s.guest.deliveries()
		deletes, _ := s.tap.deletes()
		return len(ds) >= 1 && len(deletes) >= 1
	})
	ds, bad = s.guest.deliveries()
	require.NoError(t, bad)
	require.Len(t, ds, 1)
	require.Equal(t, sentID, ds[0].MessageID)
	require.Equal(t, "paused-5f3a", ds[0].Body)
	require.Equal(t, esmQueueARN, ds[0].EventSourceARN)
	require.Equal(t, "2", ds[0].Attributes["ApproximateReceiveCount"], "only the peek received it before the resume")
	deletes, bad = s.tap.deletes()
	require.NoError(t, bad)
	require.Len(t, deletes, 1)
	del := deletes[0]
	require.True(t, strings.HasSuffix(del.target, ".DeleteMessageBatch"), del.target)
	require.True(t, del.signed, "the delete is signed with the role session")
	require.Equal(t, http.StatusOK, del.status)
	require.Len(t, del.in.Entries, 1)
	require.Equal(t, ds[0].ReceiptHandle, aws.StringValue(del.in.Entries[0].ReceiptHandle))
	require.Len(t, del.out.Successful, 1)
	require.Empty(t, del.out.Failed)

	deleting, err := fns.DeleteEventSourceMappingWithContext(ctx, &lambda.DeleteEventSourceMappingInput{UUID: aws.String(uuid)})
	require.NoError(t, err)
	require.Equal(t, "Deleting", aws.StringValue(deleting.State))
	awaitEvent(t, "the mapping removed", &passes.change, func() bool {
		_, err := fns.GetEventSourceMappingWithContext(ctx, &lambda.GetEventSourceMappingInput{UUID: aws.String(uuid)})
		aerr, ok := errors.AsType[awserr.Error](err)
		return ok && aerr.Code() == lambda.ErrCodeResourceNotFoundException
	})
	_, err = producer.DeleteQueueWithContext(ctx, &sqs.DeleteQueueInput{QueueUrl: aws.String(url)})
	require.NoError(t, err)
	ds, _ = s.guest.deliveries()
	deletes, _ = s.tap.deletes()
	require.Len(t, ds, 1)
	require.Len(t, deletes, 1)
}

// The execution role may not delete messages. SQS refuses each receipt
// delete before the relay admits it, so the handled message is delivered
// again, and a signed pause still completes.
func TestESM_DeniedReceiptDeleteRedeliversAndPauses(t *testing.T) {
	ctx := t.Context()
	s := newE2EStack(t)
	_, err := s.iam.PutRolePolicy(e2eAccount, &iam.PutRolePolicyInput{
		RoleName: aws.String("fn-exec"), PolicyName: aws.String("no-delete"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"sqs:DeleteMessage","Resource":"*"}]}`),
	})
	require.NoError(t, err)
	inner, err := s.runtime.store(ctx)
	require.NoError(t, err)
	passes := &e2ePasses{esmStore: inner}
	s.runtime.store = func(context.Context) (esmStore, error) { return passes, nil }
	_, _, workerJS := testutil.StartTestJetStream(t)
	startE2EWorker(t, s.relay, workerJS)

	producer := e2eClient(s.tap, s.endpoint, s.cred)
	fns := e2eLambda(s.tap, s.endpoint, s.cred)
	url := s.createQueue(t, producer, "in")
	sent, err := producer.SendMessageWithContext(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(url), MessageBody: aws.String("denied-3b8e")})
	require.NoError(t, err)
	sentID := aws.StringValue(sent.MessageId)
	s.start(t)
	awaitEvent(t, "the startup inventory", &passes.change, passes.inventoried)
	require.Eventually(t, s.runtime.ready.Load, 60*time.Second, 5*time.Millisecond, "the runtime never became ready for writes")

	created, err := fns.CreateEventSourceMappingWithContext(ctx, &lambda.CreateEventSourceMappingInput{
		FunctionName: aws.String("f"), EventSourceArn: aws.String(esmQueueARN), BatchSize: aws.Int64(1),
	})
	require.NoError(t, err)
	uuid := aws.StringValue(created.UUID)
	awaitEvent(t, "a delivery after the refused delete", &passes.change, func() bool {
		ds, _ := s.guest.deliveries()
		return len(ds) >= 2
	})

	ds, bad := s.guest.deliveries()
	require.NoError(t, bad)
	require.Equal(t, sentID, ds[0].MessageID)
	require.Equal(t, sentID, ds[1].MessageID)
	require.NotEqual(t, ds[0].ReceiptHandle, ds[1].ReceiptHandle, "a redelivery carries a fresh receipt")
	deletes, bad := s.tap.deletes()
	require.NoError(t, bad)
	require.NotEmpty(t, deletes)
	for _, del := range deletes {
		require.NotEqual(t, http.StatusOK, del.status, "SQS refuses the receipt delete")
		require.Empty(t, del.out.Successful)
	}

	paused, err := fns.UpdateEventSourceMappingWithContext(ctx, &lambda.UpdateEventSourceMappingInput{
		UUID: aws.String(uuid), Enabled: aws.Bool(false),
	})
	require.NoError(t, err)
	require.Equal(t, "Disabling", aws.StringValue(paused.State))
	awaitEvent(t, "Disabled", &passes.change, func() bool {
		got, err := fns.GetEventSourceMappingWithContext(ctx, &lambda.GetEventSourceMappingInput{UUID: aws.String(uuid)})
		return err == nil && aws.StringValue(got.State) == "Disabled"
	})

	_, err = fns.DeleteEventSourceMappingWithContext(ctx, &lambda.DeleteEventSourceMappingInput{UUID: aws.String(uuid)})
	require.NoError(t, err)
	awaitEvent(t, "the mapping removed", &passes.change, func() bool {
		_, err := fns.GetEventSourceMappingWithContext(ctx, &lambda.GetEventSourceMappingInput{UUID: aws.String(uuid)})
		aerr, ok := errors.AsType[awserr.Error](err)
		return ok && aerr.Code() == lambda.ErrCodeResourceNotFoundException
	})
	_, err = producer.DeleteQueueWithContext(ctx, &sqs.DeleteQueueInput{QueueUrl: aws.String(url)})
	require.NoError(t, err)
}

// A mapping held Disabling after a restart refuses the public delete and stays
// Disabling.
func TestESM_SignedDeleteRefusesAMappingHeldDisabling(t *testing.T) {
	ctx := t.Context()
	s := newE2EStack(t)
	inner, err := s.runtime.store(ctx)
	require.NoError(t, err)
	passes := &e2ePasses{esmStore: inner}
	s.runtime.store = func(context.Context) (esmStore, error) { return passes, nil }
	held := eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: "0b1c2d3e-0000-4000-8000-000000000002", AccountID: e2eAccount,
		Region: "ap-southeast-2", FunctionName: "f", EventSourceARN: esmQueueARN, BatchSize: 1,
		State: eventsource.StateDisabling, StateTransitionReason: eventsource.ReasonUserInitiated,
	}
	require.NoError(t, inner.(*eventsource.Store).Create(ctx, held))
	fns := e2eLambda(s.tap, s.endpoint, s.cred)
	s.start(t)
	awaitEvent(t, "the startup inventory", &passes.change, passes.inventoried)
	require.Eventually(t, s.runtime.ready.Load, 60*time.Second, 5*time.Millisecond, "the runtime never became ready for writes")

	_, err = fns.DeleteEventSourceMappingWithContext(ctx, &lambda.DeleteEventSourceMappingInput{UUID: aws.String(held.UUID)})
	var rf awserr.RequestFailure
	require.ErrorAs(t, err, &rf)
	require.Equal(t, http.StatusBadRequest, rf.StatusCode())
	require.Equal(t, lambda.ErrCodeResourceInUseException, rf.Code())

	got, err := fns.GetEventSourceMappingWithContext(ctx, &lambda.GetEventSourceMappingInput{UUID: aws.String(held.UUID)})
	require.NoError(t, err)
	require.Equal(t, "Disabling", aws.StringValue(got.State))
	stored, _, err := inner.Get(ctx, held.UUID)
	require.NoError(t, err)
	require.Equal(t, eventsource.StateDisabling, stored.State)
}
