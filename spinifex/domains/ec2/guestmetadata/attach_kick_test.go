package guestmetadata

import (
	"context"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/stretchr/testify/require"
)

// An ENI attached to a running guest must start a reconcile at once, so a task
// on the new ENI does not wait up to a full tick for its DNS and IMDS listeners.
func TestAttachKicks_AttachEventKicksReconcile(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &IMDSServiceImpl{nc: nc}
	kick := s.attachKicks(ctx)
	require.NoError(t, nc.Flush())

	// Two events before the reconcile drains the channel must not block NATS.
	require.NoError(t, nc.Publish("vpc.eni-hotplug.attached.i-0task", []byte(`{}`)))
	require.NoError(t, nc.Publish("vpc.eni-hotplug.attached.i-0task", []byte(`{}`)))
	require.NoError(t, nc.Flush())

	select {
	case <-kick:
	case <-time.After(5 * time.Second):
		t.Fatal("attach event did not kick the tap reconcile")
	}
}

// Without NATS the service still reconciles on its ticker.
func TestAttachKicks_NoConnReturnsIdleChannel(t *testing.T) {
	t.Parallel()
	s := &IMDSServiceImpl{}
	select {
	case <-s.attachKicks(t.Context()):
		t.Fatal("kick without an attach event")
	default:
	}
}
