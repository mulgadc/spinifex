package spinifexui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/arn"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/golang-jwt/jwt/v5"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// HostedSignIn configures the experimental direct OIDC entry for one
// provider, one existing account and one role. A nil value keeps it off.
type HostedSignIn struct {
	Issuer      string
	ClientID    string
	RedirectURI string
	RoleARN     string
	Subject     string
	// Origin is the console origin that browser requests must carry.
	Origin string
	// Thumbprints is the provider record's list for the O-18 fallback.
	Thumbprints []string
	// Discovery holds the issuer trust and network for every issuer request.
	Discovery oidcdiscovery.Config
	// IssuerClient reaches the token endpoint; nil builds one from Discovery.
	IssuerClient *http.Client
	Now          func() time.Time
	// RecordEvents keeps a sanitized record of each request for a test
	// fixture. When it is off, the console keeps no record.
	RecordEvents bool
	// IdleLimit ends a session with no request other than a poll for this
	// long. Zero keeps only the fixed limits.
	IdleLimit time.Duration
	// MaxLifetime ends a session this long after sign-in. Zero or a value
	// above the 12 hour federation cap gives the cap.
	MaxLifetime time.Duration
	// Store keeps the state in a sealed console KV entry. When it is set the
	// broker keeps no state in memory.
	Store *HostedKVStore
	// Region and ProxyCACert are the console-only inputs that replace the
	// shared node configuration for a hosted console.
	Region      string
	ProxyCACert string

	broker *hostedBroker
}

// HostedEvent is a sanitized record of one hosted request. It holds no code,
// state, nonce, token, cookie value or credential.
type HostedEvent struct {
	Route          string `json:"route"`
	Method         string `json:"method"`
	SecFetchSite   string `json:"sec_fetch_site,omitempty"`
	Origin         string `json:"origin"`
	HadSession     bool   `json:"had_session"`
	SessionCreated bool   `json:"session_created,omitempty"`
	Action         string `json:"action,omitempty"`
	Status         int    `json:"status"`
	Outcome        string `json:"outcome"`
}

// Events returns the sanitized events so far.
func (h *HostedSignIn) Events() []HostedEvent {
	if h == nil || h.broker == nil {
		return nil
	}
	h.broker.mu.Lock()
	defer h.broker.mu.Unlock()
	return append([]HostedEvent(nil), h.broker.events...)
}

const (
	hostedTxnCookie     = "__Host-spx-oidc-txn"
	hostedPendingCookie = "__Host-spx-oidc-pending"
	hostedSessionCookie = "__Host-spx-console"
	hostedTxnWindow     = 10 * time.Minute
	hostedPendingWindow = 2 * time.Minute
	hostedSessionCap    = 12 * time.Hour
	hostedBodyLimit     = 1 << 20
	// hostedStoreBudget bounds one store change, as the dashboard polls
	// every five seconds.
	hostedStoreBudget = 5 * time.Second
)

type hostedTxn struct {
	state, nonce, verifier string
	expiry                 time.Time
}

type hostedPending struct {
	creds *sts.Credentials
	// identity is the verified role identity without the sign-in session name.
	identity     string
	arn, account string
	expiry       time.Time
	stsEnd       time.Time
}

type hostedNonce struct {
	pending, newIdentity, existing string
}

type hostedSession struct {
	creds        *sts.Credentials
	identity     string
	arn, account string
	expiry       time.Time
	lastActive   time.Time
}

// hostedBroker serves the hosted sign-in. Without a configured store its
// maps are a single-process fixture for synthetic local credentials.
type hostedBroker struct {
	cfg       *HostedSignIn
	gateway   string
	region    string
	transport http.RoundTripper
	issuer    *http.Client
	resolver  *oidcdiscovery.Resolver
	roleARN   arn.ARN
	table     *hostedTable
	state     hostedState
	// afterVerify runs between the gateway check and the redeem change.
	// Tests use it to change the store at that point.
	afterVerify func()

	mu       sync.Mutex
	txns     map[string]*hostedTxn
	pending  map[string]*hostedPending
	nonces   map[string]hostedNonce
	sessions map[string]*hostedSession
	events   []HostedEvent
}

func newHostedBroker(cfg *HostedSignIn, gateway, region string, transport http.RoundTripper) (*hostedBroker, error) {
	role, err := arn.Parse(cfg.RoleARN)
	if err != nil || role.AccountID == "" || !strings.HasPrefix(role.Resource, "role/") {
		return nil, errors.New("hosted sign-in role ARN is not a role ARN")
	}
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURI == "" || cfg.Subject == "" || cfg.Origin == "" {
		return nil, errors.New("hosted sign-in needs issuer, client, redirect URI, subject and origin")
	}
	if cfg.IdleLimit < 0 || cfg.MaxLifetime < 0 || (cfg.IdleLimit > 0 && cfg.MaxLifetime > 0 && cfg.IdleLimit > cfg.MaxLifetime) {
		return nil, errors.New("hosted sign-in idle limit and maximum lifetime must be positive, with the idle limit not above the maximum")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	issuer := cfg.IssuerClient
	if issuer == nil {
		issuer = issuerClient(cfg.Discovery)
	}
	table, err := newHostedTable()
	if err != nil {
		return nil, err
	}
	b := &hostedBroker{
		cfg: cfg, gateway: gateway, region: region, transport: transport, table: table,
		issuer: issuer, resolver: oidcdiscovery.New(cfg.Discovery), roleARN: role,
		txns: map[string]*hostedTxn{}, pending: map[string]*hostedPending{},
		nonces: map[string]hostedNonce{}, sessions: map[string]*hostedSession{},
	}
	b.state = memState{b}
	if cfg.Store != nil {
		kv, err := newKVState(cfg, cfg.Store)
		if err != nil {
			return nil, err
		}
		b.state = kv
	}
	cfg.broker = b
	return b, nil
}

// issuerClient reaches the token and authorization metadata with the same
// roots and network as discovery and keys.
func issuerClient(cfg oidcdiscovery.Config) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: cfg.Roots, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves},
			DialContext: func(ctx context.Context, network, hostport string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(hostport)
				if err != nil {
					return nil, err
				}
				if cfg.LookupNetIP != nil {
					addrs, err := cfg.LookupNetIP(ctx, "ip", host)
					if err != nil || len(addrs) == 0 {
						return nil, errors.New("issuer host does not resolve")
					}
					hostport = net.JoinHostPort(addrs[0].String(), port)
				}
				if cfg.DialContext != nil {
					return cfg.DialContext(ctx, network, hostport)
				}
				return dialer.DialContext(ctx, network, hostport)
			},
		},
	}
}

func (b *hostedBroker) register(mux *http.ServeMux, keyProxy http.Handler) {
	mux.HandleFunc("GET /auth/oidc/start", b.start)
	mux.HandleFunc("GET /auth/oidc/callback", b.callback)
	mux.HandleFunc("GET /auth/oidc/landing", b.landing)
	mux.HandleFunc("GET /auth/oidc/continue", b.cont)
	mux.HandleFunc("POST /auth/oidc/redeem", b.redeem)
	mux.HandleFunc("GET /auth/oidc/hosted.js", b.script)
	mux.HandleFunc("GET /auth/oidc/assets/{name}", b.assets)
	mux.HandleFunc("GET /auth/session", b.session)
	mux.HandleFunc("POST /auth/signout", b.signout)
	mux.Handle("/proxy/awsgw/", namedRoute("ui.proxy.awsgw", b.proxy(keyProxy)))
}

func (b *hostedBroker) record(r *http.Request, route string, status int, created bool, action, outcome string) {
	if !b.cfg.RecordEvents {
		return
	}
	_, serr := r.Cookie(hostedSessionCookie)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, HostedEvent{
		Route: route, Method: r.Method, SecFetchSite: r.Header.Get("Sec-Fetch-Site"), Origin: b.originClass(r),
		HadSession: serr == nil, SessionCreated: created, Action: action, Status: status, Outcome: outcome,
	})
}

func (b *hostedBroker) fail(w http.ResponseWriter, r *http.Request, route string, status int, outcome string) {
	b.record(r, route, status, false, "", outcome)
	http.Error(w, http.StatusText(status), status)
}

// originClass keeps a foreign Origin value out of the record.
func (b *hostedBroker) originClass(r *http.Request) string {
	switch o, ok := r.Header["Origin"]; {
	case !ok:
		return "absent"
	case len(o) == 1 && o[0] == "null":
		return "null"
	case len(o) == 1 && o[0] == b.cfg.Origin:
		return "expected"
	}
	return "other"
}

func (b *hostedBroker) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return o == b.cfg.Origin
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

type issuerMetadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
}

// metadata reads the endpoints from the configured issuer only. Each one must
// be an https URL under the issuer.
func (b *hostedBroker) metadata(ctx context.Context) (*issuerMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(b.cfg.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, errors.New("issuer is not a valid URL")
	}
	resp, err := b.issuer.Do(req)
	if err != nil {
		return nil, errors.New("discovery request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery returned %d", resp.StatusCode)
	}
	var md issuerMetadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&md); err != nil {
		return nil, errors.New("discovery document is not JSON")
	}
	prefix := strings.TrimSuffix(b.cfg.Issuer, "/") + "/"
	if md.Issuer != b.cfg.Issuer || !strings.HasPrefix(md.AuthorizationEndpoint, prefix) || !strings.HasPrefix(md.TokenEndpoint, prefix) {
		return nil, errors.New("discovery does not match the configured issuer")
	}
	return &md, nil
}

func (b *hostedBroker) start(w http.ResponseWriter, r *http.Request) {
	const route = "start"
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	md, err := b.metadata(r.Context())
	if err != nil {
		slog.Warn("Hosted sign-in discovery failed", "issuer_host", oidcdiscovery.LogHost(b.cfg.Issuer), "error", err)
		b.fail(w, r, route, http.StatusBadGateway, "discovery failed")
		return
	}
	id, e1 := randomToken()
	state, e2 := randomToken()
	nonce, e3 := randomToken()
	verifier, e4 := randomToken()
	if err := errors.Join(e1, e2, e3, e4); err != nil {
		b.fail(w, r, route, http.StatusInternalServerError, "no randomness")
		return
	}
	expiry := b.cfg.Now().Add(hostedTxnWindow)
	ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer cancel()
	if err := b.state.putTxn(ctx, id, &hostedTxn{state: state, nonce: nonce, verifier: verifier, expiry: expiry}); err != nil {
		b.storeFail(w, r, route, err)
		return
	}

	challenge := sha256.Sum256([]byte(verifier))
	auth, err := url.Parse(md.AuthorizationEndpoint)
	if err != nil {
		b.fail(w, r, route, http.StatusBadGateway, "authorization endpoint is not a valid URL")
		return
	}
	q := auth.Query()
	q.Set("response_type", "code")
	q.Set("client_id", b.cfg.ClientID)
	q.Set("redirect_uri", b.cfg.RedirectURI)
	q.Set("scope", "openid")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	auth.RawQuery = q.Encode()

	// The provider returns cross-site, so the transaction cookie is Lax.
	http.SetCookie(w, &http.Cookie{Name: hostedTxnCookie, Value: id, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(hostedTxnWindow / time.Second)})
	b.record(r, route, http.StatusFound, false, "", "transaction started")
	http.Redirect(w, r, auth.String(), http.StatusFound)
}

// takeTxn removes the transaction named by the cookie when state is its
// state, so a state is used once and a stale callback leaves it usable.
func (b *hostedBroker) takeTxn(ctx context.Context, r *http.Request, state string) (*hostedTxn, txnOutcome, error) {
	id := ""
	if c, err := r.Cookie(hostedTxnCookie); err == nil {
		id = c.Value
	}
	if id == "" {
		return nil, txnNone, nil
	}
	return b.state.takeTxn(ctx, id, state)
}

// storeFail refuses a request that the store could not decide.
func (b *hostedBroker) storeFail(w http.ResponseWriter, r *http.Request, route string, err error) {
	b.fail(w, r, route, http.StatusServiceUnavailable, storeOutcome(err))
}

// storeOutcome is the fixed log class of a store error.
func storeOutcome(err error) string {
	switch {
	case errors.Is(err, errHostedUncertain):
		return "store result unknown"
	case errors.Is(err, errHostedFull):
		return "store full"
	case errors.Is(err, errHostedBusy):
		return "store busy"
	}
	return "store unavailable"
}

func (b *hostedBroker) callback(w http.ResponseWriter, r *http.Request) {
	const route = "callback"
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer cancel()
	txn, outcome, err := b.takeTxn(ctx, r, q.Get("state"))
	if err != nil {
		b.storeFail(w, r, route, err)
		return
	}
	switch outcome {
	case txnTaken:
	case txnNone:
		b.fail(w, r, route, http.StatusForbidden, "no live transaction")
		return
	case txnStateDiffers:
		b.fail(w, r, route, http.StatusForbidden, "state mismatch")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: hostedTxnCookie, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: -1})
	code := q.Get("code")
	if code == "" {
		b.fail(w, r, route, http.StatusForbidden, "no authorization code")
		return
	}
	idToken, err := b.exchangeCode(r.Context(), code, txn.verifier)
	if err != nil {
		slog.Warn("Hosted sign-in code exchange failed", "issuer_host", oidcdiscovery.LogHost(b.cfg.Issuer), "error", err)
		b.fail(w, r, route, http.StatusForbidden, "code exchange failed")
		return
	}
	if err := b.verifyIDToken(r.Context(), idToken, txn.nonce); err != nil {
		slog.Warn("Hosted sign-in ID token refused", "issuer_host", oidcdiscovery.LogHost(b.cfg.Issuer), "reason", err.Error())
		b.fail(w, r, route, http.StatusForbidden, "ID token refused: "+err.Error())
		return
	}
	out, err := b.assumeRole(r.Context(), idToken)
	if err != nil {
		b.fail(w, r, route, http.StatusForbidden, "STS refused the token")
		return
	}
	assumed := aws.StringValue(out.AssumedRoleUser.Arn)
	if !b.expectedRole(assumed) {
		b.fail(w, r, route, http.StatusForbidden, "STS returned another role")
		return
	}
	pid, err := randomToken()
	if err != nil {
		b.fail(w, r, route, http.StatusInternalServerError, "no randomness")
		return
	}
	now := b.cfg.Now()
	stsEnd := aws.TimeValue(out.Credentials.Expiration)
	pctx, pcancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer pcancel()
	if err := b.state.putPending(pctx, pid, &hostedPending{creds: out.Credentials, identity: assumed[:strings.LastIndex(assumed, "/")],
		arn: assumed, account: b.roleARN.AccountID, expiry: now.Add(hostedPendingWindow), stsEnd: stsEnd}); err != nil {
		b.storeFail(w, r, route, err)
		return
	}
	http.SetCookie(w, hostCookie(hostedPendingCookie, pid, hostedPendingWindow))
	b.record(r, route, http.StatusSeeOther, false, "", "pending session set")
	http.Redirect(w, r, "/auth/oidc/landing", http.StatusSeeOther)
}

func (b *hostedBroker) exchangeCode(ctx context.Context, code, verifier string) (string, error) {
	md, err := b.metadata(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {b.cfg.RedirectURI},
		"client_id": {b.cfg.ClientID}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("token endpoint is not a valid URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := b.issuer.Do(req)
	if err != nil {
		return "", errors.New("token request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}
	var body struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil || body.IDToken == "" {
		return "", errors.New("token response has no ID token")
	}
	return body.IDToken, nil
}

func (b *hostedBroker) verifyIDToken(ctx context.Context, raw, nonce string) error {
	provider, err := b.resolver.Resolve(ctx, b.cfg.Issuer, b.cfg.Thumbprints)
	if err != nil {
		return errors.New("issuer keys unavailable")
	}
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		for _, k := range provider.Keys {
			if k.KID == kid {
				return k.Public, nil
			}
		}
		return nil, errors.New("unknown key")
	}, jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384", "ES512"}),
		jwt.WithIssuer(b.cfg.Issuer), jwt.WithAudience(b.cfg.ClientID), jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(), jwt.WithLeeway(30*time.Second), jwt.WithTimeFunc(b.cfg.Now))
	if err != nil {
		return errors.New("signature or registered claims invalid")
	}
	if got, _ := claims["nonce"].(string); subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) != 1 {
		return errors.New("nonce mismatch")
	}
	if azp, ok := claims["azp"].(string); ok && azp != b.cfg.ClientID {
		return errors.New("authorized party mismatch")
	}
	if sub, _ := claims["sub"].(string); sub != b.cfg.Subject {
		return errors.New("subject not bound")
	}
	return nil
}

var errGatewayUnavailable = errors.New("gateway unavailable")

// gatewayClient carries the STS calls. It follows no redirect, so a session
// token or web identity token goes only to the verified gateway.
func (b *hostedBroker) gatewayClient() *http.Client {
	return &http.Client{Transport: b.transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// verifyPending asks the gateway who the pending credentials are. Only the
// exact pending role session in the configured account and role passes.
func (b *hostedBroker) verifyPending(ctx context.Context, p *hostedPending) error {
	sess, err := session.NewSession(&aws.Config{
		Credentials: credentials.NewStaticCredentials(aws.StringValue(p.creds.AccessKeyId),
			aws.StringValue(p.creds.SecretAccessKey), aws.StringValue(p.creds.SessionToken)),
		Endpoint:   aws.String("https://" + b.gateway),
		Region:     aws.String(b.region),
		HTTPClient: b.gatewayClient(),
		MaxRetries: aws.Int(0),
	})
	if err != nil {
		return errGatewayUnavailable
	}
	out, err := sts.New(sess).GetCallerIdentityWithContext(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		var rf awserr.RequestFailure
		if errors.As(err, &rf) && rf.StatusCode() >= 400 && rf.StatusCode() < 500 && rf.StatusCode() != http.StatusTooManyRequests {
			return errors.New("identity refused")
		}
		return errGatewayUnavailable
	}
	if aws.StringValue(out.Arn) != p.arn || aws.StringValue(out.Account) != p.account || !b.expectedRole(p.arn) {
		return errors.New("identity differs")
	}
	return nil
}

func (b *hostedBroker) assumeRole(ctx context.Context, idToken string) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	// Each sign-in gets its own session name, so a write names one sign-in.
	// The name is a random audit ID, never a credential.
	audit := make([]byte, 8)
	if _, err := rand.Read(audit); err != nil {
		return nil, errors.New("no randomness")
	}
	sess, err := session.NewSession(&aws.Config{
		Credentials: credentials.AnonymousCredentials,
		Endpoint:    aws.String("https://" + b.gateway),
		Region:      aws.String(b.region),
		HTTPClient:  b.gatewayClient(),
		MaxRetries:  aws.Int(0),
	})
	if err != nil {
		return nil, err
	}
	out, err := sts.New(sess).AssumeRoleWithWebIdentityWithContext(ctx, &sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(b.cfg.RoleARN),
		RoleSessionName:  aws.String("hosted-console-" + hex.EncodeToString(audit)),
		WebIdentityToken: aws.String(idToken),
	})
	if err != nil {
		return nil, err
	}
	if out.Credentials == nil || out.AssumedRoleUser == nil {
		return nil, errors.New("no credentials")
	}
	return out, nil
}

// expectedRole accepts only an assumed-role session of the configured role in
// the configured account.
func (b *hostedBroker) expectedRole(assumed string) bool {
	a, err := arn.Parse(assumed)
	if err != nil || a.Service != "sts" || a.AccountID != b.roleARN.AccountID {
		return false
	}
	parts := strings.Split(a.Resource, "/")
	roleName := b.roleARN.Resource[strings.LastIndex(b.roleARN.Resource, "/")+1:]
	return len(parts) == 3 && parts[0] == "assumed-role" && parts[1] == roleName
}

//go:embed hosted/hosted.css hosted/mark.svg hosted/geist.woff2
var hostedAssets embed.FS

// hostedLayout is the one branded page for the landing link and the redeem form.
// Styles and images come from same-origin files, as the console CSP requires.
var hostedLayout = template.Must(template.New("layout").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="dark">
<title>Signing in - Spinifex</title>
<link rel="icon" href="/auth/oidc/assets/mark.svg" type="image/svg+xml">
<link rel="stylesheet" href="/auth/oidc/assets/hosted.css">
<script src="/auth/oidc/hosted.js" defer></script></head>
<body><header class="spx-bar"><img class="spx-mark" src="/auth/oidc/assets/mark.svg" alt="">Spinifex</header>
<main class="spx-wrap"><section class="spx-card" aria-labelledby="spx-title">
<h1 id="spx-title" class="spx-status" role="status"><span class="spx-spinner" aria-hidden="true"></span>Signing in to the console</h1>
{{template "action" .}}
<p class="spx-hint">If the page does not continue, select Continue.</p>
</section></main></body></html>`))

var hostedLandingPage = template.Must(template.Must(hostedLayout.Clone()).Parse(
	`{{define "action"}}<a id="continue" class="spx-btn" href="/auth/oidc/continue">Continue</a>{{end}}`))

var hostedContinuePage = template.Must(template.Must(hostedLayout.Clone()).Parse(`{{define "action"}}<form id="redeem" class="spx-form" method="post" action="/auth/oidc/redeem">
<input type="hidden" name="nonce" value="{{.}}">
<button class="spx-btn" type="submit">Continue</button>
</form>{{end}}`))

const hostedScript = `const form = document.getElementById("redeem")
if (form) form.submit()
else document.getElementById("continue")?.click()
`

func (b *hostedBroker) assets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFileFS(w, r, hostedAssets, "hosted/"+r.PathValue("name"))
}

func (b *hostedBroker) script(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, hostedScript)
}

// landing turns the cross-site return into a same-origin navigation, so the
// browser sends the strict cookies on the next request.
func (b *hostedBroker) landing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	b.record(r, "landing", http.StatusOK, false, "", "landing served")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = hostedLandingPage.Execute(w, nil)
}

// livePending returns the pending record if it has not expired. The caller
// holds b.mu.
func (b *hostedBroker) livePending(id string) *hostedPending {
	p := b.pending[id]
	if p == nil || !b.cfg.Now().Before(p.expiry) {
		return nil
	}
	return p
}

// liveSession returns the session if it has not expired or gone idle. The
// caller holds b.mu.
func (b *hostedBroker) liveSession(id string) *hostedSession {
	s := b.sessions[id]
	now := b.cfg.Now()
	if s == nil || !now.Before(s.expiry) || b.idle(now, s.lastActive) {
		return nil
	}
	return s
}

// idle reports whether the idle limit has passed since the last activity.
func (b *hostedBroker) idle(now, last time.Time) bool {
	return b.cfg.IdleLimit > 0 && !now.Before(last.Add(b.cfg.IdleLimit))
}

// sessionCookie returns the session cookie value, or "".
func sessionCookie(r *http.Request) string {
	if c, err := r.Cookie(hostedSessionCookie); err == nil {
		return c.Value
	}
	return ""
}

func (b *hostedBroker) cont(w http.ResponseWriter, r *http.Request) {
	const route = "continue"
	w.Header().Set("Cache-Control", "no-store")
	if !b.sameOrigin(r) {
		b.fail(w, r, route, http.StatusForbidden, "not same-origin")
		return
	}
	pc, err := r.Cookie(hostedPendingCookie)
	if err != nil {
		b.fail(w, r, route, http.StatusForbidden, "no pending session")
		return
	}
	nonce, err := randomToken()
	if err != nil {
		b.fail(w, r, route, http.StatusInternalServerError, "no randomness")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer cancel()
	outcome, err := b.state.issueNonce(ctx, pc.Value, sessionCookie(r), nonce)
	switch {
	case err != nil:
		b.storeFail(w, r, route, err)
		return
	case outcome == nonceNoPending:
		b.fail(w, r, route, http.StatusForbidden, "pending session expired or used")
		return
	case outcome == nonceDiffers:
		b.fail(w, r, route, http.StatusConflict, "a different identity is signed in")
		return
	}
	b.record(r, route, http.StatusOK, false, "", "nonce issued")
	// This page holds no token. With no referrer the browser sends a null
	// Origin on the redeem POST, which the exact origin check refuses.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = hostedContinuePage.Execute(w, nonce)
}

func (b *hostedBroker) redeem(w http.ResponseWriter, r *http.Request) {
	const route = "redeem"
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != b.cfg.Origin || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		b.fail(w, r, route, http.StatusForbidden, "not same-origin")
		return
	}
	pc, err := r.Cookie(hostedPendingCookie)
	if err != nil || r.ParseForm() != nil {
		b.fail(w, r, route, http.StatusForbidden, "no pending session")
		return
	}
	sid, err := randomToken()
	if err != nil {
		b.fail(w, r, route, http.StatusInternalServerError, "no randomness")
		return
	}
	nonce, current := r.PostForm.Get("nonce"), sessionCookie(r)
	ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer cancel()
	view, outcome, err := b.state.checkRedeem(ctx, nonce, pc.Value, current)
	if err != nil {
		b.storeFail(w, r, route, err)
		return
	}
	ref := ""
	if outcome == redeemCreated {
		// The gateway call stays outside the store change.
		vctx, vcancel := context.WithTimeout(r.Context(), hostedStoreBudget)
		err := b.verifyPending(vctx, view.p)
		vcancel()
		switch {
		case errors.Is(err, errGatewayUnavailable):
			b.fail(w, r, route, http.StatusServiceUnavailable, "gateway unavailable for the identity check")
			return
		case err != nil:
			// The refusal stands only once the nonce spend is acknowledged.
			switch err := b.state.spend(ctx, nonce); {
			case errors.Is(err, errHostedUncertain):
				b.restartSignIn(w, r, route)
			case err != nil:
				b.storeFail(w, r, route, err)
			default:
				b.fail(w, r, route, http.StatusForbidden, "pending credentials refused")
			}
			return
		default:
			ref = view.ref
			if b.afterVerify != nil {
				b.afterVerify()
			}
		}
	}
	// A failed check still spends the nonce, with an empty ref that matches no entry.
	s, outcome, err := b.state.redeem(ctx, nonce, pc.Value, current, sid, ref)
	switch {
	case errors.Is(err, errHostedUncertain):
		b.restartSignIn(w, r, route)
		return
	case err != nil:
		b.storeFail(w, r, route, err)
		return
	case outcome == redeemDiffers:
		b.fail(w, r, route, http.StatusConflict, "a different identity is signed in")
		return
	case outcome != redeemCreated:
		b.fail(w, r, route, http.StatusForbidden, "nonce, pending session or identity mismatch")
		return
	}
	http.SetCookie(w, hostCookie(hostedPendingCookie, "", -1))
	http.SetCookie(w, hostCookie(hostedSessionCookie, sid, s.expiry.Sub(b.cfg.Now())))
	b.record(r, route, http.StatusSeeOther, true, "", "session created")
	// The login route drops any access-key session in the browser first.
	http.Redirect(w, r, "/login?signin=sso", http.StatusSeeOther)
}

// restartSignIn answers an unknown store result. The sign-in may be used up,
// so it issues no session and starts again.
func (b *hostedBroker) restartSignIn(w http.ResponseWriter, r *http.Request, route string) {
	http.SetCookie(w, hostCookie(hostedPendingCookie, "", -1))
	b.record(r, route, http.StatusSeeOther, false, "", "store result unknown; sign-in restarted")
	http.Redirect(w, r, "/auth/oidc/start", http.StatusSeeOther)
}

// session returns non-secret identity facts for the signed-in browser.
func (b *hostedBroker) session(w http.ResponseWriter, r *http.Request) {
	const route = "session"
	w.Header().Set("Cache-Control", "no-store")
	if !b.sameOrigin(r) {
		b.fail(w, r, route, http.StatusForbidden, "not same-origin")
		return
	}
	// The identity check is not user activity.
	s, ok := b.sessionFor(w, r, route)
	if !ok {
		return
	}
	body := map[string]string{"account": s.account, "arn": s.arn, "expiration": s.expiry.UTC().Format(time.RFC3339)}
	b.record(r, route, http.StatusOK, false, "", "identity served")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Warn("Hosted sign-in session response not written", "route", route, "error_type", fmt.Sprintf("%T", err))
	}
}

// signout deletes the session named by the cookie and expires the cookie.
// The exact origin check stops a foreign page from ending the session.
func (b *hostedBroker) signout(w http.ResponseWriter, r *http.Request) {
	const route = "signout"
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != b.cfg.Origin || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		b.fail(w, r, route, http.StatusForbidden, "not same-origin")
		return
	}
	outcome := "no session"
	if sid := sessionCookie(r); sid != "" {
		ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
		defer cancel()
		deleted, err := b.state.signout(ctx, sid)
		if err != nil {
			// The cookie stays, so the browser can retry the sign-out.
			b.storeFail(w, r, route, err)
			return
		}
		if deleted {
			outcome = "session deleted"
		}
	}
	http.SetCookie(w, hostCookie(hostedSessionCookie, "", -1))
	b.record(r, route, http.StatusNoContent, false, "", outcome)
	w.WriteHeader(http.StatusNoContent)
}

// proxy signs a session request on the server for the session principal. A
// request without the session cookie keeps the key-form path.
// copyFlushing sends each chunk of the gateway response as it arrives, so a
// metrics event reaches the browser without waiting for the stream to end.
func copyFlushing(w http.ResponseWriter, body io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if ferr := rc.Flush(); ferr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func hostCookie(name, value string, maxAge time.Duration) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
	if maxAge < 0 {
		c.MaxAge = -1
	} else {
		c.MaxAge = int(maxAge / time.Second)
	}
	return c
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.New("no randomness")
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
