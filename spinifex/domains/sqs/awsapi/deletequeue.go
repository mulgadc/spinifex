package awsapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

const actionDeleteQueue = "DeleteQueue"

type deleteQueueInput struct {
	QueueURL *string `json:"QueueUrl"`
}

// deleteQueue records a queue's deletion in the caller's account and answers
// once the intent is durable; its messages are removed in the background.
func deleteQueue(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in deleteQueueInput
	if err := decode(body, &in); err != nil {
		return err
	}
	if in.QueueURL == nil || *in.QueueURL == "" {
		return missing("QueueUrl")
	}
	name, err := parseQueueURL(d, inv, *in.QueueURL)
	if err != nil {
		return err
	}
	if err := authorize(inv, actionDeleteQueue, queueARN(inv, name)); err != nil {
		return err
	}
	if d.Queues == nil || d.Endpoint == "" {
		return errors.New(awserrors.ErrorServiceUnavailableException)
	}
	ctx := inv.Request.Context()
	if err := d.Queues.DeleteQueue(ctx, inv.AccountID, inv.Region, name); err != nil {
		slog.DebugContext(ctx, "SQS DeleteQueue failed", "sqs.queue_name", name, "cloud.account.id", inv.AccountID, "err", err)
		return ownerError(err)
	}
	return writeEmpty(w)
}
