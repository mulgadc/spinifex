//go:build lambdatestlink

// the composed gateway, relay and SQS worker.
//
//test:in-package — runs the unexported poller and test-link executor against
package awsgw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/execution"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	sqsworkerapi "github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi/worker"
	sqsrelay "github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/workerserve"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	stsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sts/awsapi"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/lambda/testlink"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/accountadmission"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
)

const (
	e2eAccount = "123456789012"
	e2eTrust   = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	// e2ePollerPolicy is the queue access AWS documents for an SQS event source.
	e2ePollerPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:ReceiveMessage","sqs:DeleteMessage","sqs:GetQueueAttributes"],"Resource":"` + esmQueueARN + `"}]}`
)

type e2eNoJWKS struct{}

func (e2eNoJWKS) LookupClusterJWKS(context.Context, string, string) ([]byte, bool, error) {
	return nil, false, nil
}

// e2eRelayWorker hands relay work to the worker loop in process, with the
// bounds of the worker's PollWork and CompleteWork actions.
type e2eRelayWorker struct {
	r     *sqsrelay.Relay
	taker sqsrelay.Taker
}

var _ workerserve.Gateway = e2eRelayWorker{}

func (w e2eRelayWorker) PollWork(ctx context.Context) ([]sqsrelay.Work, error) {
	pollCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return w.r.Take(pollCtx, w.taker, 16, 16<<20), nil
}

func (w e2eRelayWorker) CompleteWork(_ context.Context, id string, result []byte) (string, error) {
	var res sqsrelay.Result
	if err := json.Unmarshal(result, &res); err != nil {
		return "", err
	}
	outcome, err := w.r.Complete(w.taker, id, res)
	if err != nil {
		return "", err
	}
	return sqsworkerapi.OutcomeName(outcome), nil
}

// e2eDelivery is one SQS record the guest saw.
type e2eDelivery struct {
	MessageID      string            `json:"messageId"`
	ReceiptHandle  string            `json:"receiptHandle"`
	Body           string            `json:"body"`
	Attributes     map[string]string `json:"attributes"`
	EventSource    string            `json:"eventSource"`
	EventSourceARN string            `json:"eventSourceARN"`
}

// e2eGuest answers at the control socket and records the grant transitions
// the test-link daemon makes. A body starting "fail" is a function error.
type e2eGuest struct {
	grants *execution.Store
	mu     sync.Mutex
	seen   []e2eDelivery
	bad    error
}

func (g *e2eGuest) Exchange(ctx context.Context, req []byte, _ testlink.Credential, _ time.Time) (testlink.Reply, error) {
	var sent testlink.Request
	var event struct{ Records []e2eDelivery }
	err := json.Unmarshal(req, &sent)
	if err == nil {
		err = json.Unmarshal(sent.Payload, &event)
	}
	if err == nil && len(event.Records) != 1 {
		err = fmt.Errorf("event carries %d records", len(event.Records))
	}
	if err == nil {
		err = g.grants.Start(ctx, sent.Grant, sent.Identity())
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.bad = err
		return testlink.Reply{Outcome: testlink.OutcomeRefused, Error: "fixture refused the request"}, nil
	}
	g.seen = append(g.seen, event.Records[0])
	rep := testlink.Reply{Outcome: testlink.OutcomeDone, Payload: []byte(`{"ok":true}`)}
	if strings.HasPrefix(event.Records[0].Body, "fail") {
		rep = testlink.Reply{Outcome: testlink.OutcomeDone, FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"rejected"}`)}
	}
	for _, step := range []func(context.Context, execution.Grant) error{g.grants.Accept, g.grants.Released, g.grants.Stopped} {
		if err := step(ctx, sent.Grant); err != nil {
			g.bad = err
		}
	}
	return rep, nil
}

func (g *e2eGuest) deliveries() ([]e2eDelivery, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]e2eDelivery(nil), g.seen...), g.bad
}

// e2eDelete is one delete call the gateway answered.
type e2eDelete struct {
	target string
	in     sqs.DeleteMessageBatchInput
	out    sqs.DeleteMessageBatchOutput
	status int
	signed bool
}

// e2eTap passes every request to the gateway and keeps its delete calls.
type e2eTap struct {
	h       http.Handler
	mu      sync.Mutex
	deleted []e2eDelete
	bad     error
}

func (t *e2eTap) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target := r.Header.Get("X-Amz-Target")
	if !strings.Contains(target, ".DeleteMessage") {
		t.h.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	d := e2eDelete{target: target, status: rec.Code, signed: r.Header.Get("X-Amz-Security-Token") != ""}
	errIn := json.Unmarshal(body, &d.in)
	errOut := json.Unmarshal(rec.Body.Bytes(), &d.out)
	t.mu.Lock()
	t.deleted = append(t.deleted, d)
	if err := errors.Join(errIn, errOut); err != nil {
		t.bad = err
	}
	t.mu.Unlock()
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (t *e2eTap) deletes() ([]e2eDelete, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]e2eDelete(nil), t.deleted...), t.bad
}

func e2eClient(h http.Handler, endpoint string, cred *credentials.Credentials) *sqs.SQS {
	return sqs.New(session.Must(session.NewSession(&aws.Config{
		Region: aws.String("ap-southeast-2"), Endpoint: aws.String(endpoint), Credentials: cred,
		HTTPClient: &http.Client{Transport: handlerTransport{h: h}}, MaxRetries: aws.Int(0),
	})))
}

// e2eStack is the composed gateway serving SQS and Lambda over the relay, the
// test-link guest, and the mapping poller, which start runs.
type e2eStack struct {
	relay    *sqsrelay.Relay
	tap      *e2eTap
	endpoint string
	store    *eventsource.Store
	runtime  *esmRuntime
	guest    *e2eGuest
	deps     awsapi.Deps
	rec      function.Record
	iam      *iamdomain.IAMServiceImpl
	// cred signs as the producer, which may call every SQS and Lambda action.
	cred *credentials.Credentials
}

func newE2EStack(t *testing.T) *e2eStack {
	t.Helper()
	ctx := t.Context()
	_, nc, js := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	iamSvc, err := iamdomain.NewIAMServiceImpl(ctx, nc, masterKey)
	require.NoError(t, err)
	stsSvc, err := stsdomain.NewSTSServiceImpl(ctx, nc, iamSvc, masterKey, e2eNoJWKS{})
	require.NoError(t, err)
	accounts, err := js.KeyValue(ctx, iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: e2eAccount, AccountName: "esm", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = accounts.Put(ctx, e2eAccount, acct)
	require.NoError(t, err)

	fn := activeMeta{}
	rec, _, err := fn.Get(ctx, e2eAccount, "ap-southeast-2", "f")
	require.NoError(t, err)
	role, err := iamSvc.CreateRole(e2eAccount, &iam.CreateRoleInput{
		RoleName: aws.String("fn-exec"), AssumeRolePolicyDocument: aws.String(e2eTrust),
	})
	require.NoError(t, err)
	require.Equal(t, rec.Role, aws.StringValue(role.Role.Arn), "the function stores the exact role ARN")
	_, err = iamSvc.PutRolePolicy(e2eAccount, &iam.PutRolePolicyInput{
		RoleName: aws.String("fn-exec"), PolicyName: aws.String("sqs-poller"), PolicyDocument: aws.String(e2ePollerPolicy),
	})
	require.NoError(t, err)
	_, err = iamSvc.CreateUser(e2eAccount, &iam.CreateUserInput{UserName: aws.String("producer")})
	require.NoError(t, err)
	_, err = iamSvc.PutUserPolicy(e2eAccount, &iam.PutUserPolicyInput{
		UserName: aws.String("producer"), PolicyName: aws.String("sqs-lambda"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:*","lambda:*"],"Resource":"*"}]}`),
	})
	require.NoError(t, err)
	key, err := iamSvc.CreateAccessKey(e2eAccount, &iam.CreateAccessKeyInput{UserName: aws.String("producer")})
	require.NoError(t, err)

	store, err := eventsource.Open(ctx, js)
	require.NoError(t, err)
	grants := grantStore(t)
	guest := &e2eGuest{grants: grants}
	exec := &testLinkExecutor{Control: guest, RequestLimit: 1 << 20, Sessions: stsSvc, Node: "node1", ImageDigest: testImageDigest,
		Codes:  func(context.Context) (codePresigner, error) { return fakePresigner{}, nil },
		Grants: func(context.Context) (grantIssuer, error) { return grants, nil },
	}
	r := newESMRuntime(func(context.Context) (*eventsource.Store, error) { return store, nil }, stsSvc, "ap-southeast-2")
	r.interval = 20 * time.Millisecond
	r.backoff = 10 * time.Millisecond
	deps := awsapi.Deps{Meta: fn, Exec: exec, Sources: r.sources(),
		Mappings: func(context.Context) (awsapi.MappingStore, error) { return store, nil }}

	relay := &sqsrelay.Relay{}
	const host, port = "localhost", "9999"
	gw, err := composeGateway(gatewayInputs{
		Region:       "ap-southeast-2",
		NATS:         nc,
		IAM:          iamSvc,
		Credentials:  credverify.New(iamSvc, stsSvc),
		Admission:    accountadmission.New(iamSvc),
		PublicRoutes: PublicRoutes(nil, nil, nil),
		PreAuth:      []dispatch.PreAuth{stsawsapi.NewPreAuth(stsawsapi.Deps{STS: stsSvc, IAM: iamSvc})},
	}, append(sqsRegistrations(relay, host, port), lambdaTestRoutes(awsapi.NewRegistration(deps))...)...)
	require.NoError(t, err)
	gw.DisableLogging = true
	return &e2eStack{relay: relay, tap: &e2eTap{h: gw.SetupRoutes()}, endpoint: sqsEndpoint(host, port),
		store: store, runtime: r, guest: guest, deps: deps, rec: rec, iam: iamSvc,
		cred: credentials.NewStaticCredentials(aws.StringValue(key.AccessKey.AccessKeyId), aws.StringValue(key.AccessKey.SecretAccessKey), "")}
}

// start runs the poller against the composed gateway until the test ends.
func (s *e2eStack) start(t *testing.T) {
	runCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	s.runtime.start(runCtx, s.tap, s.deps, s.endpoint)
}

// createQueue creates name with a visibility timeout of the function timeout,
// retrying until the worker serves the first call.
func (s *e2eStack) createQueue(t *testing.T, producer *sqs.SQS, name string) string {
	t.Helper()
	var url string
	require.Eventually(t, func() bool {
		out, err := producer.CreateQueueWithContext(t.Context(), &sqs.CreateQueueInput{QueueName: aws.String(name),
			Attributes: map[string]*string{sqs.QueueAttributeNameVisibilityTimeout: aws.String(fmt.Sprint(s.rec.Timeout))}})
		if err != nil {
			return false
		}
		url = aws.StringValue(out.QueueUrl)
		return true
	}, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, s.endpoint+"/"+e2eAccount+"/"+name, url)
	return url
}

// The poller signs as the execution role through the composed gateway to the
// relay and SQS worker. A handled message is deleted and stays gone; a failed
// one is delivered again and never deleted. The queue is then deleted.
func TestESM_SQSWorkerDeletesOnSuccessAndRedeliversOnFailure(t *testing.T) {
	ctx := t.Context()
	s := newE2EStack(t)
	relay, tap, guest, store, rec := s.relay, s.tap, s.guest, s.store, s.rec

	_, _, workerJS := testutil.StartTestJetStream(t)
	startE2EWorker(t, relay, workerJS)

	producer := e2eClient(tap, s.endpoint, s.cred)
	url := s.createQueue(t, producer, "in")
	okSent, err := producer.SendMessageWithContext(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(url), MessageBody: aws.String("ok-7c1d")})
	require.NoError(t, err)
	failSent, err := producer.SendMessageWithContext(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(url), MessageBody: aws.String("fail-2e9b")})
	require.NoError(t, err)
	okID, failID := aws.StringValue(okSent.MessageId), aws.StringValue(failSent.MessageId)

	s.start(t)

	m := esmMapping("u-e2e")
	m.BatchSize = 1
	require.NoError(t, store.Create(ctx, m))

	// Both outcomes are seen: the failed message at least twice.
	byID := func(ds []e2eDelivery, id string) []e2eDelivery {
		var out []e2eDelivery
		for _, d := range ds {
			if d.MessageID == id {
				out = append(out, d)
			}
		}
		return out
	}
	require.Eventually(t, func() bool {
		ds, _ := guest.deliveries()
		return len(byID(ds, okID)) >= 1 && len(byID(ds, failID)) >= 2
	}, 60*time.Second, 20*time.Millisecond)

	// Deleting the mapping stops its worker before the record is removed.
	cur, rev, err := store.Get(ctx, m.UUID)
	require.NoError(t, err)
	cur.State = eventsource.StateDeleting
	_, err = store.Update(ctx, cur, rev)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, _, err := store.Get(ctx, m.UUID)
		return errors.Is(err, eventsource.ErrNotFound)
	}, 10*time.Second, 20*time.Millisecond)
	stopped := time.Now()

	ds, bad := guest.deliveries()
	require.NoError(t, bad)
	oks, fails := byID(ds, okID), byID(ds, failID)
	require.Len(t, oks, 1, "a handled message is invoked once")
	require.Equal(t, "ok-7c1d", oks[0].Body)
	require.Equal(t, "fail-2e9b", fails[0].Body)
	for _, d := range append(oks, fails...) {
		require.Equal(t, "aws:sqs", d.EventSource)
		require.Equal(t, esmQueueARN, d.EventSourceARN)
	}
	require.Equal(t, "1", fails[0].Attributes["ApproximateReceiveCount"])
	require.Equal(t, "2", fails[1].Attributes["ApproximateReceiveCount"])
	require.NotEqual(t, fails[0].ReceiptHandle, fails[1].ReceiptHandle, "a redelivery carries a fresh receipt")

	// The only delete is the poller's, for exactly the handled receipt, and it succeeded.
	deletes, bad := tap.deletes()
	require.NoError(t, bad)
	require.Len(t, deletes, 1)
	del := deletes[0]
	require.True(t, strings.HasSuffix(del.target, ".DeleteMessageBatch"), del.target)
	require.True(t, del.signed, "the delete is signed with the role session")
	require.Equal(t, http.StatusOK, del.status)
	require.Equal(t, url, aws.StringValue(del.in.QueueUrl))
	require.Len(t, del.in.Entries, 1)
	require.Equal(t, oks[0].ReceiptHandle, aws.StringValue(del.in.Entries[0].ReceiptHandle))
	require.Len(t, del.out.Successful, 1)
	require.Equal(t, aws.StringValue(del.in.Entries[0].Id), aws.StringValue(del.out.Successful[0].Id))
	require.Empty(t, del.out.Failed)

	// Once a visibility timeout has passed, only the failed message is on the
	// queue. A receive right after the stop can answer ServiceUnavailable.
	vis := time.Duration(rec.Timeout) * time.Second
	seen := map[string]int{}
	unavailable := 0
	deadline := time.Now().Add(3*vis + 10*time.Second)
	for seen[failID] == 0 || time.Since(stopped) <= vis {
		require.True(t, time.Now().Before(deadline), "the failed message was not received again")
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		got, err := producer.ReceiveMessageWithContext(rctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(url),
			MaxNumberOfMessages: aws.Int64(10), WaitTimeSeconds: aws.Int64(1), VisibilityTimeout: aws.Int64(0)})
		cancel()
		if aerr, ok := errors.AsType[awserr.Error](err); ok && aerr.Code() == "ServiceUnavailable" {
			unavailable++
			continue
		}
		require.NoError(t, err)
		for _, msg := range got.Messages {
			seen[aws.StringValue(msg.MessageId)]++
		}
	}
	t.Logf("receives answered ServiceUnavailable after the stop: %d", unavailable)
	require.Zero(t, seen[okID], "the handled message came back")

	// The queue becomes absent from lookup immediately. Its name stays reserved.
	_, err = producer.DeleteQueueWithContext(ctx, &sqs.DeleteQueueInput{QueueUrl: aws.String(url)})
	require.NoError(t, err)
	_, err = producer.GetQueueUrlWithContext(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("in")})
	aerr, ok := errors.AsType[awserr.Error](err)
	require.True(t, ok, "GetQueueUrl after DeleteQueue: %v", err)
	require.Equal(t, sqs.ErrCodeQueueDoesNotExist, aerr.Code())
	_, err = producer.CreateQueueWithContext(ctx, &sqs.CreateQueueInput{QueueName: aws.String("in")})
	aerr, ok = errors.AsType[awserr.Error](err)
	require.True(t, ok, "CreateQueue after DeleteQueue: %v", err)
	require.Equal(t, sqs.ErrCodeQueueDeletedRecently, aerr.Code())
}

// startE2EWorker runs the real worker loop and owners on js, a store apart
// from the gateway's platform JetStream.
func startE2EWorker(t *testing.T, r *sqsrelay.Relay, js jetstream.JetStream) {
	t.Helper()
	startE2EGateway(t, e2eRelayWorker{r: r, taker: e2eTaker}, js)
}

// e2eTaker is the identity of the test-owned SQS worker.
var e2eTaker = sqsrelay.Taker{InstanceID: "i-0123456789abcdef0", Generation: 1, ClaimID: "claim-0001"}

// startE2EGateway runs the real worker loop against gw.
func startE2EGateway(t *testing.T, gw workerserve.Gateway, js jetstream.JetStream) {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = workerserve.Run(ctx, gw, js, key, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
}
