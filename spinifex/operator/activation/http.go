package activation

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	ingresshttp "github.com/mulgadc/spinifex/spinifex/ingress/http"
)

// PublicPath is where the gateway serves the activation route before SigV4.
const PublicPath = "/console/activation"

const (
	postLimit      = 10
	postWindow     = time.Minute
	maxPostBytes   = 4 << 10
	limiterPrune   = 1024
	msgNotReady    = "The activation state is not ready. Try again."
	msgUnreachable = "The activation service cannot be reached. Try again."
	msgRateLimit   = "Too many attempts. Wait a minute and try again."
	msgClosed      = "This cluster is already activated or does not use activation."
	msgBadRequest  = "The request is not valid."
)

// Handler serves GET and POST on PublicPath. It shows only the masked email,
// and a POST cannot change an activated cluster.
type Handler struct {
	Service *Service
	limiter *limiter
}

// NewHandler returns the public handler with a limit of 10 changes a minute
// for each source address.
func NewHandler(s *Service) *Handler {
	return &Handler{Service: s, limiter: newLimiter(s.now, postLimit, postWindow)}
}

type postBody struct {
	Action string `json:"action"`
	Code   string `json:"code"`
	Email  string `json:"email"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		st, err := h.Service.Status(r.Context())
		if err != nil {
			slog.WarnContext(r.Context(), "Activation: status unavailable", "err", err)
			writeError(w, http.StatusServiceUnavailable, msgNotReady)
			return
		}
		h.writeStatus(w, st)
	case http.MethodPost:
		if !h.limiter.allow(sourceIP(r)) {
			writeError(w, http.StatusTooManyRequests, msgRateLimit)
			return
		}
		var body postBody
		if err := json.NewDecoder(io.LimitReader(r.Body, maxPostBytes)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, msgBadRequest)
			return
		}
		var st Status
		var err error
		switch body.Action {
		case "code":
			st, err = h.Service.SubmitCode(r.Context(), body.Code, false)
		case "resend":
			st, err = h.Service.Resend(r.Context(), false)
		case "email":
			st, err = h.Service.SetEmail(r.Context(), body.Email, false)
		default:
			writeError(w, http.StatusBadRequest, msgBadRequest)
			return
		}
		if err != nil {
			status, msg := ErrorStatus(err)
			if status >= 500 {
				slog.WarnContext(r.Context(), "Activation: action failed", "action", body.Action, "err", err)
			}
			writeError(w, status, msg)
			return
		}
		h.writeStatus(w, st)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) writeStatus(w http.ResponseWriter, st Status) {
	if st.Mode != ModeRequired || st.State == StateActivated {
		w.Header().Del(HeaderName)
	}
	writeJSON(w, http.StatusOK, st)
}

// ErrorStatus maps an action error to an HTTP status and a message the
// console can show.
func ErrorStatus(err error) (int, string) {
	var rejected *RejectedError
	switch {
	case errors.As(err, &rejected):
		return http.StatusBadRequest, rejected.Message
	case errors.Is(err, ErrInvalidCode):
		return http.StatusBadRequest, ErrInvalidCode.Error()
	case errors.Is(err, ErrInvalidEmail):
		return http.StatusBadRequest, "Enter a valid email address."
	case errors.Is(err, ErrNoEmail):
		return http.StatusBadRequest, "Set an email first."
	case errors.Is(err, ErrClosed):
		return http.StatusConflict, msgClosed
	case errors.Is(err, ErrEmailChanged):
		return http.StatusConflict, "The email changed. Enter the code sent to the new email."
	case errors.Is(err, ErrRateLimited):
		return http.StatusTooManyRequests, msgRateLimit
	case errors.Is(err, ErrUnreachable):
		return http.StatusServiceUnavailable, msgUnreachable
	default:
		return http.StatusServiceUnavailable, msgNotReady
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

// sourceIP is the browser's address: X-Real-IP when the console proxy on
// loopback set it, else the connection address, so a client cannot pick its
// own rate-limit bucket.
func sourceIP(r *http.Request) string {
	return ingresshttp.RequestClientIP(r)
}

// limiter allows limit calls for each key in a fixed window.
type limiter struct {
	mu     sync.Mutex
	now    func() time.Time
	limit  int
	window time.Duration
	hits   map[string]*window
}

type window struct {
	start time.Time
	n     int
}

func newLimiter(now func() time.Time, limit int, win time.Duration) *limiter {
	return &limiter{now: now, limit: limit, window: win, hits: map[string]*window{}}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.hits) >= limiterPrune {
		for k, w := range l.hits {
			if now.Sub(w.start) >= l.window {
				delete(l.hits, k)
			}
		}
	}
	w, ok := l.hits[key]
	if !ok || now.Sub(w.start) >= l.window {
		l.hits[key] = &window{start: now, n: 1}
		return true
	}
	if w.n >= l.limit {
		return false
	}
	w.n++
	return true
}
