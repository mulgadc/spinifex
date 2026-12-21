package vector

import (
	"context"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const storeInstanceArn = "arn:aws:rds:us-east-1:111111111111:db:kb-db"

// policyFake allows only the named actions on the store instance and records
// every check it answers.
type policyFake struct {
	allowed map[string]bool
	asked   []string
}

func allowOnly(actions ...string) *policyFake {
	f := &policyFake{allowed: map[string]bool{}}
	for _, a := range actions {
		f.allowed[a] = true
	}
	return f
}

func (f *policyFake) authorize(_ context.Context, accountID, roleArn, action, resource string) error {
	f.asked = append(f.asked, action+" "+resource)
	if accountID != agentAccount || roleArn != agentRoleArn {
		return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "wrong principal")
	}
	if !f.allowed[action] {
		return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "denied %s", action)
	}
	return nil
}

func TestAgentBackend_EachOperationNeedsItsActionsAndSendsNothingOnDeny(t *testing.T) {
	t.Parallel()
	rows := []VectorRow{{Embedding: []float32{1, 2, 3}, Chunk: "alpha"}}
	operations := []struct {
		name   string
		action string
		run    func(VectorBackend) error
	}{
		{"write", ActionBatchExecuteStatement, func(b VectorBackend) error {
			return b.ReplaceDocument(context.Background(), agentAccount, agentIndex, "ds-1", "docs/a.txt", rows)
		}},
		{"remove", ActionExecuteStatement, func(b VectorBackend) error {
			_, _, err := b.RemoveDataSource(context.Background(), agentAccount, agentIndex, "ds-1", 10)
			return err
		}},
		{"query", ActionExecuteStatement, func(b VectorBackend) error {
			_, err := b.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 3, nil)
			return err
		}},
	}
	for _, op := range operations {
		for _, missing := range []string{ActionDescribeDBInstances, op.action} {
			t.Run(op.name+" without "+missing, func(t *testing.T) {
				t.Parallel()
				granted := []string{ActionDescribeDBInstances, op.action}
				policy := allowOnly(granted...)
				delete(policy.allowed, missing)
				backend, agent := newAgentBackendWithAuthorizer(t, customerRecord(), policy.authorize)

				err := op.run(backend)

				require.Error(t, err)
				assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
				assert.Zero(t, agent.calls(), "nothing reaches the agent on a denial")
			})
		}
		t.Run(op.name+" with its actions", func(t *testing.T) {
			t.Parallel()
			policy := allowOnly(ActionDescribeDBInstances, op.action)
			backend, agent := newAgentBackendWithAuthorizer(t, customerRecord(), policy.authorize)

			require.NoError(t, op.run(backend))

			assert.Equal(t, 1, agent.calls())
			assert.Equal(t, []string{
				ActionDescribeDBInstances + " " + storeInstanceArn,
				op.action + " " + storeInstanceArn,
			}, policy.asked)
		})
	}
}

func TestAgentBackend_ANilAuthorizerDeniesEveryOperation(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendWithAuthorizer(t, customerRecord(), nil)

	_, _, removeErr := backend.RemoveDataSource(context.Background(), agentAccount, agentIndex, "ds-1", 10)
	_, queryErr := backend.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 3, nil)
	writeErr := backend.ReplaceDocument(context.Background(), agentAccount, agentIndex, "ds-1", "k", nil)

	for _, err := range []error{removeErr, queryErr, writeErr} {
		require.Error(t, err)
		assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
	}
	assert.Zero(t, agent.calls())
}
