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
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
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
	Tofu        Runner
	Config      Config
	Now         func() time.Time
	// NodeID names this gateway. A migration records it as the node that applies.
	NodeID string
	// Seals proves an account deletion before this node removes its work directory.
	Seals SealProver

	// Background bounds every job; the gateway cancels it on exit.
	Background context.Context

	// Admissions admits each write and job for an account that is not sealed.
	// Nil admits nothing.
	Admissions accounttermination.Admitter
	// RoleStarts opens starts that pass a role. Nil or false refuses each one
	// before any read, so every process keeps the current token and record shapes.
	RoleStarts func() bool

	mu sync.Mutex
	// held are the caller sessions that this process opened for its applies.
	held map[string]localCredentials
	// applyCtx bounds the applies. Drain cancels it, so each OpenTofu run gets SIGTERM.
	applyCtx    context.Context
	applyCancel context.CancelCauseFunc
	draining    bool
	applies     sync.WaitGroup
	// accounts are the running jobs of each account, so a seal stops them.
	accounts map[string]*accountJobs
	// dirs are the project directories with a run in this process.
	dirs map[string]struct{}
	// results writes the results snapshots of the migrations that this gateway applies.
	results *resultsWriter
	// resultsEvery overrides the time between two snapshots of a migration.
	resultsEvery time.Duration
}

// admit takes the account's migration admission for one write or job.
func (s *Service) admit(ctx context.Context, accountID, action string) (accounttermination.Release, error) {
	if s.Admissions == nil {
		return nil, fmt.Errorf("%w: no admission gate", accounttermination.ErrUnknown)
	}
	return s.Admissions.Admit(ctx, accountID, action)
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

// roleProvider reads a role session from the issuer cache on every request,
// so the cache's connection state check runs before each AWS call.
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
	return awsConfigOf(s.Config, s.AWS, rec, role, region)
}

func awsConfigOf(c Config, sessions AWSSessions, rec connect.Record, role, region string) aws.Config {
	if region == "" {
		region = rec.Region
	}
	cfg := aws.Config{
		Region:           region,
		Credentials:      roleProvider{aws: sessions, conn: issuerConnection(rec), role: role},
		RetryMaxAttempts: 8,
	}
	if c.AWSHTTP != nil {
		cfg.HTTPClient = c.AWSHTTP
	}
	return cfg
}

// localCredentials holds a minted Spinifex session in memory only. A session
// that renews itself is in session instead of cred.
type localCredentials struct {
	cred    aws.Credentials
	session aws.CredentialsProvider
}

// provider gives a client the credentials.
func (lc localCredentials) provider() aws.CredentialsProvider {
	if lc.session != nil {
		return lc.session
	}
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return lc.cred, nil })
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

func (s *Service) localConfig(lc localCredentials) aws.Config { return localConfigOf(s.Config, lc) }

func localConfigOf(c Config, lc localCredentials) aws.Config {
	cfg := aws.Config{
		Region:           c.Region,
		Credentials:      lc.provider(),
		RetryMaxAttempts: 5,
	}
	if c.HTTP != nil {
		cfg.HTTPClient = c.HTTP
	}
	return cfg
}

// StartAssessment records a discovery and runs it in the background.
func (s *Service) StartAssessment(ctx context.Context, p Principal, connectionID, selector, clientToken string) (string, error) {
	release, err := s.admit(ctx, p.AccountID, "start-assessment")
	if err != nil {
		return "", err
	}
	running := false
	defer func() {
		if !running {
			release()
		}
	}()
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
	if err := s.Store.CreateAssessment(ctx, a); err != nil {
		return "", err
	}
	running = true
	go s.runAssessment(a, rec, sel, lc, release)
	return id, nil
}

// runAssessment holds the request's admission until its last write.
func (s *Service) runAssessment(a *Assessment, rec connect.Record, sel discover.Selector, lc localCredentials, release accounttermination.Release) {
	defer release()
	base, cancel := context.WithTimeout(s.background(), 30*time.Minute)
	defer cancel()
	ctx, untrack := s.track(base, a.AccountID)
	defer untrack()
	fail := func(err error) {
		slog.WarnContext(ctx, "migration assessment failed", "assessmentId", a.AssessmentID, "err", err)
		a.Status, a.StatusMessage = StatusFailed, stoppedMessage(ctx, err)
		wctx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		_ = s.Store.PutAssessment(wctx, a)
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
	if sum.Verdict != discover.VerdictBlocked {
		sizes, err := assessmentSizes(s.Config, a)
		if err != nil {
			a.Map, a.Summary = nil, nil
			fail(err)
			return
		}
		a.Sizes = sizes
	}
	a.Status, a.Stage, a.StatusMessage = StatusSucceeded, StageComplete, "Assessment complete"
	if err := s.Store.PutAssessment(ctx, a); err != nil {
		slog.ErrorContext(ctx, "store migration assessment", "assessmentId", a.AssessmentID, "err", err)
		fail(fmt.Errorf("store the assessment: %w", err))
	}
}

// GetAssessment reads one assessment.
func (s *Service) GetAssessment(ctx context.Context, accountID, id string) (*Assessment, error) {
	return s.Store.GetAssessment(ctx, accountID, id)
}

// GetAssessmentStatus reads the status of one assessment, without its map.
func (s *Service) GetAssessmentStatus(ctx context.Context, accountID, id string) (*AssessmentStatus, error) {
	return s.Store.GetAssessmentStatus(ctx, accountID, id)
}

// PageAssessments reads one page of the account's assessment statuses.
func (s *Service) PageAssessments(ctx context.Context, accountID, after string, limit int) ([]AssessmentStatus, string, error) {
	return s.Store.PageAssessments(ctx, accountID, after, limit)
}

// GetMigration reads a migration. The executor and the apply write its progress.
func (s *Service) GetMigration(ctx context.Context, accountID, id string) (*Migration, error) {
	return s.Store.GetMigration(ctx, accountID, id)
}

// GetMigrations reads the status records of the named migrations.
func (s *Service) GetMigrations(ctx context.Context, accountID string, ids []string) ([]MigrationStatus, error) {
	return s.Store.GetMigrations(ctx, accountID, ids)
}

// PageMigrations reads one page of the account's migration statuses.
func (s *Service) PageMigrations(ctx context.Context, accountID, after string, limit int) ([]MigrationStatus, string, error) {
	return s.Store.PageMigrations(ctx, accountID, after, limit)
}

// GetResultsPage reads one page of the results snapshot of a migration.
func (s *Service) GetResultsPage(ctx context.Context, accountID, id, token string) (*ResultsPage, error) {
	return s.Store.GetResultsPage(ctx, accountID, id, token)
}

// GetMapPage reads one page object of the map of an assessment.
func (s *Service) GetMapPage(ctx context.Context, accountID, id string, n int) (*MapPage, error) {
	return s.Store.GetMapPage(ctx, accountID, id, n)
}

// ReadProjectFile reads one part of a generated file of a migration.
func (s *Service) ReadProjectFile(ctx context.Context, accountID, migrationID, name, token string) (*FilePart, error) {
	return s.Store.ReadProjectFile(ctx, accountID, migrationID, name, token)
}
