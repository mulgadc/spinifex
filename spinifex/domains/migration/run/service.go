package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

// Principal is the Spinifex caller that started a job. The job acts as it.
type Principal struct {
	AccountID     string `json:"accountId"`
	PrincipalType string `json:"principalType,omitempty"`
	UserName      string `json:"userName,omitempty"`
	RoleARN       string `json:"roleArn,omitempty"`
}

// Connections reads the connection records.
type Connections interface {
	Get(ctx context.Context, accountID, connectionID string) (connect.Record, error)
}

// AWSSessions opens Roles Anywhere sessions for a connection's roles.
type AWSSessions interface {
	Credentials(ctx context.Context, conn issuer.Connection, roleARN string) (issuer.Session, error)
}

var _ AWSSessions = (*issuer.Cache)(nil)

// LocalSessions mints Spinifex sessions that continue a caller's identity.
type LocalSessions interface {
	ContinueSession(accountID, principalType, userName, roleARN string) (*v1sts.Credentials, error)
}

// Volumes exposes a Spinifex volume on this node for the copy to write.
type Volumes interface {
	Publish(ctx context.Context, accountID, volumeID string) (nbdURI string, err error)
	Unpublish(ctx context.Context, accountID, volumeID string) error
}

// Config is where the jobs reach Spinifex.
type Config struct {
	Region          string
	Endpoints       generate.Endpoints
	GuestS3Endpoint string
	CAPath          string
	CAPEM           []byte
	WorkDir         string
	// HTTP trusts the Spinifex CA. It calls the Spinifex endpoints.
	HTTP *http.Client
	// AWSHTTP calls AWS.
	AWSHTTP *http.Client
}

// Service runs the assessment and migration jobs.
type Service struct {
	Store       *Store
	Connections Connections
	AWS         AWSSessions
	Local       LocalSessions
	Volumes     Volumes
	Tofu        Runner
	Config      Config
	Now         func() time.Time

	// Background bounds every job; the gateway cancels it on exit.
	Background context.Context

	mu   sync.Mutex
	live map[string]*Migration
}

// ErrRefused means the request is not valid for the job's state.
var ErrRefused = errors.New("request refused")

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

func (s *Service) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

func newID(prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

func (s *Service) background() context.Context {
	if s.Background == nil {
		return context.Background()
	}
	return s.Background
}

// activeConnection returns a connection that may reach AWS.
func (s *Service) activeConnection(ctx context.Context, accountID, connectionID string) (connect.Record, error) {
	rec, err := s.Connections.Get(ctx, accountID, connectionID)
	if err != nil {
		return rec, err
	}
	if rec.Status != connect.StatusActive {
		return rec, refused("connection %s is not verified", connectionID)
	}
	return rec, nil
}

func issuerConnection(rec connect.Record) issuer.Connection {
	roles := []string{rec.DiscoveryRoleARN}
	if rec.DataRoleARN != "" {
		roles = append(roles, rec.DataRoleARN)
	}
	return issuer.Connection{AccountID: rec.AccountID, ConnectionID: rec.ConnectionID,
		TrustAnchorARN: rec.TrustAnchorARN, ProfileARN: rec.ProfileARN, Roles: roles}
}

// roleProvider renews a role session through the cache before it expires.
type roleProvider struct {
	aws  AWSSessions
	conn issuer.Connection
	role string
}

func (p roleProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	sess, err := p.aws.Credentials(ctx, p.conn, p.role)
	if err != nil {
		return aws.Credentials{}, err
	}
	return aws.Credentials{AccessKeyID: sess.AccessKeyID, SecretAccessKey: sess.SecretAccessKey,
		SessionToken: sess.SessionToken, CanExpire: true, Expires: sess.Expiration, Source: "spinifex-migration"}, nil
}

func (s *Service) awsConfig(rec connect.Record, role, region string) aws.Config {
	if region == "" {
		region = rec.Region
	}
	cfg := aws.Config{
		Region: region,
		Credentials: aws.NewCredentialsCache(roleProvider{aws: s.AWS, conn: issuerConnection(rec), role: role},
			func(o *aws.CredentialsCacheOptions) { o.ExpiryWindow = issuer.RenewBefore }),
		RetryMaxAttempts: 8,
	}
	if s.Config.AWSHTTP != nil {
		cfg.HTTPClient = s.Config.AWSHTTP
	}
	return cfg
}

// localCredentials holds a minted Spinifex session in memory only.
type localCredentials struct {
	cred aws.Credentials
}

func (s *Service) mintLocal(p Principal) (localCredentials, error) {
	c, err := s.Local.ContinueSession(p.AccountID, p.PrincipalType, p.UserName, p.RoleARN)
	if err != nil {
		return localCredentials{}, err
	}
	return localCredentials{cred: aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration), Source: "spinifex-migration",
	}}, nil
}

func (s *Service) localConfig(lc localCredentials) aws.Config {
	cfg := aws.Config{
		Region:           s.Config.Region,
		Credentials:      aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return lc.cred, nil }),
		RetryMaxAttempts: 5,
	}
	if s.Config.HTTP != nil {
		cfg.HTTPClient = s.Config.HTTP
	}
	return cfg
}

// StartAssessment records a discovery and runs it in the background.
func (s *Service) StartAssessment(ctx context.Context, p Principal, connectionID, selector, clientToken string) (string, error) {
	rec, err := s.activeConnection(ctx, p.AccountID, connectionID)
	if err != nil {
		return "", err
	}
	sel, err := discover.ParseSelector(selector)
	if err != nil {
		return "", refused("%s", err.Error())
	}
	id, err := newID("asmt")
	if err != nil {
		return "", err
	}
	if clientToken != "" {
		bound, err := s.Store.ClaimToken(ctx, p.AccountID, clientToken, id)
		if err != nil {
			return "", err
		}
		if bound != id {
			return bound, nil
		}
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return "", err
	}
	a := &Assessment{AssessmentID: id, AccountID: p.AccountID, ConnectionID: connectionID, Region: rec.Region,
		Selector: sel.String(), Status: StatusRunning, Stage: StageDiscovery, StatusMessage: "Reading the AWS account",
		CreatedAt: s.now().UnixMilli(), DiscoveredCount: map[string]int{}}
	if err := s.Store.PutAssessment(ctx, a); err != nil {
		return "", err
	}
	go s.runAssessment(a, rec, sel, lc)
	return id, nil
}

func (s *Service) runAssessment(a *Assessment, rec connect.Record, sel discover.Selector, lc localCredentials) {
	ctx, cancel := context.WithTimeout(s.background(), 30*time.Minute)
	defer cancel()
	fail := func(err error) {
		slog.WarnContext(ctx, "migration assessment failed", "assessmentId", a.AssessmentID, "err", err)
		a.Status, a.StatusMessage = StatusFailed, err.Error()
		_ = s.Store.PutAssessment(ctx, a)
	}
	var mu sync.Mutex
	last := time.Time{}
	progress := func(counts map[string]int) {
		mu.Lock()
		defer mu.Unlock()
		a.DiscoveredCount = counts
		if time.Since(last) > time.Second {
			last = time.Now()
			_ = s.Store.PutAssessment(ctx, a)
		}
	}
	clients := discover.NewClients(s.awsConfig(rec, rec.DiscoveryRoleARN, ""))
	m, err := discover.Enumerate(ctx, clients, rec.Region, sel, progress)
	if err != nil {
		fail(err)
		return
	}
	mu.Lock()
	a.Stage, a.StatusMessage, a.DiscoveredCount = StageCheck, "Checking compatibility", m.Counts()
	mu.Unlock()
	_ = s.Store.PutAssessment(ctx, a)

	azs, err := s.localZones(ctx, lc)
	if err != nil {
		fail(fmt.Errorf("read the Spinifex availability zones: %w", err))
		return
	}
	sum := discover.Assess(m, discover.Destination{AccountID: a.AccountID, Region: s.Config.Region, AvailabilityZones: azs})
	a.Map, a.Summary = m, &sum
	a.Status, a.Stage, a.StatusMessage = StatusSucceeded, StageComplete, "Assessment complete"
	if err := s.Store.PutAssessment(ctx, a); err != nil {
		slog.ErrorContext(ctx, "store migration assessment", "assessmentId", a.AssessmentID, "err", err)
	}
}

// GetAssessment reads one assessment.
func (s *Service) GetAssessment(ctx context.Context, accountID, id string) (*Assessment, error) {
	return s.Store.GetAssessment(ctx, accountID, id)
}

// ListAssessments reads every assessment of the account.
func (s *Service) ListAssessments(ctx context.Context, accountID string) ([]Assessment, error) {
	return s.Store.ListAssessments(ctx, accountID)
}

// GetMigration reads a migration, from memory while it runs.
func (s *Service) GetMigration(ctx context.Context, accountID, id string) (*Migration, error) {
	if m := s.liveCopy(accountID, id); m != nil {
		return m, nil
	}
	return s.Store.GetMigration(ctx, accountID, id)
}

// ListMigrations reads every migration of the account.
func (s *Service) ListMigrations(ctx context.Context, accountID string) ([]Migration, error) {
	out, err := s.Store.ListMigrations(ctx, accountID)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if m := s.liveCopy(accountID, out[i].MigrationID); m != nil {
			out[i] = *m
		}
	}
	return out, nil
}

// Project returns the generated files of a migration.
func (s *Service) Project(ctx context.Context, accountID, migrationID string) (map[string][]byte, error) {
	return s.Store.GetProject(ctx, accountID, migrationID)
}

func (s *Service) liveCopy(accountID, id string) *Migration {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.live[accountID+"/"+id]
	if !ok {
		return nil
	}
	return cloneMigration(m)
}

func cloneMigration(m *Migration) *Migration {
	c := *m
	c.Volumes = append([]VolumeCopy(nil), m.Volumes...)
	c.Buckets = append([]BucketCopy(nil), m.Buckets...)
	c.Applied = append([]AppliedResource(nil), m.Applied...)
	c.Log = append([]string(nil), m.Log...)
	c.Differences = append([]string(nil), m.Differences...)
	if m.Plan != nil {
		p := *m.Plan
		c.Plan = &p
	}
	return &c
}

// update changes the live record under the lock.
func (s *Service) update(m *Migration, fn func(*Migration)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(m)
}

func (s *Service) persist(ctx context.Context, m *Migration) {
	s.mu.Lock()
	c := cloneMigration(m)
	s.mu.Unlock()
	if err := s.Store.PutMigration(ctx, c); err != nil {
		slog.WarnContext(ctx, "store migration progress", "migrationId", m.MigrationID, "err", err)
	}
}
