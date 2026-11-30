// Package rdsgw is the on-VM SigV4 client the rds-agent uses to reach the AWS
// gateway over HTTPS, keeping NATS host-internal. Unlike internal/ecsgw it
// speaks the AWS Query protocol: a form-encoded Action= POST answered with the
// IAM-style <ActionResponse><ActionResult> envelope.
package rdsgw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/internal/gwsign"
)

const (
	// The SigV4 credential scope. The gateway routes on the scope rather than
	// the path, so this is what selects the RDS surface.
	signingService = "rds"
	// The gateway ignores the version, but real RDS rejects a request without
	// one and this client stays pointable there.
	apiVersion = "2014-10-31"
	// Room for the command long poll; per-call deadlines ride the context.
	defaultTimeout = 40 * time.Second
)

// Client sends SigV4-signed RDS Query calls to the gateway. One client is
// reused for register/heartbeat/bootstrap/poll.
type Client struct {
	baseURL    string
	signer     *gwsign.Signer
	region     string
	httpClient *http.Client
}

// New builds a TLS 1.3 client for baseURL. caPath optionally pins the gateway
// TLS CA; empty relies on the system trust store. region defaults to us-east-1,
// since SigV4 requires a non-empty one.
func New(baseURL, caPath string, signer *gwsign.Signer, region string, timeout time.Duration) (*Client, error) {
	if baseURL == "" {
		return nil, fmt.Errorf("rdsgw: baseURL is required")
	}
	if signer == nil {
		return nil, fmt.Errorf("rdsgw: signer is required")
	}
	if region == "" {
		region = "us-east-1"
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	httpClient, err := gwsign.GatewayHTTPClient(caPath, timeout)
	if err != nil {
		return nil, fmt.Errorf("rdsgw: %w", err)
	}

	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		signer:     signer,
		region:     region,
		httpClient: httpClient,
	}, nil
}

// APIError is a non-2xx gateway response. Code is the AWS error code, so a
// caller branches on the failure class rather than matching message text.
type APIError struct {
	Action     string
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" && e.Message != e.Code {
		return fmt.Sprintf("rds %s: %s (%s, HTTP %d)", e.Action, e.Message, e.Code, e.StatusCode)
	}
	return fmt.Sprintf("rds %s: %s (HTTP %d)", e.Action, e.Code, e.StatusCode)
}

// Call POSTs action and decodes its <ActionResult> into out, which may be nil.
// params carries the action's own arguments; Action and Version are set here.
// A non-2xx yields an *APIError. No retry; callers wrap.
func (c *Client) Call(ctx context.Context, action string, params url.Values, out any) error {
	form := make(url.Values, len(params)+2)
	maps.Copy(form, params)
	form.Set("Action", action)
	form.Set("Version", apiVersion)
	body := []byte(form.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create %s request: %w", action, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")

	sum := sha256.Sum256(body)
	if err := c.signer.Sign(req, hex.EncodeToString(sum[:]), signingService, c.region); err != nil {
		return fmt.Errorf("sign %s request: %w", action, err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send %s request: %w", action, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read %s response: %w", action, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(action, resp.StatusCode, respBody)
	}
	if out == nil {
		return nil
	}
	if err := gwsign.DecodeQueryResult(respBody, action, out); err != nil {
		return fmt.Errorf("decode %s response: %w", action, err)
	}
	return nil
}

// A body that is not the expected envelope still yields an APIError with the
// status and raw text, so a proxy failing ahead of the gateway is reported.
func parseAPIError(action string, status int, body []byte) error {
	apiErr := &APIError{Action: action, StatusCode: status}
	if code, message, ok := gwsign.ParseQueryError(body); ok {
		apiErr.Code = code
		apiErr.Message = message
		return apiErr
	}
	apiErr.Code = fmt.Sprintf("HTTP%d", status)
	apiErr.Message = strings.TrimSpace(string(body))
	return apiErr
}
