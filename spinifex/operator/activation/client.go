package activation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the activation API on mulgadc.com.
	DefaultBaseURL = "https://mulgadc.com/api/activation"
	// EnvBaseURL overrides DefaultBaseURL.
	EnvBaseURL = "SPX_ACTIVATION_URL"

	clientTimeout  = 3 * time.Second
	clientAttempts = 3
	clientBackoff  = 250 * time.Millisecond
	maxAnswerBytes = 64 << 10
)

var (
	// ErrUnreachable is a timeout, a network error, a 404 or a 5xx: the API
	// cannot answer, so the cluster state stays as it is.
	ErrUnreachable = errors.New("activation service unreachable")
	// ErrRateLimited is a 429 from the API.
	ErrRateLimited = errors.New("activation service rate limit")
)

// RejectedError is a 4xx answer other than 404 and 429, such as a wrong code.
type RejectedError struct {
	Status  int
	Message string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("activation service refused the request (HTTP %d): %s", e.Status, e.Message)
}

// Client calls the activation API.
type Client struct {
	BaseURL  string
	HTTP     *http.Client
	Attempts int
	Backoff  time.Duration
}

// NewClient returns a client for SPX_ACTIVATION_URL or DefaultBaseURL with a
// 3 s timeout and three tries.
func NewClient() *Client {
	base := strings.TrimSpace(os.Getenv(EnvBaseURL))
	if base == "" {
		base = DefaultBaseURL
	}
	return &Client{
		BaseURL:  strings.TrimRight(base, "/"),
		HTTP:     &http.Client{Timeout: clientTimeout},
		Attempts: clientAttempts,
		Backoff:  clientBackoff,
	}
}

// Start registers the cluster email and sends a new code and link.
func (c *Client) Start(ctx context.Context, clusterID, email, version string) error {
	body := map[string]string{"cluster_id": clusterID, "email": email, "version": version}
	return c.do(ctx, http.MethodPost, "/start", nil, body, nil)
}

// Code submits a code and returns the state the API reports.
func (c *Client) Code(ctx context.Context, clusterID, code string) (State, error) {
	var out struct {
		State State `json:"state"`
	}
	err := c.do(ctx, http.MethodPost, "/code", nil, map[string]string{"cluster_id": clusterID, "code": code}, &out)
	return out.State, err
}

// State returns pending, activated or unknown.
func (c *Client) State(ctx context.Context, clusterID string) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	err := c.do(ctx, http.MethodGet, "/state", url.Values{"cluster_id": {clusterID}}, nil, &out)
	return out.State, err
}

// LatestRelease is the /status answer.
type LatestRelease struct {
	Latest       string `json:"latest"`
	ChangelogURL string `json:"changelog_url"`
}

// Status returns the latest release and the changelog link for the cluster.
func (c *Client) Status(ctx context.Context, clusterID, version string) (LatestRelease, error) {
	var out LatestRelease
	err := c.do(ctx, http.MethodGet, "/status", url.Values{"cluster_id": {clusterID}, "version": {version}}, nil, &out)
	return out, err
}

// do sends one call, retrying a network error or a 5xx with a doubling backoff.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("encode activation request: %w", err)
		}
	}
	target := c.BaseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	attempts := max(c.Attempts, 1)
	var lastErr error
	for i := range attempts {
		if i > 0 {
			t := time.NewTimer(c.Backoff << (i - 1))
			select {
			case <-ctx.Done():
				t.Stop()
				return fmt.Errorf("%w: %w", ErrUnreachable, ctx.Err())
			case <-t.C:
			}
		}
		retry, err := c.once(ctx, method, target, payload, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry {
			return err
		}
	}
	return lastErr
}

func (c *Client) once(ctx context.Context, method, target string, payload []byte, out any) (retry bool, err error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return false, fmt.Errorf("%w: cannot build the %s request", ErrUnreachable, method)
	}
	endpoint := method + " " + req.URL.Path
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: clientTimeout}
	if c.HTTP != nil {
		cp := *c.HTTP
		client = &cp
	}
	// A redirect would send the URL, cluster id and all, to another origin
	// in its Referer, so the 3xx is answered as is and treated as a failure.
	client.CheckRedirect = noRedirect
	resp, err := client.Do(req)
	if err != nil {
		return ctx.Err() == nil, fmt.Errorf("%w: %s: %w", ErrUnreachable, endpoint, transportCause(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return true, fmt.Errorf("%w: %s: read answer: %w", ErrUnreachable, endpoint, transportCause(err))
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		if out == nil {
			return false, nil
		}
		if err := json.Unmarshal(data, out); err != nil {
			return false, fmt.Errorf("%w: decode answer: %w", ErrUnreachable, err)
		}
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return false, ErrRateLimited
	case resp.StatusCode == http.StatusNotFound:
		return false, fmt.Errorf("%w: %s: HTTP 404", ErrUnreachable, endpoint)
	case resp.StatusCode >= 500:
		return true, fmt.Errorf("%w: %s: HTTP %d", ErrUnreachable, endpoint, resp.StatusCode)
	case resp.StatusCode >= 400:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return false, &RejectedError{Status: resp.StatusCode, Message: e.Error}
	default:
		return false, fmt.Errorf("%w: %s: unexpected HTTP %d", ErrUnreachable, endpoint, resp.StatusCode)
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// transportCause drops the request URL, which carries the cluster id in its
// query, from an HTTP client error and keeps the underlying failure.
func transportCause(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}
