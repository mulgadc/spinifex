package accountlifecycle

import (
	"context"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeParameters struct {
	refs    []ssm.ParameterRef
	deleted []string
	err     error
}

func (f *fakeParameters) Parameters(context.Context, string) ([]ssm.ParameterRef, error) {
	return f.refs, nil
}

func (f *fakeParameters) Delete(_ context.Context, account, region, name string) error {
	f.deleted = append(f.deleted, account+" "+region+" "+name)
	return f.err
}

func TestParameterReaperListsAndDeletesPerRegion(t *testing.T) {
	store := &fakeParameters{refs: []ssm.ParameterRef{{Region: "ap-southeast-2", Name: "/app/db"}, {Region: "us-east-1", Name: "plain"}}}
	r := SSMReapers(store)[0]
	assert.Equal(t, StagePlatform, r.Stage())

	found, err := r.List(context.Background(), "111122223333")
	require.NoError(t, err)
	require.Equal(t, []Resource{
		{Kind: "ssm-parameter", ID: "ap-southeast-2//app/db", Detail: "/app/db"},
		{Kind: "ssm-parameter", ID: "us-east-1/plain", Detail: "plain"},
	}, found)

	for _, res := range found {
		require.NoError(t, r.Delete(context.Background(), "111122223333", res, false))
	}
	assert.Equal(t, []string{"111122223333 ap-southeast-2 /app/db", "111122223333 us-east-1 plain"}, store.deleted)
}

func TestParameterReaperTreatsAGoneParameterAsDone(t *testing.T) {
	store := &fakeParameters{err: ssm.ErrParameterNotFound}
	r := SSMReapers(store)[0]
	assert.NoError(t, r.Delete(context.Background(), "111122223333", Resource{Kind: "ssm-parameter", ID: "us-east-1/x"}, false))
	assert.Error(t, r.Delete(context.Background(), "111122223333", Resource{Kind: "ssm-parameter", ID: "noregion"}, false))
}

// A write admitted before the quiesce can land after the platform stage
// drained; the last read finds it and the account record is kept.
func TestFinalRereadKeepsTheAccountForALateParameter(t *testing.T) {
	store := &fakeParameters{}
	accounts := newFakeAccounts()
	engine := quietEngine(accounts, SSMReapers(store)...)
	engine.OnStage = func(_ context.Context, stage StageResult) {
		if stage.Stage == StagePlatform {
			store.refs = []ssm.ParameterRef{{Region: "us-east-1", Name: "/late"}}
		}
	}
	_, err := engine.Teardown(t.Context(), request())
	require.ErrorIs(t, err, ErrResourcesStuck)
	assert.False(t, accounts.deleted)
}
