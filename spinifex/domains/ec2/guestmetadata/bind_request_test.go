package guestmetadata

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/stretchr/testify/require"
)

// The daemon's attach waits for this reply, so it must come only after a
// reconcile pass has bound the new tap's DNS and IMDS listeners.
func TestBindRequests_ReplyFollowsReconcile(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &IMDSServiceImpl{nc: nc}
	s.ServeBindRequests("node-a")
	bind := s.bindRequests(ctx)
	require.NoError(t, nc.Flush())

	var reconciled atomic.Bool
	go func() {
		done := <-bind
		reconciled.Store(true)
		close(done)
	}()

	_, err := nc.Request(BindSubject("node-a"), nil, 5*time.Second)
	require.NoError(t, err, "bind request on this node's subject")
	require.True(t, reconciled.Load(), "reply sent before the reconcile pass")
}

// A request for another node's subject must not reach this node's vpcd.
func TestBindRequests_OtherNodeNotAnswered(t *testing.T) {
	t.Parallel()
	_, nc := testutil.StartTestNATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s := &IMDSServiceImpl{nc: nc}
	s.ServeBindRequests("node-a")
	_ = s.bindRequests(ctx)
	require.NoError(t, nc.Flush())

	_, err := nc.Request(BindSubject("node-b"), nil, 200*time.Millisecond)
	require.Error(t, err, "node-b has no responder")
}
