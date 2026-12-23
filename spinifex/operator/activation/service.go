package activation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/release/releasebuild"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
)

// HeaderName is set to "required" on every gateway response while the
// cluster waits for activation.
const HeaderName = "X-Spx-Activation"

const (
	defaultStateEvery  = 5 * time.Second
	defaultPollEvery   = 30 * time.Second
	defaultRemoteEvery = 5 * time.Minute
	defaultSeedRetry   = 5 * time.Second
	updateCacheFor     = time.Hour
)

var (
	// ErrClosed refuses a change to a cluster that is activated or has call
	// home off.
	ErrClosed = errors.New("activation is closed for this cluster")
	// ErrNoEmail is a resend with no email on the record.
	ErrNoEmail = errors.New("no email is set for this cluster")
	// ErrInvalidCode is a code that is not 6 digits.
	ErrInvalidCode = errors.New("the code must be 6 digits")
)

var codeRE = regexp.MustCompile(`^[0-9]{6}$`)

// Status is the console's view of the record.
type Status struct {
	Mode        Mode   `json:"mode"`
	State       State  `json:"state"`
	Reachable   bool   `json:"reachable"`
	EmailMasked string `json:"emailMasked"`
}

// AdminStatus is the GetActivationStatus answer for the super-admin account.
type AdminStatus struct {
	ClusterID   string `json:"clusterId"`
	Mode        Mode   `json:"mode"`
	State       State  `json:"state"`
	Reachable   bool   `json:"reachable"`
	Email       string `json:"email"`
	EmailMasked string `json:"emailMasked"`
	// PendingEmail is a replacement that waits for its code.
	PendingEmail string `json:"pendingEmail,omitempty"`
}

// UpdateStatus is the GetUpdateStatus answer.
type UpdateStatus struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	ChangelogURL    string `json:"changelogUrl"`
	UpdateAvailable bool   `json:"updateAvailable"`
}

// API is the part of Client the service calls.
type API interface {
	Start(ctx context.Context, clusterID, email, version string) error
	Code(ctx context.Context, clusterID, code string) (State, error)
	State(ctx context.Context, clusterID string) (string, error)
	Status(ctx context.Context, clusterID, version string) (LatestRelease, error)
}

var _ API = (*Client)(nil)

// Service keeps the record current and runs the activation actions. A record
// with mode off never causes an outbound call.
type Service struct {
	Store   Store
	API     API
	Version string
	Now     func() time.Time

	// Zero values select the defaults: the state is read from the API at most
	// every 5 s, the record re-read every 30 s and refreshed in the
	// background every 5 min while pending.
	StateEvery  time.Duration
	PollEvery   time.Duration
	RemoteEvery time.Duration
	SeedRetry   time.Duration

	mu         sync.Mutex
	lastState  time.Time
	reachable  bool
	lastRemote time.Time

	cached atomic.Pointer[Record]
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func durationOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (s *Service) remember(rec *Record) {
	if rec != nil {
		cp := *rec
		s.cached.Store(&cp)
	}
}

// Gated reports from memory whether the cluster waits for activation. It is
// false until the record has been read once.
func (s *Service) Gated() bool {
	rec := s.cached.Load()
	return rec != nil && rec.Gated()
}

// Header sets HeaderName on every response while the cluster is gated.
func (s *Service) Header(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Gated() {
			w.Header().Set(HeaderName, string(ModeRequired))
		}
		next.ServeHTTP(w, r)
	})
}

// Run seeds the record from the config once the bucket exists, then keeps the
// cached copy current and refreshes a pending state until ctx ends.
func (s *Service) Run(ctx context.Context, seed Seed) {
	first, err := NewRecord(seed)
	if err != nil {
		slog.ErrorContext(ctx, "Activation: cannot build the first record", "err", err)
		return
	}
	retry := durationOr(s.SeedRetry, defaultSeedRetry)
	for {
		rec, err := s.Store.Seed(ctx, first)
		if err == nil {
			s.remember(rec)
			slog.InfoContext(ctx, "Activation record loaded", "cluster", ShortID(rec.ClusterID),
				"mode", rec.Mode, "state", rec.PublicState())
			break
		}
		slog.WarnContext(ctx, "Activation: record not ready; retrying", "retry_ms", otelsetup.Millis(retry), "err", err)
		if !sleep(ctx, retry) {
			return
		}
	}
	poll := durationOr(s.PollEvery, defaultPollEvery)
	for {
		s.Tick(ctx)
		if !sleep(ctx, poll) {
			return
		}
	}
}

// Tick re-reads the record and, while pending, refreshes it from the API at
// most every RemoteEvery.
func (s *Service) Tick(ctx context.Context) {
	rec, err := s.Store.Get(ctx)
	if err != nil {
		slog.DebugContext(ctx, "Activation: record read failed", "err", err)
		return
	}
	s.remember(rec)
	if !s.needsRemote(rec) {
		return
	}
	s.mu.Lock()
	due := s.lastRemote.IsZero() || s.now().Sub(s.lastRemote) >= durationOr(s.RemoteEvery, defaultRemoteEvery)
	if due {
		s.lastRemote = s.now()
	}
	s.mu.Unlock()
	if due {
		s.refresh(ctx, rec)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// needsRemote reports a gated record with an email: only then does the API
// hold a state this gateway does not.
func (s *Service) needsRemote(rec *Record) bool {
	return rec.Gated() && rec.Email != "" && s.API != nil
}

// Status reads the record and, while pending, asks the API for the state
// before it answers, so an activation by link is seen on the first load.
func (s *Service) Status(ctx context.Context) (Status, error) {
	rec, reachable, err := s.current(ctx)
	if err != nil {
		return Status{}, err
	}
	return Status{Mode: rec.Mode, State: rec.PublicState(), Reachable: reachable, EmailMasked: MaskEmail(rec.Email)}, nil
}

// AdminStatus is Status with the cluster id and the full email.
func (s *Service) AdminStatus(ctx context.Context) (AdminStatus, error) {
	rec, reachable, err := s.current(ctx)
	if err != nil {
		return AdminStatus{}, err
	}
	return AdminStatus{
		ClusterID: rec.ClusterID, Mode: rec.Mode, State: rec.PublicState(), Reachable: reachable,
		Email: rec.Email, EmailMasked: MaskEmail(rec.Email), PendingEmail: rec.PendingEmail,
	}, nil
}

func (s *Service) current(ctx context.Context) (*Record, bool, error) {
	rec, err := s.Store.Get(ctx)
	if err != nil {
		return nil, false, err
	}
	s.remember(rec)
	if !s.needsRemote(rec) {
		return rec, true, nil
	}
	rec, reachable := s.refresh(ctx, rec)
	return rec, reachable, nil
}

// refresh sends the first /start when it is owed and reads the state from the
// API, at most every StateEvery. A call inside that window answers with the
// last reachability.
func (s *Service) refresh(ctx context.Context, rec *Record) (*Record, bool) {
	s.mu.Lock()
	if !s.lastState.IsZero() && s.now().Sub(s.lastState) < durationOr(s.StateEvery, defaultStateEvery) {
		reachable := s.reachable
		s.mu.Unlock()
		return rec, reachable
	}
	s.lastState = s.now()
	s.mu.Unlock()

	reachable := true
	if !rec.StartSent {
		err := s.API.Start(ctx, rec.ClusterID, rec.Email, s.Version)
		switch {
		case err == nil, errors.Is(err, ErrRateLimited):
			if next, uerr := s.markStartSent(ctx, rec.Email); uerr == nil {
				rec = next
			}
		case errors.Is(err, ErrUnreachable):
			reachable = false
		default:
			slog.WarnContext(ctx, "Activation: first /start refused", "cluster", ShortID(rec.ClusterID), "err", err)
		}
	}
	if reachable {
		state, err := s.API.State(ctx, rec.ClusterID)
		switch {
		case err != nil:
			reachable = !errors.Is(err, ErrUnreachable)
			slog.DebugContext(ctx, "Activation: state read failed", "cluster", ShortID(rec.ClusterID), "err", err)
		case State(state) == StateActivated:
			if next, uerr := s.markActivated(ctx); uerr == nil {
				rec = next
			} else {
				slog.WarnContext(ctx, "Activation: cannot record activation", "err", uerr)
			}
		}
	}
	s.mu.Lock()
	s.reachable = reachable
	s.mu.Unlock()
	return rec, reachable
}

func (s *Service) markStartSent(ctx context.Context, email string) (*Record, error) {
	rec, err := s.Store.Update(ctx, func(r *Record) bool {
		if r.Email != email || r.StartSent {
			return false
		}
		r.StartSent = true
		return true
	})
	s.remember(rec)
	return rec, err
}

func (s *Service) markActivated(ctx context.Context) (*Record, error) {
	rec, err := s.Store.Update(ctx, func(r *Record) bool {
		if r.State == StateActivated {
			return false
		}
		r.State = StateActivated
		return true
	})
	if err == nil {
		s.remember(rec)
		slog.InfoContext(ctx, "Cluster activated", "cluster", ShortID(rec.ClusterID))
	}
	return rec, err
}

// target is the address that a code or a resend is for: the record email
// while gated, or a pending replacement that only the super-admin may confirm
// on an activated cluster.
func (s *Service) target(ctx context.Context, admin bool) (*Record, string, error) {
	rec, err := s.Store.Get(ctx)
	if err != nil {
		return nil, "", err
	}
	s.remember(rec)
	switch {
	case s.API == nil || rec.Mode == ModeOff:
		return nil, "", ErrClosed
	case rec.Gated():
		return rec, rec.Email, nil
	case admin && rec.PendingEmail != "":
		return rec, rec.PendingEmail, nil
	default:
		return nil, "", ErrClosed
	}
}

// SubmitCode sends code to the API. While gated it records the activation;
// for a pending replacement it makes the new address the verified one.
func (s *Service) SubmitCode(ctx context.Context, code string, admin bool) (Status, error) {
	code = strings.TrimSpace(code)
	if !codeRE.MatchString(code) {
		return Status{}, ErrInvalidCode
	}
	rec, addr, err := s.target(ctx, admin)
	if err != nil {
		return Status{}, err
	}
	state, err := s.API.Code(ctx, rec.ClusterID, code)
	if err != nil {
		return Status{}, err
	}
	if state != StateActivated {
		return Status{}, &RejectedError{Status: http.StatusBadRequest, Message: "the code was not accepted"}
	}
	if rec.Gated() {
		if _, err := s.markActivated(ctx); err != nil {
			return Status{}, fmt.Errorf("record activation: %w", err)
		}
		return s.Status(ctx)
	}
	next, err := s.Store.Update(ctx, func(r *Record) bool {
		if r.PendingEmail != addr {
			return false
		}
		r.Email, r.PendingEmail = addr, ""
		return true
	})
	if err != nil {
		return Status{}, fmt.Errorf("record confirmed email: %w", err)
	}
	s.remember(next)
	slog.InfoContext(ctx, "Activation email replaced", "cluster", ShortID(next.ClusterID), "email", MaskEmail(addr))
	return s.Status(ctx)
}

// Resend asks the API to send a new code and link to the address that waits
// for confirmation.
func (s *Service) Resend(ctx context.Context, admin bool) (Status, error) {
	rec, addr, err := s.target(ctx, admin)
	if err != nil {
		return Status{}, err
	}
	if addr == "" {
		return Status{}, ErrNoEmail
	}
	if err := s.API.Start(ctx, rec.ClusterID, addr, s.Version); err != nil {
		return Status{}, err
	}
	if rec.Gated() {
		if _, err := s.markStartSent(ctx, addr); err != nil {
			return Status{}, fmt.Errorf("record resend: %w", err)
		}
	}
	return s.Status(ctx)
}

// SetEmail registers a new email with the API, which sends it a code. While
// gated the new address replaces the record email. On an activated cluster,
// which only the super-admin may change, it waits as PendingEmail and the
// verified email stays until the code for the new one is confirmed.
func (s *Service) SetEmail(ctx context.Context, email string, afterActivation bool) (Status, error) {
	email = strings.TrimSpace(email)
	if err := ValidateEmail(email); err != nil {
		return Status{}, err
	}
	rec, err := s.Store.Get(ctx)
	if err != nil {
		return Status{}, err
	}
	s.remember(rec)
	if rec.Mode == ModeOff || s.API == nil || (!afterActivation && rec.State == StateActivated) {
		return Status{}, ErrClosed
	}
	if err := s.API.Start(ctx, rec.ClusterID, email, s.Version); err != nil {
		return Status{}, err
	}
	next, err := s.Store.Update(ctx, func(r *Record) bool {
		if r.State == StateActivated {
			r.PendingEmail = email
			return true
		}
		r.Email, r.PendingEmail, r.StartSent = email, "", true
		return true
	})
	if err != nil {
		return Status{}, fmt.Errorf("record email: %w", err)
	}
	s.remember(next)
	slog.InfoContext(ctx, "Activation email sent a code", "cluster", ShortID(next.ClusterID), "email", MaskEmail(email),
		"pending", next.PendingEmail != "")
	return s.Status(ctx)
}

// UpdateStatus returns the latest release. One gateway claims each hourly
// check with a revision-checked write before it calls the API, so concurrent
// reads and failed calls do not call again inside the hour.
func (s *Service) UpdateStatus(ctx context.Context) (UpdateStatus, error) {
	rec, err := s.Store.Get(ctx)
	if err != nil {
		return UpdateStatus{}, err
	}
	out := UpdateStatus{Current: s.Version}
	if rec.Mode == ModeOff || s.API == nil {
		return out, nil
	}
	if s.due(rec) {
		claimed := false
		now := s.now().UTC()
		next, cerr := s.Store.Update(ctx, func(r *Record) bool {
			claimed = s.due(r)
			if claimed {
				r.LatestCheckedAt = now
			}
			return claimed
		})
		switch {
		case cerr != nil:
			slog.WarnContext(ctx, "Activation: cannot claim the release check", "err", cerr)
		case claimed:
			rec = s.checkRelease(ctx, next)
		default:
			rec = next
		}
	}
	out.Latest, out.ChangelogURL = rec.Latest, rec.ChangelogURL
	out.UpdateAvailable = newer(rec.Latest, s.Version)
	return out, nil
}

// due reports whether the last release check is an hour old or more.
func (s *Service) due(rec *Record) bool {
	return rec.LatestCheckedAt.IsZero() || s.now().Sub(rec.LatestCheckedAt) >= updateCacheFor
}

// checkRelease calls /status once and stores a successful answer.
func (s *Service) checkRelease(ctx context.Context, rec *Record) *Record {
	latest, err := s.API.Status(ctx, rec.ClusterID, s.Version)
	if err != nil {
		slog.DebugContext(ctx, "Activation: release status read failed", "err", err)
		return rec
	}
	at := s.now().UTC()
	next, err := s.Store.Update(ctx, func(r *Record) bool {
		r.Latest, r.ChangelogURL, r.LatestAt = latest.Latest, latest.ChangelogURL, at
		return true
	})
	if err != nil {
		slog.WarnContext(ctx, "Activation: cannot cache release status", "err", err)
		cp := *rec
		cp.Latest, cp.ChangelogURL = latest.Latest, latest.ChangelogURL
		return &cp
	}
	return next
}

// newer reports whether latest is a later release than current.
func newer(latest, current string) bool {
	l, ok := releasebuild.Parse(withV(latest))
	if !ok {
		return false
	}
	c, ok := releasebuild.Parse(withV(current))
	if !ok {
		return false
	}
	return l.Compare(c) > 0
}

func withV(version string) string {
	if version == "" || strings.HasPrefix(version, "v") {
		return version
	}
	return "v" + version
}
