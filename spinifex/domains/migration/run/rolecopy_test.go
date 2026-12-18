package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsv1 "github.com/aws/aws-sdk-go/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

// fakeRoles is the in-process STS issuer of passed-role sessions. Like the
// real one, it runs check after the session exists and removes the session
// when check refuses.
type fakeRoles struct {
	mu    sync.Mutex
	clock *clock
	// err fails the next issue before any session exists.
	err error
	// beforeCheck runs after the session exists and before check.
	beforeCheck func()
	// deny lists the actions that the role's policy does not allow.
	deny     map[string]bool
	sessions map[string]*fakeRoleSession
	issued   int
	checks   int
	given    int
	revoked  []string
	// hang blocks each revoke until it is closed, whatever its context says.
	hang chan struct{}
	// revokeErr fails each revoke by epoch; onRevoke sees each one first.
	revokeErr error
	onRevoke  func(epoch int64)
}

type fakeRoleSession struct {
	jobID string
	epoch int64
	live  bool
}

var _ RoleSessions = (*fakeRoles)(nil)

func newFakeRoles(c *clock) *fakeRoles {
	return &fakeRoles{clock: c, deny: map[string]bool{}, sessions: map[string]*fakeRoleSession{}}
}

func (f *fakeRoles) IssueRoleSession(ctx context.Context, _ string, _ RoleBinding, jobID string, epoch int64, check func(context.Context) error) (*v1sts.Credentials, error) {
	f.mu.Lock()
	if f.err != nil {
		err := f.err
		f.mu.Unlock()
		return nil, err
	}
	f.issued++
	akid := fmt.Sprintf("ASIAROLE%d", f.issued)
	f.sessions[akid] = &fakeRoleSession{jobID: jobID, epoch: epoch, live: true}
	hook := f.beforeCheck
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	err := check(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	if err != nil {
		f.sessions[akid].live = false
		return nil, err
	}
	f.given++
	return &v1sts.Credentials{AccessKeyId: awsv1.String(akid), SecretAccessKey: awsv1.String("s"), SessionToken: awsv1.String("t"),
		Expiration: awsv1.Time(f.clock.Now().Add(15 * time.Minute))}, nil
}

func (f *fakeRoles) RevokeRoleSessions(_ context.Context, accountID, jobID string, epoch int64) error {
	if f.hang != nil {
		<-f.hang
	}
	f.mu.Lock()
	on, rerr := f.onRevoke, f.revokeErr
	f.mu.Unlock()
	if on != nil {
		on(epoch)
	}
	if rerr != nil {
		return rerr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, fmt.Sprintf("%s/%s/%d", accountID, jobID, epoch))
	for _, s := range f.sessions {
		if s.jobID == jobID && s.epoch == epoch {
			s.live = false
		}
	}
	return nil
}

// authorize is the gateway's answer to a call signed with akid. A key that
// is not a role session is the caller's, which these tests allow.
func (f *fakeRoles) authorize(akid, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[akid]
	if !ok {
		return nil
	}
	if !s.live {
		return &smithy.GenericAPIError{Code: "InvalidClientTokenId"}
	}
	if f.deny[action] {
		return &smithy.GenericAPIError{Code: "UnauthorizedOperation"}
	}
	return nil
}

// givenOut counts the sessions that an issue returned to the copy.
func (f *fakeRoles) givenOut() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.given
}

func (f *fakeRoles) revokes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

func (f *fakeRoles) set(fn func(*fakeRoles)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (h *harness) bound(m *Migration) {
	m.Role = &RoleBinding{RoleARN: "arn:aws:iam::" + testAccount + ":role/migration", RoleID: "AROAMIGRATION", SessionName: "spinifex-" + testMigID}
}

func newBoundHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.roles = newFakeRoles(h.clock)
	h.request(h.bound)
	return h
}

// targetEffects counts every write to the Spinifex account.
func (h *harness) targetEffects() int {
	h.loc.mu.Lock()
	n := h.loc.snapCount + h.loc.registered + len(h.loc.objects)
	h.loc.mu.Unlock()
	return n + h.vols.createdCount() + h.exp.publishes()
}

func (h *harness) signers() []string {
	h.loc.mu.Lock()
	defer h.loc.mu.Unlock()
	return append([]string(nil), h.loc.signers...)
}

const revokedEpoch1 = testAccount + "/" + testMigID + "/1"

func TestBoundCopyOfAnOldEpochIsRefusedWithNoTargetEffect(t *testing.T) {
	h := newBoundHarness(t)
	// Another executor takes the claim while the session is being issued.
	h.roles.beforeCheck = func() {
		_, err := h.store.UpdateMigration(context.Background(), testAccount, testMigID, func(m *Migration) error {
			m.ClaimNode, m.ClaimEpoch = "node-b", m.ClaimEpoch+1
			return nil
		})
		require.NoError(t, err)
	}
	h.executor("node-a").Scan(t.Context())

	assert.Equal(t, 0, h.roles.givenOut(), "no session of the old epoch is given out")
	assert.Equal(t, 0, h.targetEffects())
	assert.Equal(t, 0, h.aws.snapshotCalls(), "the copy did not start")
	m := h.record()
	assert.Equal(t, "node-b", m.ClaimNode)
	assert.NotEqual(t, StatusFailed, m.Status)
	assert.Equal(t, []string{revokedEpoch1}, h.roles.revokes())
}

// The check that releases a session reads the claim at the leader, so a
// holder whose epoch is old gets no session even before its watch sees it.
func TestRoleCheckRefusesAnOldEpoch(t *testing.T) {
	h := newBoundHarness(t)
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.CopyState, m.ClaimNode, m.ClaimEpoch = CopyClaimed, "node-b", 2
		return nil
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	old := &task{e: h.executor("node-a"), base: t.Context(), ctx: ctx, cancel: cancel, accountID: testAccount, id: testMigID,
		node: "node-a", epoch: 1, m: h.record()}

	require.ErrorIs(t, old.roleCheck(ctx), errLostClaim)
	current := &task{e: h.executor("node-b"), base: t.Context(), ctx: t.Context(), cancel: func(error) {}, accountID: testAccount,
		id: testMigID, node: "node-b", epoch: 2, m: h.record()}
	require.NoError(t, current.roleCheck(t.Context()))
}

func TestBoundCopyWithTheIssuerDownStaysRetryable(t *testing.T) {
	cases := map[string]func(h *harness, ex *Executor){
		"issuer outage": func(h *harness, _ *Executor) { h.roles.err = errors.New("nats: timeout") },
		"no issuer":     func(_ *harness, ex *Executor) { ex.Roles = nil },
	}
	for name, breakIssuer := range cases {
		t.Run(name, func(t *testing.T) {
			h := newBoundHarness(t)
			ex := h.executor("node-a")
			breakIssuer(h, ex)
			ex.Scan(t.Context())

			assert.Equal(t, 0, h.targetEffects())
			assert.Equal(t, int64(0), h.continued.Load(), "a bound job never acts as the caller")
			m := h.record()
			assert.Equal(t, CopyClaimed, m.CopyState, "the job is not failed")
			assert.NotEqual(t, StatusFailed, m.Status)
			assert.Contains(t, m.StatusMessage, "session is not available")

			// The claim ends and a node whose issuer works copies the job.
			h.roles.set(func(f *fakeRoles) { f.err = nil })
			h.expire()
			h.executor("node-b").Scan(t.Context())
			m = h.record()
			require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
			assert.Equal(t, 2, h.vols.createdCount())
		})
	}
}

func TestBoundCopyDeniedRoleCreatesNoVolume(t *testing.T) {
	h := newBoundHarness(t)
	h.roles.deny["ec2:CreateVolume"] = true
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Contains(t, m.StatusMessage, "UnauthorizedOperation")
	assert.Equal(t, 0, h.vols.createdCount())
	assert.Equal(t, int64(0), h.continued.Load())
	for _, k := range h.signers() {
		assert.True(t, strings.HasPrefix(k, "ASIAROLE"), "target call signed with %s", k)
	}
	assert.Equal(t, []string{revokedEpoch1}, h.roles.revokes())
}

func TestBoundCopyReadsTheSourceWithTheAWSConnection(t *testing.T) {
	h := newBoundHarness(t)
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, 2, h.aws.snapshotCalls(), "the source snapshots are made in AWS")
	h.aws.mu.Lock()
	opened := append([]connect.Record(nil), h.aws.opened...)
	h.aws.mu.Unlock()
	require.Len(t, opened, 1)
	assert.Equal(t, "arn:aws:iam::1:role/data", opened[0].DataRoleARN)
	for _, v := range m.Volumes {
		h.wantSourceContent(v.TargetVolumeID)
	}
	signers := h.signers()
	require.NotEmpty(t, signers)
	for _, k := range signers {
		assert.True(t, strings.HasPrefix(k, "ASIAROLE"), "target call signed with %s", k)
	}
	assert.Equal(t, int64(0), h.continued.Load())
}

func TestBoundCopyFailureRetainsTheTargetData(t *testing.T) {
	h := newBoundHarness(t)
	h.roles.deny["ec2:RegisterImage"] = true
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyFailed, m.CopyState)
	assert.Contains(t, m.StatusMessage, "UnauthorizedOperation")
	assert.Equal(t, 2, h.vols.createdCount())
	for _, v := range m.Volumes {
		require.NotEmpty(t, v.TargetVolumeID)
		assert.Equal(t, "available", h.vols.state(v.TargetVolumeID), "the written volume stays")
		h.wantSourceContent(v.TargetVolumeID)
	}
	assert.Equal(t, []string{revokedEpoch1}, h.roles.revokes())
}

// onFirstWrite runs fn once, inside the first block write of the copy.
func (h *harness) onFirstWrite(fn func()) {
	var once sync.Once
	h.exp.onWrite = func(string, int) { once.Do(fn) }
}

// issuedKey is the access key of the first session the copy was issued.
const issuedKey = "ASIAROLE1"

func TestBoundCopyStopRevokesTheEpoch(t *testing.T) {
	cases := map[string]func(m *Migration){
		"delete request": func(m *Migration) { m.DeleteRequested = true },
		"claim loss":     func(m *Migration) { m.ClaimNode, m.ClaimEpoch = "node-b", m.ClaimEpoch+1 },
	}
	for name, stop := range cases {
		t.Run(name, func(t *testing.T) {
			h := newBoundHarness(t)
			h.plan.CopyPlan = h.plan.CopyPlan[:1]
			h.onFirstWrite(func() {
				_, err := h.store.UpdateMigration(context.Background(), testAccount, testMigID, func(m *Migration) error {
					stop(m)
					return nil
				})
				require.NoError(t, err)
			})
			h.executor("node-a").Scan(t.Context())

			assert.Equal(t, []string{revokedEpoch1}, h.roles.revokes())
			// A call signed with the revoked session fails.
			c := signedLocal{fakeLocal: h.loc, roles: h.roles, lc: localCredentials{cred: aws.Credentials{AccessKeyID: issuedKey, SecretAccessKey: "s", SessionToken: "t"}}}
			_, err := c.CreateSnapshot(t.Context(), nil)
			var ae smithy.APIError
			require.ErrorAs(t, err, &ae)
			assert.Equal(t, "InvalidClientTokenId", ae.ErrorCode())
		})
	}
}

func TestBoundCopyRenewalRunsTheFullCheck(t *testing.T) {
	cases := map[string]struct {
		refuse func(h *harness)
		want   string
		failed bool
	}{
		"role refused": {
			refuse: func(h *harness) {
				h.roles.set(func(f *fakeRoles) { f.err = fmt.Errorf("%w: AccessDenied", ErrRoleRefused) })
			},
			want: "passed role was refused", failed: true,
		},
		"account sealed": {
			refuse: func(h *harness) {
				_, err := h.kv.Put(context.Background(), accounttermination.SealKey(testAccount), []byte("{}"))
				require.NoError(t, err)
			},
			want: "account is sealed",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newBoundHarness(t)
			h.plan.CopyPlan = h.plan.CopyPlan[:1]
			var writesAtRefusal int
			h.onFirstWrite(func() {
				h.clock.Advance(15*time.Minute - roleRenewBefore + time.Second)
				tc.refuse(h)
				writesAtRefusal = h.exp.writes()
			})
			h.executor("node-a").Scan(t.Context())

			assert.Equal(t, writesAtRefusal, h.exp.writes(), "no block is written after the refused renewal")
			assert.Equal(t, 0, h.loc.registeredCount())
			assert.Equal(t, []string{revokedEpoch1}, h.roles.revokes())
			m := h.record()
			assert.Contains(t, m.StatusMessage, tc.want, "the job says why")
			assert.Equal(t, tc.failed, m.CopyState == CopyFailed, m.CopyState)
		})
	}
}

func TestBoundCopyRenewsBeforeTheSessionEnds(t *testing.T) {
	h := newBoundHarness(t)
	h.plan.CopyPlan = h.plan.CopyPlan[:1]
	h.onFirstWrite(func() { h.clock.Advance(15*time.Minute - roleRenewBefore + time.Second) })
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	h.roles.mu.Lock()
	issued, checks := h.roles.issued, h.roles.checks
	h.roles.mu.Unlock()
	assert.Equal(t, 2, issued, "the session was issued again")
	assert.Equal(t, 2, checks, "each issue ran the check")
	assert.Contains(t, h.signers(), "ASIAROLE2", "later calls use the new session")
}

func TestUnboundCopyActsAsTheCaller(t *testing.T) {
	h := newHarness(t)
	h.roles = newFakeRoles(h.clock)
	h.request()
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.Equal(t, CopyCopied, m.CopyState, m.StatusMessage)
	assert.Equal(t, int64(1), h.continued.Load())
	h.roles.mu.Lock()
	assert.Equal(t, 0, h.roles.issued)
	h.roles.mu.Unlock()
	assert.Empty(t, h.roles.revokes())
	for _, k := range h.signers() {
		assert.Equal(t, "AKIA", k)
	}
}

// A revoke that hangs past its bound does not hold the copy exit, so a stop
// still records the exit within the daemon's wait.
func TestAHungRevokeReturnsAtItsBound(t *testing.T) {
	revokeTimeout = 20 * time.Millisecond
	t.Cleanup(func() { revokeTimeout = RoleRevokeTimeout })
	f := newFakeRoles(&clock{})
	f.hang = make(chan struct{})
	t.Cleanup(func() { close(f.hang) })
	tk := &task{e: &Executor{Roles: f}, base: context.Background(), accountID: "123456789012", id: "mig-1", epoch: 1}

	done := make(chan struct{})
	go func() {
		tk.revokeRoles()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the revoke held the exit past its bound")
	}
}
