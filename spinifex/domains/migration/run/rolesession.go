package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
)

// RoleSessions issues and revokes the passed-role sessions of a job. check
// runs after the session exists; when it refuses, the session is removed and
// its error comes back unchanged.
type RoleSessions interface {
	IssueRoleSession(ctx context.Context, accountID string, role RoleBinding, jobID string, epoch int64, check func(context.Context) error) (*v1sts.Credentials, error)
	RevokeRoleSessions(ctx context.Context, accountID, jobID string, epoch int64) error
}

// RoleSessionKeys revokes passed-role sessions by the access keys that the
// issuer returned. A key already gone counts as revoked.
type RoleSessionKeys interface {
	RevokeRoleSessionKeys(ctx context.Context, accessKeyIDs []string) error
}

// ErrRoleRefused marks an issue that the role, its trust or the account
// refused. Another try gets the same answer until a person changes the role.
var ErrRoleRefused = errors.New("the passed role was refused")

var (
	// errRoleUnavailable is an issue that failed for a reason that can pass, so the job stays claimable.
	errRoleUnavailable = errors.New("the passed-role session is not available")
	// errSealedAccount is an issue refused because the account is sealed.
	errSealedAccount = errors.New("the account is sealed")
)

const (
	// roleRenewBefore is how long before its end a session is issued again.
	roleRenewBefore = 5 * time.Minute
	// RoleRevokeTimeout bounds the revocation of a job epoch's sessions. A
	// stop waits for it, so the daemon's copy exit wait must include it.
	RoleRevokeTimeout = 5 * time.Second
)

// revokeTimeout is RoleRevokeTimeout; tests make it shorter.
var revokeTimeout = RoleRevokeTimeout

// roleSession is the passed-role session of a bound copy. It issues the
// session again before it ends, and every issue runs the full check. After
// one refusal it stays refused.
type roleSession struct {
	t    *task
	role RoleBinding

	mu   sync.Mutex
	cred aws.Credentials
	err  error
}

var _ aws.CredentialsProvider = (*roleSession)(nil)

// current returns a live session, issued again when its renewal time passed.
// A failed issue stops the task.
func (s *roleSession) current(ctx context.Context) (aws.Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return aws.Credentials{}, s.err
	}
	if s.cred.AccessKeyID != "" && s.t.e.now().Before(s.cred.Expires.Add(-roleRenewBefore)) {
		return s.cred, nil
	}
	c, err := s.t.e.Roles.IssueRoleSession(ctx, s.t.accountID, s.role, s.t.id, s.t.epoch, s.t.roleCheck)
	if err != nil {
		s.err = roleIssueError(err)
		s.t.cancel(s.err)
		return aws.Credentials{}, s.err
	}
	s.cred = aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration), Source: "spinifex-migration-role",
	}
	return s.cred, nil
}

// Retrieve gives a client the session. It says the session ends at its
// renewal time, so a caching client asks again before the real end.
func (s *roleSession) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := s.current(ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	c.Expires = c.Expires.Add(-roleRenewBefore)
	return c, nil
}

// roleIssueError sorts a failed issue: a lost claim, delete request, seal and
// refusal keep their meaning, and any other error can pass.
func roleIssueError(err error) error {
	switch {
	case errors.Is(err, errLostClaim), errors.Is(err, errDeleteStop), errors.Is(err, errSealedAccount),
		errors.Is(err, errRoleUnavailable), errors.Is(err, ErrRoleRefused):
		return err
	default:
		return fmt.Errorf("%w: %w", errRoleUnavailable, err)
	}
}

// roleCheck runs before an issued session is released. A write under the
// claim proves at the stream leader that this epoch still holds the job and
// no delete was asked for; the seal is read at the leader too.
func (t *task) roleCheck(ctx context.Context) error {
	if err := t.flush(); err != nil {
		return roleIssueError(err)
	}
	seals, ok := t.e.Admissions.(accounttermination.SealReader)
	if !ok {
		return fmt.Errorf("%w: no seal reader", errRoleUnavailable)
	}
	sealed, err := seals.Sealed(ctx, t.accountID)
	if err != nil {
		return fmt.Errorf("%w: read the account seal: %w", errRoleUnavailable, err)
	}
	if sealed {
		return errSealedAccount
	}
	return nil
}

// openRole issues the first passed-role session of a bound job.
func (t *task) openRole(role RoleBinding) (localCredentials, error) {
	if t.e.Roles == nil {
		return localCredentials{}, fmt.Errorf("%w: this node has no role session issuer", errRoleUnavailable)
	}
	s := &roleSession{t: t, role: role}
	if _, err := s.current(t.ctx); err != nil {
		return localCredentials{}, err
	}
	t.role = s
	return localCredentials{session: s}, nil
}

// roleFresh renews the passed-role session when it is due. It returns nil
// for a job with no role binding.
func (t *task) roleFresh() error {
	if t.role == nil {
		return nil
	}
	_, err := t.role.current(t.ctx)
	return err
}

// revokeRoles removes every session issued for this claim epoch of the job.
// It returns at its bound even when the issuer does not.
func (t *task) revokeRoles() {
	if t.e.Roles == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.base), revokeTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- t.e.Roles.RevokeRoleSessions(ctx, t.accountID, t.id, t.epoch) }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		slog.WarnContext(t.base, "migration copy: revoke role sessions", "migrationId", t.id, "epoch", t.epoch, "err", err)
	}
}

// awaitRetry records why the copy stopped and leaves the claim to end, so a
// later claim tries again. Nothing is failed and nothing is removed.
func (t *task) awaitRetry(cause error) {
	slog.WarnContext(t.base, "migration copy: stopped, retry later", "migrationId", t.id, "err", cause)
	t.mu.Lock()
	t.m.StatusMessage = "Waiting to copy again: " + cause.Error()
	t.mu.Unlock()
	if err := t.flush(); err != nil && !errors.Is(err, errLostClaim) && !errors.Is(err, errDeleteStop) {
		slog.WarnContext(t.base, "migration copy: record the retry", "migrationId", t.id, "err", err)
	}
}
