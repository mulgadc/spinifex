package connect

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

// VerifyBudget bounds the AWS calls of one VerifyConnection.
const VerifyBudget = 20 * time.Second

const maxNameLen = 128

// ErrRefused means the request is not valid for the connection.
var ErrRefused = errors.New("connection request refused")

// ErrUnreachable means an AWS endpoint did not answer.
var ErrUnreachable = errors.New("AWS could not be reached")

// AWSError is a refusal or failure that AWS returned. Message is AWS text.
type AWSError struct {
	Step       string
	StatusCode int
	Code       string
	Message    string
}

func (e *AWSError) Error() string {
	status := ""
	if e.StatusCode != 0 {
		status = fmt.Sprintf("HTTP %d ", e.StatusCode)
	}
	return fmt.Sprintf("AWS %s failed: %s%s: %s", e.Step, status, e.Code, e.Message)
}

// CallerIdentity is the answer of sts:GetCallerIdentity.
type CallerIdentity struct {
	Account string
	ARN     string
}

// IdentityReader calls sts:GetCallerIdentity with a session. guard runs
// before each attempt, retries included; its error ends the call unsent.
type IdentityReader interface {
	GetCallerIdentity(ctx context.Context, region string, s issuer.Session, guard func(context.Context) error) (CallerIdentity, error)
}

// Service runs the connection actions for one cluster.
type Service struct {
	Store    Store
	CA       *CA
	Issuer   issuer.CertIssuer
	Sessions issuer.SessionCreator
	Identity IdentityReader
	Now      func() time.Time

	// Admissions admits each write for the account; nil admits nothing.
	Admissions accounttermination.Admitter
	// Seals reads the account seal; nil lets no connection reach AWS.
	Seals accounttermination.SealReader
}

// admit takes the account's admission for one write. The caller releases it
// after its last write.
func (s *Service) admit(ctx context.Context, accountID, action string) (accounttermination.Release, error) {
	if s.Admissions == nil {
		return nil, fmt.Errorf("%w: no admission gate", accounttermination.ErrUnknown)
	}
	return s.Admissions.Admit(ctx, accountID, action)
}

func (s *Service) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

func newConnectionID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("connection id: %w", err)
	}
	return "conn-" + hex.EncodeToString(b), nil
}

func (s *Service) subject(accountID, connectionID string) issuer.Subject {
	return issuer.Subject{ClusterID: s.CA.ClusterID, AccountID: accountID, ConnectionID: connectionID}
}

// Create makes a pending connection for accountID. A repeated client token
// returns the connection that the first call made.
func (s *Service) Create(ctx context.Context, accountID, name, clientToken string) (Record, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > maxNameLen {
		return Record{}, refused("Name must be 1 to %d characters", maxNameLen)
	}
	release, err := s.admit(ctx, accountID, "create-connection")
	if err != nil {
		return Record{}, err
	}
	defer release()
	id, err := newConnectionID()
	if err != nil {
		return Record{}, err
	}
	if clientToken != "" {
		owner, err := s.Store.ClaimToken(ctx, accountID, clientToken, id)
		if err != nil {
			return Record{}, err
		}
		if owner != id {
			r, _, err := s.Store.Get(ctx, accountID, owner)
			return r, err
		}
	}
	subjectName, err := s.subject(accountID, id).Name()
	if err != nil {
		return Record{}, err
	}
	r := Record{
		ConnectionID:       id,
		AccountID:          accountID,
		Name:               name,
		Status:             StatusPending,
		CreatedAt:          s.now().UnixMilli(),
		CertificateSubject: SubjectString(subjectName),
	}
	if err := s.Store.Create(ctx, r); err != nil {
		return Record{}, err
	}
	return r, nil
}

// Parameters returns the stack parameter values of the connection.
func (s *Service) Parameters(ctx context.Context, accountID, connectionID string) ([]Parameter, error) {
	r, _, err := s.Store.Get(ctx, accountID, connectionID)
	if err != nil {
		return nil, err
	}
	if r.Status == StatusDeleted {
		return nil, ErrNotFound
	}
	return Parameters(ParameterInput{
		ConnectionID: connectionID,
		Subject:      s.subject(accountID, connectionID),
		CACertPEM:    s.CA.CertPEM,
	})
}

// Get reads one connection of the account.
func (s *Service) Get(ctx context.Context, accountID, connectionID string) (Record, error) {
	r, _, err := s.Store.Get(ctx, accountID, connectionID)
	return r, err
}

// CheckActive refuses a connection that may no longer reach AWS. A sealed
// account's connections are not active; an unread seal refuses this use only.
func (s *Service) CheckActive(ctx context.Context, accountID, connectionID string) error {
	if s.Seals == nil {
		return fmt.Errorf("%w: no seal reader", accounttermination.ErrUnknown)
	}
	sealed, err := s.Seals.Sealed(ctx, accountID)
	if err != nil {
		return err
	}
	if sealed {
		return fmt.Errorf("%w: %w", issuer.ErrConnectionNotActive, accounttermination.ErrSealed)
	}
	r, err := s.Get(ctx, accountID, connectionID)
	if err != nil {
		return err
	}
	if r.Status != StatusActive {
		return issuer.ErrConnectionNotActive
	}
	return nil
}

var _ issuer.StateChecker = (*Service)(nil)

// Page reads one page of the account's connections, newest first.
func (s *Service) Page(ctx context.Context, accountID, token string, limit int) ([]Record, string, error) {
	return s.Store.Page(ctx, accountID, token, limit)
}

// Delete marks the connection deleted. Access in AWS ends when the customer
// deletes the stack; Spinifex stops using the connection at once.
func (s *Service) Delete(ctx context.Context, accountID, connectionID string) (Record, error) {
	release, err := s.admit(ctx, accountID, "delete-connection")
	if err != nil {
		return Record{}, err
	}
	defer release()
	for {
		r, rev, err := s.Store.Get(ctx, accountID, connectionID)
		if err != nil {
			return Record{}, err
		}
		if r.Status == StatusDeleted {
			return r, nil
		}
		r.Status = StatusDeleted
		err = s.Store.Update(ctx, r, rev)
		if errors.Is(err, ErrConflict) {
			continue
		}
		return r, err
	}
}

// Verify decodes the pasted code, then opens a Roles Anywhere session for the
// discovery role and the data role and checks sts:GetCallerIdentity for each.
// The first success binds the AWS account and roles; later codes must match.
func (s *Service) Verify(ctx context.Context, accountID, connectionID, pasted string) (Record, error) {
	release, err := s.admit(ctx, accountID, "verify-connection")
	if err != nil {
		return Record{}, err
	}
	defer release()
	r, _, err := s.Store.Get(ctx, accountID, connectionID)
	if err != nil {
		return Record{}, err
	}
	if r.Status == StatusDeleted {
		return Record{}, refused("connection %s is deleted", connectionID)
	}
	code, err := DecodeCode(pasted)
	if err != nil {
		return Record{}, err
	}
	if RoleName(code.DiscoveryRoleARN) != DiscoveryRolePrefix+connectionID {
		return Record{}, refused("the code was made for another connection, not %s", connectionID)
	}
	if code.DataRoleARN == "" {
		return Record{}, refused("the code has no data-copy role; download the template again, update the stack with it, and paste the new ConnectionCode")
	}
	if RoleName(code.DataRoleARN) != DataRolePrefix+connectionID {
		return Record{}, refused("the data-copy role in the code was made for another connection, not %s", connectionID)
	}
	if err := checkBinding(r, code); err != nil {
		return Record{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, VerifyBudget)
	defer cancel()
	guard := func(ctx context.Context) error { return s.live(ctx, accountID, connectionID, code) }
	if err := guard(ctx); err != nil {
		return Record{}, err
	}
	cert, err := s.Issuer.Issue(accountID, connectionID)
	if err != nil {
		return Record{}, fmt.Errorf("issue migration certificate: %w", err)
	}
	ident, err := s.checkRole(ctx, cert, code, code.DiscoveryRoleARN, "discovery role", guard)
	if err != nil {
		return Record{}, err
	}
	if _, err := s.checkRole(ctx, cert, code, code.DataRoleARN, "data-copy role", guard); err != nil {
		return Record{}, err
	}

	for {
		r, rev, err := s.Store.Get(ctx, accountID, connectionID)
		if err != nil {
			return Record{}, err
		}
		if r.Status == StatusDeleted {
			return Record{}, refused("connection %s is deleted", connectionID)
		}
		if err := checkBinding(r, code); err != nil {
			return Record{}, err
		}
		r.Status = StatusActive
		r.AwsAccountID = code.AccountID
		r.Region = code.Region
		r.TrustAnchorARN = code.TrustAnchorARN
		r.ProfileARN = code.ProfileARN
		r.DiscoveryRoleARN = code.DiscoveryRoleARN
		r.DataRoleARN = code.DataRoleARN
		r.CallerARN = ident.ARN[:strings.LastIndex(ident.ARN, "/")]
		r.VerifiedAt = s.now().UnixMilli()
		err = s.Store.Update(ctx, r, rev)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return Record{}, err
		}
		return r, nil
	}
}

// live reads the seal and the connection record before an AWS call of a
// verify: the account must not be sealed, and the record must still exist
// and allow the code.
func (s *Service) live(ctx context.Context, accountID, connectionID string, code Code) error {
	if s.Seals == nil {
		return fmt.Errorf("%w: no seal reader", accounttermination.ErrUnknown)
	}
	sealed, err := s.Seals.Sealed(ctx, accountID)
	if err != nil {
		return err
	}
	if sealed {
		return accounttermination.ErrSealed
	}
	r, _, err := s.Store.Get(ctx, accountID, connectionID)
	if err != nil {
		return err
	}
	if r.Status == StatusDeleted {
		return refused("connection %s is deleted", connectionID)
	}
	return checkBinding(r, code)
}

// checkRole opens a session for one role of the code and checks that AWS
// reports that role in the code's account. guard runs before each AWS call.
func (s *Service) checkRole(ctx context.Context, cert *issuer.ClientCertificate, code Code, roleARN, label string, guard func(context.Context) error) (CallerIdentity, error) {
	if err := guard(ctx); err != nil {
		return CallerIdentity{}, err
	}
	session, err := s.Sessions.CreateSession(ctx, cert, issuer.SessionRequest{
		TrustAnchorARN: code.TrustAnchorARN, ProfileARN: code.ProfileARN, RoleARN: roleARN,
	})
	if err != nil {
		if apiErr, ok := errors.AsType[*issuer.APIError](err); ok {
			return CallerIdentity{}, &AWSError{Step: "IAM Roles Anywhere CreateSession for the " + label, StatusCode: apiErr.StatusCode, Code: apiErr.Code, Message: apiErr.Message}
		}
		return CallerIdentity{}, fmt.Errorf("%w: IAM Roles Anywhere: %w", ErrUnreachable, err)
	}
	ident, err := s.Identity.GetCallerIdentity(ctx, code.Region, session, guard)
	if err != nil {
		if awsErr, ok := errors.AsType[*AWSError](err); ok {
			awsErr.Step += " for the " + label
		}
		return CallerIdentity{}, err
	}
	if ident.Account != code.AccountID || !strings.Contains(ident.ARN, ":assumed-role/"+RoleName(roleARN)+"/") {
		return CallerIdentity{}, refused("AWS reports identity %s, which is not the %s of the code", ident.ARN, label)
	}
	return ident, nil
}

func checkBinding(r Record, code Code) error {
	if r.AwsAccountID != "" && r.AwsAccountID != code.AccountID {
		return refused("the connection is bound to AWS account %s; the code names %s", r.AwsAccountID, code.AccountID)
	}
	if r.DiscoveryRoleARN != "" && r.DiscoveryRoleARN != code.DiscoveryRoleARN {
		return refused("the connection is bound to role %s; the code names %s", r.DiscoveryRoleARN, code.DiscoveryRoleARN)
	}
	if r.DataRoleARN != "" && r.DataRoleARN != code.DataRoleARN {
		return refused("the connection is bound to data-copy role %s; the code names %s", r.DataRoleARN, code.DataRoleARN)
	}
	return nil
}
