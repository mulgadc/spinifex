package admin

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	operatorv1 "github.com/mulgadc/spinifex/contracts/operator/v1"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockedListing holds every object listing until the test releases it.
type blockedListing struct {
	objectstore.ObjectStore

	release chan struct{}
	lists   atomic.Int32
}

func (b *blockedListing) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	b.lists.Add(1)
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.ObjectStore.ListObjectsV2(ctx, in)
}

// previewCluster runs real migration processes over an object store whose
// listing blocks, and counts every terminate command on the bus.
type previewCluster struct {
	*migrationCluster

	gw         Deps
	account    string
	store      *run.Store
	kv         jetstream.KeyValue
	listing    *blockedListing
	terminates atomic.Int32
}

func newPreviewCluster(t *testing.T) *previewCluster {
	t.Helper()
	memory := objectstore.NewMemoryObjectStore()
	listing := &blockedListing{ObjectStore: memory, release: make(chan struct{})}
	t.Cleanup(func() { close(listing.release) })
	m := newMigrationCluster([]string{"node-1"}, false)
	m.objects = listing
	c := &previewCluster{migrationCluster: m, listing: listing}
	c.gw = newDeleteAccountCluster(t, m.serve)
	c.account = newTenantAccount(t, c.gw, "tenant@example.com").AccountID

	spy, err := nats.Connect(m.url)
	require.NoError(t, err)
	t.Cleanup(spy.Close)
	_, err = spy.Subscribe(accountlifecyclev1.TerminateSubject(migrationv1.Declaration().Name), func(*nats.Msg) { c.terminates.Add(1) })
	require.NoError(t, err)
	require.NoError(t, spy.Flush())

	c.kv, err = m.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err)
	c.store = &run.Store{KV: c.kv, Objects: memory, Bucket: "platform"}
	require.NoError(t, c.store.CreateMigration(t.Context(), &run.Migration{MigrationID: "mig-1", AccountID: c.account,
		AssessmentID: "asmt-1", ConnectionID: "conn-1", Status: run.StatusRunning, Phase: run.PhaseCopy,
		Principal: &run.Principal{AccountID: c.account, PrincipalType: "user", UserName: "u"}, Applied: []run.AppliedResource{}}))
	return c
}

// preview runs a signed dry run and returns the migration participant's report.
func (c *previewCluster) preview(t *testing.T) map[string]accountlifecyclev1.ClassReport {
	t.Helper()
	body, err := json.Marshal(operatorv1.DeleteAccountRequest{AccountID: c.account, DryRun: true})
	require.NoError(t, err)
	output, err := c.gw.deleteAccount(t.Context(), body)
	require.NoError(t, err)
	response, ok := output.(*DeleteAccountResponse)
	require.True(t, ok)
	require.NotNil(t, response.Inventory)
	require.Len(t, response.Inventory.Participants, 1)
	p := response.Inventory.Participants[0]
	assert.Equal(t, migrationv1.Declaration().Name, p.Participant)
	assert.False(t, p.Clean)
	out := map[string]accountlifecyclev1.ClassReport{}
	for _, r := range p.Classes {
		out[r.Class] = r
	}
	return out
}

// untouched checks that the preview sent no terminate, started no listing,
// sealed nothing and left the account and its record as they were.
func (c *previewCluster) untouched(t *testing.T) {
	t.Helper()
	assert.Zero(t, c.terminates.Load(), "no terminate command")
	assert.Zero(t, c.listing.lists.Load(), "no object listing started")
	stored, err := c.gw.IAM.GetAccount(c.account)
	require.NoError(t, err)
	assert.Equal(t, iamdomain.AccountStatusActive, stored.Status)
	rec, err := c.store.GetMigration(t.Context(), c.account, "mig-1")
	require.NoError(t, err)
	assert.False(t, rec.DeleteRequested)
}

// A signed preview of an account that holds only a migration shows the
// counts the owner can read in a bound, and the artifact class as incomplete
// while the object store holds every listing.
func TestASignedPreviewShowsTheMigrationCountsAndStartsNoScan(t *testing.T) {
	c := newPreviewCluster(t)
	start := time.Now()
	classes := c.preview(t)
	assert.Less(t, time.Since(start), 10*time.Second)

	assert.Equal(t, accountlifecyclev1.StatusClean, classes[migrationv1.ClassConnection].Status)
	assert.Equal(t, accountlifecyclev1.StatusClean, classes[migrationv1.ClassAssessment].Status)
	assert.Equal(t, accountlifecyclev1.StatusPresent, classes[migrationv1.ClassMigration].Status)
	assert.Positive(t, classes[migrationv1.ClassMigration].Remaining)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassArtifact, Status: accountlifecyclev1.StatusIncomplete,
		Reasons: []string{accountlifecyclev1.ReasonScanRequired}}, classes[migrationv1.ClassArtifact])
	c.untouched(t)
	_, err := c.kv.Get(t.Context(), accounttermination.SealKey(c.account))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "the preview seals nothing")
}

// A count the preview cannot know is incomplete: a job token does not show
// which job it holds, and a sealed account's sessions need the census.
func TestASignedPreviewReportsAnUnknownCountAsIncomplete(t *testing.T) {
	c := newPreviewCluster(t)
	known := c.preview(t)[migrationv1.ClassMigration].Remaining

	_, err := c.kv.Put(t.Context(), "jobtoken."+c.account+".0123456789abcdef", []byte("{}"))
	require.NoError(t, err)
	classes := c.preview(t)
	for _, class := range []string{migrationv1.ClassAssessment, migrationv1.ClassMigration} {
		assert.Equal(t, accountlifecyclev1.StatusIncomplete, classes[class].Status, class)
		assert.Equal(t, []string{accountlifecyclev1.ReasonScanRequired}, classes[class].Reasons, class)
	}
	assert.Equal(t, known, classes[migrationv1.ClassMigration].Remaining, "the token is not counted")
	require.NoError(t, c.kv.Delete(t.Context(), "jobtoken."+c.account+".0123456789abcdef"))

	_, err = c.kv.Put(t.Context(), accounttermination.SealKey(c.account), []byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: known,
		Status: accountlifecyclev1.StatusIncomplete, Reasons: []string{accountlifecyclev1.ReasonScanRequired}},
		c.preview(t)[migrationv1.ClassMigration])
	c.untouched(t)
}
