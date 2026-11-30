package connect

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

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

// IdentityReader calls sts:GetCallerIdentity with a session.
type IdentityReader interface {
	GetCallerIdentity(ctx context.Context, region string, s issuer.Session) (CallerIdentity, error)
}

// Service runs the connection actions for one cluster.
type Service struct {
	Store    Store
	CA       *CA
	Issuer   issuer.CertIssuer
	Sessions issuer.SessionCreator
	Identity IdentityReader
	Now      func() time.Time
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

// Template returns the connection's CloudFormation template.
func (s *Service) Template(ctx context.Context, accountID, connectionID string) (string, error) {
	r, _, err := s.Store.Get(ctx, accountID, connectionID)
	if err != nil {
		return "", err
	}
	if r.Status == StatusDeleted {
		return "", ErrNotFound
	}
	return RenderTemplate(TemplateInput{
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

// List reads every connection of the account.
func (s *Service) List(ctx context.Context, accountID string) ([]Record, error) {
	return s.Store.List(ctx, accountID)
}

// Delete marks the connection deleted. Access in AWS ends when the customer
// deletes the stack; Spinifex stops using the connection at once.
func (s *Service) Delete(ctx context.Context, accountID, connectionID string) (Record, error) {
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

// Verify decodes the pasted code, opens a Roles Anywhere session for the
// discovery role and checks sts:GetCallerIdentity. The first success binds the
// AWS account and role; a later code must name the same ones.
func (s *Service) Verify(ctx context.Context, accountID, connectionID, pasted string) (Record, error) {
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
	if err := checkBinding(r, code); err != nil {
		return Record{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, VerifyBudget)
	defer cancel()
	cert, err := s.Issuer.Issue(accountID, connectionID)
	if err != nil {
		return Record{}, fmt.Errorf("issue migration certificate: %w", err)
	}
	session, err := s.Sessions.CreateSession(ctx, cert, issuer.SessionRequest{
		TrustAnchorARN: code.TrustAnchorARN, ProfileARN: code.ProfileARN, RoleARN: code.DiscoveryRoleARN,
	})
	if err != nil {
		if apiErr, ok := errors.AsType[*issuer.APIError](err); ok {
			return Record{}, &AWSError{Step: "IAM Roles Anywhere CreateSession", StatusCode: apiErr.StatusCode, Code: apiErr.Code, Message: apiErr.Message}
		}
		return Record{}, fmt.Errorf("%w: IAM Roles Anywhere: %w", ErrUnreachable, err)
	}
	ident, err := s.Identity.GetCallerIdentity(ctx, code.Region, session)
	if err != nil {
		return Record{}, err
	}
	if ident.Account != code.AccountID || !strings.Contains(ident.ARN, ":assumed-role/"+RoleName(code.DiscoveryRoleARN)+"/") {
		return Record{}, refused("AWS reports identity %s, which is not the discovery role of the code", ident.ARN)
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

func checkBinding(r Record, code Code) error {
	if r.AwsAccountID != "" && r.AwsAccountID != code.AccountID {
		return refused("the connection is bound to AWS account %s; the code names %s", r.AwsAccountID, code.AccountID)
	}
	if r.DiscoveryRoleARN != "" && r.DiscoveryRoleARN != code.DiscoveryRoleARN {
		return refused("the connection is bound to role %s; the code names %s", r.DiscoveryRoleARN, code.DiscoveryRoleARN)
	}
	return nil
}
