package spinifexui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the broker on a console KV entry in an embedded
// JetStream server, with a console user that holds only the bucket subjects.

const (
	kvTestBucket  = "console_sessions"
	kvTestKey     = "binding"
	kvTestInbox   = "_INBOX_console"
	kvTestCluster = "test-cluster"
)

type staticKeys map[string][]byte

func (k staticKeys) Current() (string, []byte, error) { return "k1", k["k1"], nil }
func (k staticKeys) Key(id string) ([]byte, error) {
	if key, ok := k[id]; ok {
		return key, nil
	}
	return nil, errors.New("unknown key")
}

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

type kvFixture struct {
	t           *testing.T
	servers     []*server.Server
	confs       []string
	urls        string
	consolePass string
	adminPass   string
	admin       jetstream.KeyValue
	js          jetstream.JetStream
	keys        staticKeys
}

func kvTestPorts(t *testing.T, n int) []int {
	var ports []int
	var ls []net.Listener
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		ls = append(ls, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range ls {
		_ = l.Close()
	}
	return ports
}

// startKVStore starts n JetStream servers, provisions the bucket with
// direct gets off and bootstraps the entry for cfg.
func startKVStore(t *testing.T, n int, cfg *HostedSignIn) *kvFixture {
	dir := t.TempDir()
	adminPass, consolePass := randomHex(t, 16), randomHex(t, 16)
	pub := fmt.Sprintf(`"$JS.API.STREAM.INFO.KV_%[1]s", "$JS.API.STREAM.MSG.GET.KV_%[1]s", "$KV.%[1]s.>"`, kvTestBucket)
	users := fmt.Sprintf(`authorization { users: [
  { user: "kvadmin", password: %q }
  { user: "console", password: %q, permissions: { publish: { allow: [%s] }, subscribe: { allow: ["%s.>"] } } }
] }`, adminPass, consolePass, pub, kvTestInbox)
	ports := kvTestPorts(t, 2*n)
	f := &kvFixture{t: t, consolePass: consolePass, adminPass: adminPass, keys: staticKeys{"k1": []byte(randomHex(t, 16))}}
	var urls []string
	for i := range n {
		cluster := ""
		if n > 1 {
			var routes []string
			for j := range n {
				if j != i {
					routes = append(routes, fmt.Sprintf("%q", fmt.Sprintf("nats-route://127.0.0.1:%d", ports[n+j])))
				}
			}
			cluster = fmt.Sprintf("cluster { name: kv, listen: 127.0.0.1:%d, routes: [%s] }", ports[n+i], strings.Join(routes, ", "))
		}
		conf := fmt.Sprintf("server_name: kv-%d\nlisten: 127.0.0.1:%d\njetstream { store_dir: %q, sync_interval: always }\n%s\n%s\n",
			i, ports[i], filepath.Join(dir, strconv.Itoa(i)), cluster, users)
		path := filepath.Join(dir, fmt.Sprintf("kv-%d.conf", i))
		require.NoError(t, os.WriteFile(path, []byte(conf), 0o600))
		f.confs = append(f.confs, path)
		urls = append(urls, fmt.Sprintf("nats://127.0.0.1:%d", ports[i]))
	}
	f.urls = strings.Join(urls, ",")
	for i := range n {
		f.servers = append(f.servers, nil)
		f.start(i)
	}
	t.Cleanup(func() {
		for _, s := range f.servers {
			if s != nil {
				s.Shutdown()
			}
		}
	})

	nc, err := nats.Connect(f.urls, nats.UserInfo("kvadmin", adminPass))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	f.js = js
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: kvTestBucket, History: 1, Replicas: n})
		return err == nil
	}, 30*time.Second, 250*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := js.Stream(ctx, "KV_"+kvTestBucket)
	require.NoError(t, err)
	sc := s.CachedInfo().Config
	sc.AllowDirect = false
	_, err = js.UpdateStream(ctx, sc)
	require.NoError(t, err)
	f.admin, err = js.KeyValue(ctx, kvTestBucket)
	require.NoError(t, err)
	require.NoError(t, BootstrapHostedStore(ctx, f.admin, kvTestKey, cfg, kvTestCluster))
	return f
}

func (f *kvFixture) start(i int) {
	opts, err := server.ProcessConfigFile(f.confs[i])
	require.NoError(f.t, err)
	opts.NoLog, opts.NoSigs = true, true
	s, err := server.NewServer(opts)
	require.NoError(f.t, err)
	s.Start()
	require.True(f.t, s.ReadyForConnections(10*time.Second))
	f.servers[i] = s
}

func (f *kvFixture) stopAll() {
	for i, s := range f.servers {
		s.Shutdown()
		s.WaitForShutdown()
		f.servers[i] = nil
	}
}

func (f *kvFixture) consoleConn(extra ...nats.Option) *nats.Conn {
	opts := append([]nats.Option{nats.UserInfo("console", f.consolePass), nats.MaxReconnects(-1),
		nats.ReconnectWait(100 * time.Millisecond)}, HostedKVConnectOptions(kvTestInbox)...)
	nc, err := nats.Connect(f.urls, append(opts, extra...)...)
	require.NoError(f.t, err)
	f.t.Cleanup(nc.Close)
	return nc
}

func (f *kvFixture) store(nc *nats.Conn) *HostedKVStore {
	return &HostedKVStore{Conn: nc, Bucket: kvTestBucket, Key: kvTestKey, Cluster: kvTestCluster, Keys: f.keys}
}

func kvTestConfig() *HostedSignIn {
	return &HostedSignIn{
		Issuer: "https://issuer.example.test", ClientID: "client", RedirectURI: testOrigin + "/auth/oidc/callback",
		RoleARN: "arn:aws:iam::000000000001:role/reader", Subject: "subject", Origin: testOrigin,
		IssuerClient: http.DefaultClient,
	}
}

var okGateway http.RoundTripper = &stsGateway{}

// stsGateway answers GetCallerIdentity as the gateway would for the pending
// test credentials and answers every other request with 200.
type stsGateway struct {
	mu sync.Mutex
	// arn and account override the answer; status or down refuse it.
	arn, account string
	status       int
	down         bool
	// redirect answers the identity request with a redirect to another host.
	redirect bool
	// signers lists the access key ID of each identity request; requests
	// counts every request, a followed redirect included.
	signers  []string
	requests int
	// onIdentity runs when the identity request arrives.
	onIdentity func()
}

var credentialKey = regexp.MustCompile(`Credential=([A-Z0-9]+)/[0-9]+/[a-z0-9-]+/sts/aws4_request`)

func (g *stsGateway) RoundTrip(r *http.Request) (*http.Response, error) {
	ok := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/xml"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	g.mu.Lock()
	g.requests++
	g.mu.Unlock()
	if !strings.Contains(string(body), "Action=GetCallerIdentity") {
		return ok(http.StatusOK, "")
	}
	if g.onIdentity != nil {
		g.onIdentity()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if m := credentialKey.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		g.signers = append(g.signers, m[1])
	} else {
		g.signers = append(g.signers, "unsigned")
	}
	switch {
	case g.down:
		return nil, errors.New("connection refused")
	case g.redirect:
		return &http.Response{StatusCode: http.StatusFound, Request: r,
			Header: http.Header{"Location": {"https://elsewhere.example.test/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	case g.status != 0:
		return ok(g.status, `<ErrorResponse><Error><Type>Sender</Type><Code>InvalidClientTokenId</Code>`+
			`<Message>refused</Message></Error><RequestId>r</RequestId></ErrorResponse>`)
	}
	arn, account := testPendingARN, "000000000001"
	if g.arn != "" {
		arn = g.arn
	}
	if g.account != "" {
		account = g.account
	}
	return ok(http.StatusOK, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>`+
		`<Arn>`+arn+`</Arn><UserId>AROA:new</UserId><Account>`+account+`</Account></GetCallerIdentityResult>`+
		`<ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
}

// kvNode is one console process on the shared entry.
type kvNode struct {
	b   *hostedBroker
	mux *http.ServeMux
	kv  *kvState
}

func (f *kvFixture) node(cfg HostedSignIn) *kvNode {
	return f.nodeVia(cfg, okGateway)
}

func (f *kvFixture) nodeVia(cfg HostedSignIn, gateway http.RoundTripper) *kvNode {
	cfg.Store = f.store(f.consoleConn())
	b, err := newHostedBroker(&cfg, "gateway.example.test:9999", "ap-southeast-2", gateway)
	require.NoError(f.t, err)
	return &kvNode{b: b, mux: hostedMux(b), kv: b.state.(*kvState)}
}

func (n *kvNode) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	n.mux.ServeHTTP(w, r)
	return w
}

// pending stores a pending sign-in as the callback does and returns its cookie value.
func (n *kvNode) pending(t *testing.T, secret string) string {
	pid := randomHex(t, 16)
	now := n.b.cfg.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, n.b.state.putPending(ctx, pid, &hostedPending{
		creds:    &sts.Credentials{AccessKeyId: aws.String("ASIAHOSTEDKVTEST0001"), SecretAccessKey: aws.String(secret), SessionToken: aws.String(secret + "-token")},
		identity: testRoleIdentity, arn: testPendingARN, account: "000000000001",
		expiry: now.Add(time.Minute), stsEnd: now.Add(time.Hour)}))
	return pid
}

var nonceField = regexp.MustCompile(`name="nonce" value="([^"]+)"`)

func (n *kvNode) nonce(t *testing.T, pid, sid string) string {
	r := sameOriginRequest(http.MethodGet, "/auth/oidc/continue", "", sid)
	r.AddCookie(&http.Cookie{Name: hostedPendingCookie, Value: pid})
	w := n.serve(r)
	require.Equal(t, http.StatusOK, w.Code)
	m := nonceField.FindStringSubmatch(w.Body.String())
	require.Len(t, m, 2)
	return m[1]
}

func redeemRequest(pid, nonce string) *http.Request {
	r := sameOriginRequest(http.MethodPost, "/auth/oidc/redeem", url.Values{"nonce": {nonce}}.Encode(), "")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: hostedPendingCookie, Value: pid})
	return r
}

func cookieValue(w *httptest.ResponseRecorder, name string) (string, bool) {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c.Value, true
		}
	}
	return "", false
}

// signIn runs continue and redeem and returns the session cookie value.
func (n *kvNode) signIn(t *testing.T, secret string) string {
	pid := n.pending(t, secret)
	w := n.serve(redeemRequest(pid, n.nonce(t, pid, "")))
	require.Equal(t, http.StatusSeeOther, w.Code)
	sid, ok := cookieValue(w, hostedSessionCookie)
	require.True(t, ok)
	require.NotEmpty(t, sid)
	return sid
}

// The poll action is one that the dashboard timers send; the foreground
// action is not.
const (
	kvPollAction       = "Action=DescribeInstances&Version=2016-11-15"
	kvForegroundAction = "Action=DescribeRegions&Version=2016-11-15"
)

func (n *kvNode) query(sid string, poll bool) int {
	body := kvForegroundAction
	if poll {
		body = kvPollAction
	}
	return n.serve(hostedQuery(body, sid)).Code
}

func (f *kvFixture) raw(t *testing.T) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e, err := f.admin.Get(ctx, kvTestKey)
	require.NoError(t, err)
	return string(e.Value())
}

func TestHostedKV_RefusesUnsafeStores(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	buffered, err := nats.Connect(f.urls, nats.UserInfo("console", f.consolePass), nats.CustomInboxPrefix(kvTestInbox))
	require.NoError(t, err)
	t.Cleanup(buffered.Close)
	good := f.consoleConn()
	cases := map[string]func() *HostedKVStore{
		"reconnect buffer": func() *HostedKVStore { return f.store(buffered) },
		"short key": func() *HostedKVStore {
			s := f.store(good)
			s.Keys = staticKeys{"k1": []byte("short")}
			return s
		},
		"other binding": func() *HostedKVStore { s := f.store(good); s.Cluster = "other"; return s },
		"missing entry": func() *HostedKVStore { s := f.store(good); s.Key = "absent"; return s },
	}
	for name, store := range cases {
		t.Run(name, func(t *testing.T) {
			c := *cfg
			c.Store = store()
			_, err := newHostedBroker(&c, "gateway.example.test:9999", "ap-southeast-2", okGateway)
			assert.Error(t, err, "no in-memory fallback")
		})
	}

	// A bucket that allows direct gets can serve a lagging follower.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	js := f.js
	s, err := js.Stream(ctx, "KV_"+kvTestBucket)
	require.NoError(t, err)
	sc := s.CachedInfo().Config
	sc.AllowDirect = true
	_, err = js.UpdateStream(ctx, sc)
	require.NoError(t, err)
	c := *cfg
	c.Store = f.store(good)
	_, err = newHostedBroker(&c, "gateway.example.test:9999", "ap-southeast-2", okGateway)
	assert.ErrorContains(t, err, "direct gets")
}

// A memory bucket loses sign-outs and cutoffs on a restart, and an age limit
// drops them over time. Each bucket holds a valid record, so only the
// bucket configuration can cause the refusal.
func TestHostedKV_RefusesMemoryAndAgedBuckets(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	admin, err := nats.Connect(f.urls, append([]nats.Option{nats.UserInfo("kvadmin", f.adminPass)},
		HostedKVConnectOptions(kvTestInbox)...)...)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	js, err := jetstream.New(admin)
	require.NoError(t, err)
	buckets := map[string]jetstream.KeyValueConfig{
		"memory storage": {Bucket: "SPX_MEM", History: 1, Storage: jetstream.MemoryStorage},
		"age limit":      {Bucket: "SPX_TTL", History: 1, TTL: time.Hour},
	}
	for name, kc := range buckets {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := js.CreateKeyValue(ctx, kc)
			require.NoError(t, err)
			s, err := js.Stream(ctx, "KV_"+kc.Bucket)
			require.NoError(t, err)
			sc := s.CachedInfo().Config
			sc.AllowDirect = false
			_, err = js.UpdateStream(ctx, sc)
			require.NoError(t, err)
			kv, err := js.KeyValue(ctx, kc.Bucket)
			require.NoError(t, err)
			require.NoError(t, BootstrapHostedStore(ctx, kv, kvTestKey, cfg, kvTestCluster))
			before, err := kv.Get(ctx, kvTestKey)
			require.NoError(t, err)

			c := *cfg
			c.Store = &HostedKVStore{Conn: admin, Bucket: kc.Bucket, Key: kvTestKey, Cluster: kvTestCluster, Keys: f.keys}
			_, err = newHostedBroker(&c, "gateway.example.test:9999", "ap-southeast-2", okGateway)
			assert.ErrorContains(t, err, "file storage with no age limit")
			after, err := kv.Get(ctx, kvTestKey)
			require.NoError(t, err)
			assert.Equal(t, before.Revision(), after.Revision(), "a refused bind does not write")
		})
	}
}

func TestHostedKV_StoresOnlyDigestsAndSealedCredentials(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	secret := randomHex(t, 20)
	pid := a.pending(t, secret)
	nonce := a.nonce(t, pid, "")
	mid := f.raw(t)
	w := a.serve(redeemRequest(pid, nonce))
	require.Equal(t, http.StatusSeeOther, w.Code)
	sid, _ := cookieValue(w, hostedSessionCookie)
	after := f.raw(t)
	for _, raw := range []string{mid, after} {
		for _, v := range []string{pid, nonce, sid, secret, "ASIAHOSTEDKVTEST0001"} {
			assert.NotContains(t, raw, v, "no bearer value or credential in the entry")
		}
	}
	assert.Contains(t, mid, digest("pending", pid))
	assert.Contains(t, mid, digest("nonce", nonce))
	assert.Contains(t, after, digest("session", sid))
	assert.Equal(t, http.StatusOK, a.query(sid, false))
	assert.Equal(t, http.StatusUnauthorized, a.query(digest("session", sid), false), "a stored digest is not a cookie")

	// Records open only with their named key.
	b := f.node(*cfg)
	b.kv.store.Keys = staticKeys{"k2": f.keys["k1"]}
	assert.Equal(t, http.StatusServiceUnavailable, b.query(sid, false))
}

func TestHostedKV_CommittedRedeemRefusesReplayOnAnotherNode(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	a, b := f.node(*cfg), f.node(*cfg)
	pid := a.pending(t, randomHex(t, 20))
	nonce := a.nonce(t, pid, "")
	require.Equal(t, http.StatusSeeOther, a.serve(redeemRequest(pid, nonce)).Code)
	w := b.serve(redeemRequest(pid, nonce))
	assert.Equal(t, http.StatusForbidden, w.Code)
	_, set := cookieValue(w, hostedSessionCookie)
	assert.False(t, set)

	// Two nodes race the same redeem: one session only.
	pid = a.pending(t, randomHex(t, 20))
	nonce = a.nonce(t, pid, "")
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, n := range []*kvNode{a, b} {
		wg.Go(func() { codes[i] = n.serve(redeemRequest(pid, nonce)).Code })
	}
	wg.Wait()
	assert.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusForbidden}, codes)
}

func TestHostedKV_LogoutAndCutoffApplyOnEveryNode(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	a, b := f.node(*cfg), f.node(*cfg)
	sid := a.signIn(t, randomHex(t, 20))
	require.Equal(t, http.StatusOK, b.query(sid, false))
	require.Equal(t, http.StatusNoContent, a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sid)).Code)
	assert.Equal(t, http.StatusUnauthorized, b.query(sid, false))

	sid = a.signIn(t, randomHex(t, 20))
	pid := a.pending(t, randomHex(t, 20))
	require.Equal(t, http.StatusOK, b.query(sid, false))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
	assert.Equal(t, http.StatusUnauthorized, b.query(sid, false))
	r := sameOriginRequest(http.MethodGet, "/auth/oidc/continue", "", "")
	r.AddCookie(&http.Cookie{Name: hostedPendingCookie, Value: pid})
	assert.Equal(t, http.StatusForbidden, b.serve(r).Code, "a sign-in pending before the cutoff cannot continue")
	assert.Equal(t, http.StatusOK, b.query(b.signIn(t, randomHex(t, 20)), false), "a new sign-in after the cutoff works")
}

// lostAckKV loses the acknowledgement of the next Update. With apply set,
// the store applies the change first.
type lostAckKV struct {
	jetstream.KeyValue

	apply bool
	armed atomic.Bool
	// fail replaces the lost acknowledgement with this error.
	fail error
}

func (l *lostAckKV) Update(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	if !l.armed.CompareAndSwap(true, false) {
		return l.KeyValue.Update(ctx, key, value, rev)
	}
	if l.apply {
		if _, err := l.KeyValue.Update(ctx, key, value, rev); err != nil {
			return 0, err
		}
	}
	if l.fail != nil {
		return 0, l.fail
	}
	return 0, context.DeadlineExceeded
}

func TestHostedKV_UncertainRedeemRestartsSignIn(t *testing.T) {
	for _, apply := range []bool{true, false} {
		t.Run(fmt.Sprintf("applied_%t", apply), func(t *testing.T) {
			cfg := kvTestConfig()
			f := startKVStore(t, 1, cfg)
			a, b := f.node(*cfg), f.node(*cfg)
			pid := a.pending(t, randomHex(t, 20))
			nonce := a.nonce(t, pid, "")
			lost := &lostAckKV{KeyValue: a.kv.kv, apply: apply}
			lost.armed.Store(true)
			a.kv.kv = lost
			w := a.serve(redeemRequest(pid, nonce))
			assert.Equal(t, http.StatusSeeOther, w.Code)
			assert.Equal(t, "/auth/oidc/start", w.Header().Get("Location"))
			_, set := cookieValue(w, hostedSessionCookie)
			assert.False(t, set, "no session cookie on an unknown result")
			pending, cleared := cookieValue(w, hostedPendingCookie)
			assert.True(t, cleared)
			assert.Empty(t, pending)
			assert.Equal(t, http.StatusForbidden, b.serve(redeemRequest(pid, nonce)).Code, "the nonce cannot be used again")
			raw := f.raw(t)
			assert.NotContains(t, raw, digest("nonce", nonce))
			assert.NotContains(t, raw, digest("pending", pid))
			assert.Contains(t, raw, `"sessions":{}`, "no session survives the unknown result")
		})
	}
}

func TestHostedKV_StoreDownFailsClosed(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	sid := a.signIn(t, randomHex(t, 20))
	pid := a.pending(t, randomHex(t, 20))
	nonce := a.nonce(t, pid, sid)
	f.stopAll()
	assert.Equal(t, http.StatusServiceUnavailable, a.query(sid, false))
	w := a.serve(redeemRequest(pid, nonce))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	_, set := cookieValue(w, hostedSessionCookie)
	assert.False(t, set)
	w = a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sid))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	_, set = cookieValue(w, hostedSessionCookie)
	assert.False(t, set, "the cookie stays so the sign-out can be retried")
}

// A request that arrives after an acknowledged cutoff, while an earlier
// cohort still delivers its result, takes its own revision check.
func TestHostedKV_CohortClosesBeforeItsRead(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	sid := a.signIn(t, randomHex(t, 20))
	held, release := make(chan struct{}), make(chan struct{})
	a.kv.mu.Lock()
	a.kv.afterCommit = func() { close(held); <-release }
	a.kv.mu.Unlock()

	codes := make([]int, 2)
	var wg sync.WaitGroup
	wg.Go(func() { codes[0] = a.query(sid, false) })
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
	wg.Go(func() { codes[1] = a.query(sid, false) })
	d := digest("session", sid)
	require.Eventually(t, func() bool {
		a.kv.mu.Lock()
		defer a.kv.mu.Unlock()
		c := a.kv.cohorts[d]
		return c != nil && len(c.waiters) == 1
	}, 5*time.Second, 5*time.Millisecond)
	a.kv.mu.Lock()
	a.kv.afterCommit = nil
	a.kv.mu.Unlock()
	close(release)
	wg.Wait()
	assert.Equal(t, http.StatusOK, codes[0], "the cohort read before the cutoff")
	assert.Equal(t, http.StatusUnauthorized, codes[1], "the later request sees the cutoff")
}

// Idle renewal follows the validated action. Activity headers from the
// client, a refused operation and the identity check renew nothing.
func TestHostedKV_IdleRenewalFollowsTheAction(t *testing.T) {
	var off atomic.Int64
	cfg := kvTestConfig()
	cfg.IdleLimit = 10 * time.Minute
	cfg.Now = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	polled, active := a.signIn(t, randomHex(t, 20)), a.signIn(t, randomHex(t, 20))
	refused, checked := a.signIn(t, randomHex(t, 20)), a.signIn(t, randomHex(t, 20))
	off.Add(int64(6 * time.Minute))
	r := hostedQuery(kvPollAction, polled)
	r.Header.Set("X-Spinifex-Poll", "0")
	r.Header.Set("X-Spinifex-Activity", "1")
	assert.Equal(t, http.StatusOK, a.serve(r).Code)
	assert.Equal(t, http.StatusOK, a.query(active, false))
	assert.Equal(t, http.StatusForbidden, a.serve(hostedQuery("Action=NotAModeledAction&Version=2016-11-15", refused)).Code)
	assert.Equal(t, http.StatusOK, a.serve(sameOriginRequest(http.MethodGet, "/auth/session", "", checked)).Code)
	off.Add(int64(6 * time.Minute))
	assert.Equal(t, http.StatusUnauthorized, a.query(polled, true), "a poll with activity headers does not renew")
	assert.Equal(t, http.StatusOK, a.query(active, true), "a foreground action renews")
	assert.Equal(t, http.StatusUnauthorized, a.query(refused, true), "a refused operation does not renew")
	assert.Equal(t, http.StatusUnauthorized, a.query(checked, true), "the identity check does not renew")
}

// The configured maximum ends a session that stays active.
func TestHostedKV_MaxLifetimeEndsActiveSessions(t *testing.T) {
	var off atomic.Int64
	cfg := kvTestConfig()
	cfg.IdleLimit, cfg.MaxLifetime = 10*time.Minute, 15*time.Minute
	cfg.Now = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	w, _, _ := a.redeemOnce(t, randomHex(t, 20))
	require.Equal(t, http.StatusSeeOther, w.Code)
	sid, _ := cookieValue(w, hostedSessionCookie)
	for _, c := range w.Result().Cookies() {
		if c.Name == hostedSessionCookie {
			assert.InDelta(t, (15 * time.Minute).Seconds(), float64(c.MaxAge), 2, "the cookie ends at the maximum")
		}
	}
	off.Add(int64(8 * time.Minute))
	assert.Equal(t, http.StatusOK, a.query(sid, false), "a foreground action renews idle time")
	off.Add(int64(6 * time.Minute))
	assert.Equal(t, http.StatusOK, a.query(sid, false))
	off.Add(int64(2 * time.Minute))
	assert.Equal(t, http.StatusUnauthorized, a.query(sid, true), "the maximum holds for an active session")
}

func TestSessionExpiry_TakesTheFirstLimit(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := map[string]struct {
		stsEnd  time.Time
		maxLife time.Duration
		want    time.Time
	}{
		"default cap":         {now.Add(24 * time.Hour), 0, now.Add(12 * time.Hour)},
		"maximum above cap":   {now.Add(24 * time.Hour), 20 * time.Hour, now.Add(12 * time.Hour)},
		"configured maximum":  {now.Add(24 * time.Hour), 2 * time.Hour, now.Add(2 * time.Hour)},
		"STS expiry is first": {now.Add(time.Hour), 2 * time.Hour, now.Add(time.Hour)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, sessionExpiry(now, c.stsEnd, c.maxLife))
		})
	}
}

func TestHostedSignIn_RefusesInvalidLifetimes(t *testing.T) {
	for name, set := range map[string]func(*HostedSignIn){
		"negative idle":      func(c *HostedSignIn) { c.IdleLimit = -time.Minute },
		"negative maximum":   func(c *HostedSignIn) { c.MaxLifetime = -time.Minute },
		"idle above maximum": func(c *HostedSignIn) { c.IdleLimit, c.MaxLifetime = 2*time.Hour, time.Hour },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := kvTestConfig()
			set(cfg)
			_, err := newHostedBroker(cfg, "gateway.example.test:9999", "ap-southeast-2", okGateway)
			assert.Error(t, err)
		})
	}
}

// A modeled foreground operation that the gateway refuses is not user
// activity, and a refresh never brings back an ended session.
func TestHostedKV_GatewayRefusalDoesNotRenew(t *testing.T) {
	var off atomic.Int64
	cfg := kvTestConfig()
	cfg.IdleLimit = 10 * time.Minute
	cfg.Now = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	denying := f.nodeVia(*cfg, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody}, nil
	}))
	denied, accepted := a.signIn(t, randomHex(t, 20)), a.signIn(t, randomHex(t, 20))
	off.Add(int64(6 * time.Minute))
	assert.Equal(t, http.StatusForbidden, denying.query(denied, false), "the gateway refuses the operation")
	assert.Equal(t, http.StatusOK, a.query(accepted, false))
	off.Add(int64(6 * time.Minute))
	assert.Equal(t, http.StatusUnauthorized, a.query(denied, false), "a refused operation does not renew")
	assert.Equal(t, http.StatusOK, a.query(accepted, false), "an accepted operation renews")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, a.kv.touch(ctx, denied))
	ended := a.signIn(t, randomHex(t, 20))
	require.Equal(t, http.StatusNoContent, a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", ended)).Code)
	require.NoError(t, a.kv.touch(ctx, ended))
	raw := f.raw(t)
	assert.NotContains(t, raw, digest("session", denied), "an idle session stays ended")
	assert.NotContains(t, raw, digest("session", ended), "a signed-out session stays ended")
	require.NoError(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
	require.NoError(t, a.kv.touch(ctx, accepted))
	assert.NotContains(t, f.raw(t), digest("session", accepted), "a revoked session stays ended")
	assert.Equal(t, http.StatusUnauthorized, a.query(accepted, false))
}

// Sessions ended by idle time free their slots.
func TestHostedKV_IdleSessionsFreeTheirSlots(t *testing.T) {
	var off atomic.Int64
	cfg := kvTestConfig()
	cfg.IdleLimit = 10 * time.Minute
	cfg.Now = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	f := startKVStore(t, 1, cfg)
	a := f.node(*cfg)
	for range hostedMaxSessions {
		a.signIn(t, randomHex(t, 20))
	}
	pid := a.pending(t, randomHex(t, 20))
	assert.Equal(t, http.StatusServiceUnavailable, a.serve(redeemRequest(pid, a.nonce(t, pid, ""))).Code, "the session slots are full")
	off.Add(int64(11 * time.Minute))
	assert.Equal(t, http.StatusOK, a.query(a.signIn(t, randomHex(t, 20)), false))
	var rec struct {
		Sessions map[string]json.RawMessage `json:"sessions"`
	}
	require.NoError(t, json.Unmarshal([]byte(f.raw(t)), &rec))
	assert.Len(t, rec.Sessions, 1, "only the new session is left")
}

// A cutoff is ordered by the entry revision. Node clocks that differ by
// less than the pending lifetime do not change which sessions and sign-ins
// it ends.
func TestHostedKV_CutoffIgnoresNodeClocks(t *testing.T) {
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	ahead, behind := *cfg, *cfg
	ahead.Now = func() time.Time { return time.Now().Add(20 * time.Second) }
	behind.Now = func() time.Time { return time.Now().Add(-20 * time.Second) }
	a, b := f.node(ahead), f.node(behind)
	sa, sb := a.signIn(t, randomHex(t, 20)), b.signIn(t, randomHex(t, 20))
	pending := a.pending(t, randomHex(t, 20))
	redeemPid := a.pending(t, randomHex(t, 20))
	nonce := a.nonce(t, redeemPid, "")

	// Just before the cutoff every value works on both nodes.
	for _, n := range []*kvNode{a, b} {
		for _, sid := range []string{sa, sb} {
			require.Equal(t, http.StatusOK, n.query(sid, false))
		}
	}
	b.nonce(t, pending, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
	for _, n := range []*kvNode{a, b} {
		assert.Equal(t, http.StatusUnauthorized, n.query(sa, false), "a session minted with a later clock ends")
		assert.Equal(t, http.StatusUnauthorized, n.query(sb, false))
	}
	r := sameOriginRequest(http.MethodGet, "/auth/oidc/continue", "", "")
	r.AddCookie(&http.Cookie{Name: hostedPendingCookie, Value: pending})
	assert.Equal(t, http.StatusForbidden, b.serve(r).Code)
	w := b.serve(redeemRequest(redeemPid, nonce))
	assert.Equal(t, http.StatusForbidden, w.Code, "a nonce issued before the cutoff cannot redeem")
	_, set := cookieValue(w, hostedSessionCookie)
	assert.False(t, set)
	assert.Equal(t, http.StatusOK, b.query(b.signIn(t, randomHex(t, 20)), false), "a new mint with an older clock works")
}

// rewrite replaces the entry with the edited record and a suffix.
func (f *kvFixture) rewrite(t *testing.T, edit func(map[string]any), suffix string) {
	var rec map[string]any
	dec := json.NewDecoder(strings.NewReader(f.raw(t)))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&rec))
	edit(rec)
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	data = append(data, suffix...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = f.admin.Put(ctx, kvTestKey, data)
	require.NoError(t, err)
}

func TestHostedKV_MalformedEntryIsUnavailable(t *testing.T) {
	cases := map[string]func(map[string]any){
		"omitted cutoff":  func(r map[string]any) { delete(r, "cutoff") },
		"null cutoff":     func(r map[string]any) { r["cutoff"] = nil },
		"negative cutoff": func(r map[string]any) { r["cutoff"] = -1 },
		"text cutoff":     func(r map[string]any) { r["cutoff"] = "1" },
		"null sessions":   func(r map[string]any) { r["sessions"] = nil },
		"list sessions":   func(r map[string]any) { r["sessions"] = []any{} },
		"omitted nonces":  func(r map[string]any) { delete(r, "nonces") },
		"unknown field":   func(r map[string]any) { r["extra"] = 1 },
		"other version":   func(r map[string]any) { r["v"] = 2 },
		"trailing data":   func(map[string]any) {},
		"trailing record": func(map[string]any) {},
	}
	suffixes := map[string]string{"trailing data": "x", "trailing record": "{}"}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := kvTestConfig()
			f := startKVStore(t, 1, cfg)
			a := f.node(*cfg)
			sid := a.signIn(t, randomHex(t, 20))
			f.rewrite(t, edit, suffixes[name])
			assert.Equal(t, http.StatusServiceUnavailable, a.query(sid, false))
			w := a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sid))
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
			_, set := cookieValue(w, hostedSessionCookie)
			assert.False(t, set, "the cookie stays")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			assert.Error(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
			c := *cfg
			c.Store = f.store(f.consoleConn())
			_, err := newHostedBroker(&c, "gateway.example.test:9999", "ap-southeast-2", okGateway)
			assert.Error(t, err)
		})
	}
}

// staleGetKV returns a fixed older entry for the next stale reads, as an
// isolated former leader can.
type staleGetKV struct {
	jetstream.KeyValue

	entry jetstream.KeyValueEntry
	stale atomic.Int32
	gets  atomic.Int32
}

func (s *staleGetKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	s.gets.Add(1)
	if s.stale.Add(-1) >= 0 {
		return s.entry, nil
	}
	return s.KeyValue.Get(ctx, key)
}

func TestHostedKV_SignoutNeedsAnAcknowledgedWrite(t *testing.T) {
	t.Run("stale snapshot", func(t *testing.T) {
		cfg := kvTestConfig()
		f := startKVStore(t, 1, cfg)
		a, b := f.node(*cfg), f.node(*cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		old, err := a.kv.kv.Get(ctx, kvTestKey)
		require.NoError(t, err)
		sid := a.signIn(t, randomHex(t, 20))
		stale := &staleGetKV{KeyValue: a.kv.kv, entry: old}
		stale.stale.Store(1)
		a.kv.kv = stale
		assert.Equal(t, http.StatusNoContent, a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sid)).Code)
		assert.GreaterOrEqual(t, stale.gets.Load(), int32(2), "the stale read is retried")
		assert.Equal(t, http.StatusUnauthorized, b.query(sid, false))
	})
	t.Run("stale reader without quorum", func(t *testing.T) {
		cfg := kvTestConfig()
		f := startKVStore(t, 3, cfg)
		a := f.node(*cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		old, err := a.kv.kv.Get(ctx, kvTestKey)
		require.NoError(t, err)
		sid := a.signIn(t, randomHex(t, 20))
		stale := &staleGetKV{KeyValue: a.kv.kv, entry: old}
		stale.stale.Store(1 << 20)
		a.kv.kv = stale
		for _, i := range []int{1, 2} {
			f.servers[i].Shutdown()
			f.servers[i].WaitForShutdown()
			f.servers[i] = nil
		}
		w := a.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sid))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		_, set := cookieValue(w, hostedSessionCookie)
		assert.False(t, set, "the cookie stays so the sign-out can be retried")
	})
}

// A definitive gateway refusal is reported only after an acknowledged write
// spends the nonce, even when the read after the refusal is stale.
func TestHostedKV_RefusalNeedsAnAcknowledgedSpend(t *testing.T) {
	t.Run("stale absent read after the refusal", func(t *testing.T) {
		cfg := kvTestConfig()
		f := startKVStore(t, 1, cfg)
		g := &stsGateway{status: http.StatusForbidden}
		a, b := f.nodeVia(*cfg, g), f.node(*cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		old, err := a.kv.kv.Get(ctx, kvTestKey)
		require.NoError(t, err)
		pid := a.pending(t, randomHex(t, 20))
		nonce := a.nonce(t, pid, "")
		stale := &staleGetKV{KeyValue: a.kv.kv, entry: old}
		a.kv.kv = stale
		g.onIdentity = func() { stale.stale.Store(1) }
		w := a.serve(redeemRequest(pid, nonce))
		assert.Equal(t, http.StatusForbidden, w.Code)
		_, set := cookieValue(w, hostedSessionCookie)
		assert.False(t, set)
		assert.Len(t, g.signers, 1)
		assert.GreaterOrEqual(t, stale.gets.Load(), int32(3), "the stale read after the refusal is retried")
		assert.NotContains(t, f.raw(t), digest("nonce", nonce), "the nonce is spent at the store")
		assert.Equal(t, http.StatusForbidden, b.serve(redeemRequest(pid, nonce)).Code)
	})
	t.Run("unwritable store after the refusal", func(t *testing.T) {
		cfg := kvTestConfig()
		f := startKVStore(t, 3, cfg)
		g := &stsGateway{status: http.StatusForbidden}
		a := f.nodeVia(*cfg, g)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		old, err := a.kv.kv.Get(ctx, kvTestKey)
		require.NoError(t, err)
		pid := a.pending(t, randomHex(t, 20))
		nonce := a.nonce(t, pid, "")
		stale := &staleGetKV{KeyValue: a.kv.kv, entry: old}
		a.kv.kv = stale
		g.onIdentity = func() {
			stale.stale.Store(1 << 20)
			for _, i := range []int{1, 2} {
				f.servers[i].Shutdown()
				f.servers[i].WaitForShutdown()
				f.servers[i] = nil
			}
		}
		w := a.serve(redeemRequest(pid, nonce))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, "no refusal without an acknowledged spend")
		_, set := cookieValue(w, hostedSessionCookie)
		assert.False(t, set)
		assert.Len(t, g.signers, 1)
	})
}

// TestHostedKV_DashboardBurst sends one dashboard load from two sessions on
// two console nodes with a concurrent logout of a third session.
func TestHostedKV_DashboardBurst(t *testing.T) {
	for _, nodes := range []int{1, 3} {
		t.Run(fmt.Sprintf("replicas_%d", nodes), func(t *testing.T) {
			cfg := kvTestConfig()
			f := startKVStore(t, nodes, cfg)
			a, b := f.node(*cfg), f.node(*cfg)
			var attempts [hostedEndRetries + 2]atomic.Int64
			count := func(n int) { attempts[n].Add(1) }
			a.kv.onAttempts, b.kv.onAttempts = count, count
			defer func() {
				var seen []string
				for n := range attempts {
					if c := attempts[n].Load(); c > 0 {
						seen = append(seen, fmt.Sprintf("%d:%d", n, c))
					}
				}
				t.Logf("result: replicas=%d changes by attempt count %s", nodes, strings.Join(seen, " "))
			}()
			sa, sb := a.signIn(t, randomHex(t, 20)), b.signIn(t, randomHex(t, 20))
			const perSession, rounds = 12, 5
			for round := range rounds {
				sc := b.signIn(t, randomHex(t, 20))
				var mu sync.Mutex
				codes := map[int]int{}
				var slowest time.Duration
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range 2 * perSession {
					n, sid := a, sa
					if i%2 == 1 {
						n, sid = b, sb
					}
					wg.Go(func() {
						<-start
						t0 := time.Now()
						code := n.query(sid, i%3 == 0)
						mu.Lock()
						codes[code]++
						slowest = max(slowest, time.Since(t0))
						mu.Unlock()
					})
				}
				var logout int
				wg.Go(func() {
					<-start
					logout = b.serve(sameOriginRequest(http.MethodPost, "/auth/signout", "", sc)).Code
				})
				t0 := time.Now()
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)
				t.Logf("result: replicas=%d round=%d admitted=%d/%d codes=%v logout=%d slowest=%s total=%s", nodes, round,
					codes[http.StatusOK], 2*perSession, codes, logout, slowest.Round(time.Millisecond), elapsed.Round(time.Millisecond))
				assert.Equal(t, 2*perSession, codes[http.StatusOK], "round %d", round)
				assert.Equal(t, http.StatusNoContent, logout, "round %d", round)
				assert.Less(t, elapsed, hostedStoreBudget, "round %d ends before the next poll", round)
				assert.Equal(t, http.StatusUnauthorized, a.query(sc, false))
			}
		})
	}
}

// redeemOnce runs continue and redeem on n and returns the redeem reply.
func (n *kvNode) redeemOnce(t *testing.T, secret string) (*httptest.ResponseRecorder, string, string) {
	pid := n.pending(t, secret)
	nonce := n.nonce(t, pid, "")
	return n.serve(redeemRequest(pid, nonce)), pid, nonce
}

// The redeem asks the gateway who the sealed pending credentials are and
// creates a session only for the exact pending role session.
func TestHostedKV_RedeemChecksPendingIdentity(t *testing.T) {
	var logs strings.Builder
	var logMu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&logMu, &logs}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	cfg := kvTestConfig()
	f := startKVStore(t, 1, cfg)
	secret := randomHex(t, 20)

	t.Run("valid", func(t *testing.T) {
		g := &stsGateway{}
		a := f.nodeVia(*cfg, g)
		w, _, _ := a.redeemOnce(t, secret)
		require.Equal(t, http.StatusSeeOther, w.Code)
		sid, set := cookieValue(w, hostedSessionCookie)
		require.True(t, set)
		assert.Equal(t, []string{"ASIAHOSTEDKVTEST0001"}, g.signers, "one identity check signed with the pending credentials")
		assert.Equal(t, http.StatusOK, a.query(sid, false))
	})

	cases := map[string]struct {
		gw   *stsGateway
		code int
	}{
		"other role session": {&stsGateway{arn: "arn:aws:sts::000000000001:assumed-role/reader/other"}, http.StatusForbidden},
		"other role":         {&stsGateway{arn: "arn:aws:sts::000000000001:assumed-role/admin/new"}, http.StatusForbidden},
		"other account":      {&stsGateway{account: "000000000002"}, http.StatusForbidden},
		"revoked session":    {&stsGateway{status: http.StatusForbidden}, http.StatusForbidden},
		"gateway error":      {&stsGateway{status: http.StatusInternalServerError}, http.StatusServiceUnavailable},
		"gateway throttled":  {&stsGateway{status: http.StatusTooManyRequests}, http.StatusServiceUnavailable},
		"gateway down":       {&stsGateway{down: true}, http.StatusServiceUnavailable},
		"gateway redirect":   {&stsGateway{redirect: true}, http.StatusServiceUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			a := f.nodeVia(*cfg, c.gw)
			w, pid, nonce := a.redeemOnce(t, secret)
			assert.Equal(t, c.code, w.Code)
			_, set := cookieValue(w, hostedSessionCookie)
			assert.False(t, set, "no session cookie")
			assert.Len(t, c.gw.signers, 1)
			assert.Equal(t, 1, c.gw.requests, "no redirect is followed with the credentials")
			raw := f.raw(t)
			assert.Contains(t, raw, digest("pending", pid), "the pending sign-in stays until it expires")
			if c.code == http.StatusForbidden {
				assert.NotContains(t, raw, digest("nonce", nonce), "a refused identity spends the nonce")
			} else {
				assert.Contains(t, raw, digest("nonce", nonce), "an unavailable gateway leaves the nonce for a retry")
			}
		})
	}

	t.Run("cutoff after the identity check", func(t *testing.T) {
		f.rewrite(t, clearSignIns, "")
		g := &stsGateway{}
		a := f.nodeVia(*cfg, g)
		a.b.afterVerify = func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, CutoffHostedStore(ctx, f.admin, kvTestKey))
		}
		w, _, nonce := a.redeemOnce(t, secret)
		assert.Equal(t, http.StatusForbidden, w.Code, "the cutoff wins over the earlier identity check")
		_, set := cookieValue(w, hostedSessionCookie)
		assert.False(t, set)
		assert.Len(t, g.signers, 1)
		var rec struct {
			Sessions map[string]json.RawMessage `json:"sessions"`
		}
		raw := f.raw(t)
		require.NoError(t, json.Unmarshal([]byte(raw), &rec))
		assert.Empty(t, rec.Sessions)
		assert.NotContains(t, raw, digest("nonce", nonce))
	})

	pendingEdits := map[string]func(map[string]any){
		"identity": func(p map[string]any) { p["identity"] = "other-identity" },
		"arn":      func(p map[string]any) { p["arn"] = "arn:aws:sts::000000000001:assumed-role/reader/other" },
		"account":  func(p map[string]any) { p["account"] = "000000000009" },
		"expiry":   func(p map[string]any) { p["exp"] = later(t, p["exp"]) },
		"sts end":  func(p map[string]any) { p["sts_end"] = later(t, p["sts_end"]) },
	}
	for name, edit := range pendingEdits {
		t.Run("pending "+name+" changed after the identity check", func(t *testing.T) {
			f.rewrite(t, clearSignIns, "")
			g := &stsGateway{}
			a := f.nodeVia(*cfg, g)
			a.b.afterVerify = func() {
				f.rewrite(t, func(rec map[string]any) {
					for _, p := range rec["pending"].(map[string]any) {
						edit(p.(map[string]any))
					}
				}, "")
			}
			w, _, _ := a.redeemOnce(t, secret)
			assert.Equal(t, http.StatusForbidden, w.Code, "the write needs the entry that was checked")
			_, set := cookieValue(w, hostedSessionCookie)
			assert.False(t, set)
			assert.Len(t, g.signers, 1)
			var rec struct {
				Sessions map[string]json.RawMessage `json:"sessions"`
			}
			require.NoError(t, json.Unmarshal([]byte(f.raw(t)), &rec))
			assert.Empty(t, rec.Sessions)
		})
	}

	spend := map[string]struct {
		kv       *lostAckKV
		code     int
		location string
	}{
		"definite store failure": {&lostAckKV{fail: nats.ErrNoResponders}, http.StatusServiceUnavailable, ""},
		"unknown, not applied":   {&lostAckKV{}, http.StatusSeeOther, "/auth/oidc/start"},
		"unknown, applied":       {&lostAckKV{apply: true}, http.StatusSeeOther, "/auth/oidc/start"},
	}
	for name, c := range spend {
		t.Run("refusal not committed: "+name, func(t *testing.T) {
			f.rewrite(t, clearSignIns, "")
			g := &stsGateway{status: http.StatusForbidden}
			a := f.nodeVia(*cfg, g)
			pid := a.pending(t, secret)
			nonce := a.nonce(t, pid, "")
			c.kv.KeyValue = a.kv.kv
			c.kv.armed.Store(true)
			a.kv.kv = c.kv
			w := a.serve(redeemRequest(pid, nonce))
			assert.Equal(t, c.code, w.Code, "a refusal is reported only after the nonce write")
			assert.Equal(t, c.location, w.Header().Get("Location"))
			_, set := cookieValue(w, hostedSessionCookie)
			assert.False(t, set)
			assert.Len(t, g.signers, 1)
			if c.code == http.StatusServiceUnavailable {
				assert.Contains(t, f.raw(t), digest("nonce", nonce), "nothing was written")
			}
		})
	}

	t.Run("refused before the gateway", func(t *testing.T) {
		f.rewrite(t, clearSignIns, "")
		g := &stsGateway{}
		a := f.nodeVia(*cfg, g)
		pid := a.pending(t, secret)
		w := a.serve(redeemRequest(pid, "not-a-nonce"))
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Empty(t, g.signers, "a bad nonce reaches no gateway")
	})

	logMu.Lock()
	out := logs.String()
	logMu.Unlock()
	for _, v := range []string{secret, "ASIAHOSTEDKVTEST0001", "Credential="} {
		assert.NotContains(t, out, v, "no credential in the logs")
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// clearSignIns drops the pending sign-ins, nonces and sessions that earlier
// cases left.
func clearSignIns(rec map[string]any) {
	rec["pending"], rec["nonces"], rec["sessions"] = map[string]any{}, map[string]any{}, map[string]any{}
}

// later moves a stored time 1s forward and keeps it exact.
func later(t *testing.T, v any) json.Number {
	n, err := v.(json.Number).Int64()
	require.NoError(t, err)
	return json.Number(strconv.FormatInt(n+int64(time.Second), 10))
}
