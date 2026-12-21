package awsapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/queue"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// deletingQueues records the queue each DeleteQueue names.
type deletingQueues struct {
	countingQueues

	deleted []string
	err     error
}

func (q *deletingQueues) DeleteQueue(_ context.Context, account, region, name string) error {
	q.calls++
	q.deleted = append(q.deleted, account+"/"+region+"/"+name)
	return q.err
}

func TestDeleteQueue_AnswersAnEmptyBodyOnceTheOwnerAccepts(t *testing.T) {
	h := newHarness()
	qs := &deletingQueues{}
	w, err := callDeleteQueue(t, h, qs, `{"QueueUrl":"`+testQueueURL+`"}`)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/x-amz-json-1.0", w.Header().Get("Content-Type"))
	assert.Zero(t, w.Body.Len(), "the response has no elements, so no body")
	assert.Equal(t, []string{testAccount + "/" + testRegion + "/q"}, qs.deleted)
	assert.Equal(t, 1, h.authorized)
}

func TestDeleteQueue_RefusesBeforeTheOwner(t *testing.T) {
	for name, tc := range map[string]struct{ body, code string }{
		"no url":       {`{}`, awserrors.ErrorMissingRequiredParameterException},
		"empty url":    {`{"QueueUrl":""}`, awserrors.ErrorMissingRequiredParameterException},
		"other host":   {`{"QueueUrl":"https://elsewhere:9999/` + testAccount + `/q"}`, awserrors.ErrorSQSInvalidAddress},
		"other acct":   {`{"QueueUrl":"` + testEndpoint + `/210987654321/q"}`, awserrors.ErrorSQSInvalidAddress},
		"not an obj":   {`[]`, awserrors.ErrorSerializationException},
		"invalid name": {`{"QueueUrl":"` + testEndpoint + "/" + testAccount + `/bad.name"}`, awserrors.ErrorSQSQueueDoesNotExist},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness()
			qs := &deletingQueues{}
			_, err := callDeleteQueue(t, h, qs, tc.body)
			assert.Equal(t, tc.code, code(t, err))
			assert.Zero(t, qs.calls)
			assert.Zero(t, h.authorized)
		})
	}
}

func TestDeleteQueue_OwnerErrorsKeepTheirMapping(t *testing.T) {
	for owner, want := range map[error]string{
		queue.ErrQueueDoesNotExist: awserrors.ErrorSQSQueueDoesNotExist,
		queue.ErrUnavailable:       awserrors.ErrorServiceUnavailableException,
		errors.New("boom"):         awserrors.ErrorInternalFailure,
	} {
		h := newHarness()
		_, err := callDeleteQueue(t, h, &deletingQueues{err: owner}, `{"QueueUrl":"`+testQueueURL+`"}`)
		assert.Equal(t, want, code(t, err), "owner error %v", owner)
	}
}

func callDeleteQueue(t *testing.T, h *harness, qs *deletingQueues, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	h.owner = qs
	return h.call(t, awsapi.OpDeleteQueue, body)
}

// TestSDK_DeleteQueueLifecycle drives DeleteQueue through the SDK and the
// real queue owner: authorization on the queue ARN, the address check, and a
// queue that is gone from lookup and listing while its name stays reserved.
func TestSDK_DeleteQueueLifecycle(t *testing.T) {
	a := newSDKApp(t)
	c := a.client()
	ctx := context.Background()
	created, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})
	require.NoError(t, err)
	u := created.QueueUrl
	arn := "arn:aws:sqs:" + testRegion + ":" + testAccount + ":jobs"
	_, err = c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: u, MessageBody: aws.String("x")})
	require.NoError(t, err)

	a.as(testAccount, "DeleteQueue")
	_, err = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: u})
	assert.Equal(t, awserrors.ErrorAccessDenied, apiCode(t, err))
	assert.Equal(t, []string{"DeleteQueue " + arn}, a.asked)

	a.as(otherAccount)
	_, err = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: u})
	assert.Equal(t, awserrors.ErrorSQSInvalidAddress, apiCode(t, err))
	var re *awshttp.ResponseError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, http.StatusNotFound, re.HTTPStatusCode(), "the existing address check keeps its status")
	assert.Empty(t, a.asked, "a foreign queue URL is refused before authorization")

	a.as(testAccount)
	_, err = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: u})
	require.NoError(t, err)

	_, err = c.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("jobs")})
	var missing *sqstypes.QueueDoesNotExist
	assert.ErrorAs(t, err, &missing)
	listed, err := c.ListQueues(ctx, &sqs.ListQueuesInput{})
	require.NoError(t, err)
	assert.Empty(t, listed.QueueUrls)
	_, err = c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})
	var recent *sqstypes.QueueDeletedRecently
	assert.ErrorAs(t, err, &recent, "the name stays reserved")
	_, err = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: u})
	assert.NoError(t, err, "a repeat delete inside the window succeeds")
}
