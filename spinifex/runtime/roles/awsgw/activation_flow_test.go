package awsgw_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit/activationstub"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	operatoradmin "github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/runtime/daemon"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const flowClusterID = "6f1d2c3b-4a59-4e8f-9a0b-1c2d3e4f5a6b"

// activationEnv is a gateway with IAM, STS, the operator actions and the
// public activation route over a real embedded JetStream, as awsgw composes it.
type activationEnv struct {
	*cbEnv

	svc *activation.Service
	h   http.Handler
	now time.Time
}

func newActivationEnv(t *testing.T, apiURL string, seed activation.Seed) *activationEnv {
	t.Helper()
	e := newCBEnv(t, cbEnvOpts{})
	kv, err := e.js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: daemon.ClusterConfigBucket})
	require.NoError(t, err)
	ae := &activationEnv{cbEnv: e, now: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}
	api := activation.NewClient()
	api.BaseURL, api.Backoff = apiURL, time.Millisecond
	ae.svc = &activation.Service{
		Store:   activation.Store{Open: func(context.Context) (jetstream.KeyValue, error) { return kv, nil }},
		API:     api,
		Version: "v1.3.0",
		Now:     func() time.Time { return ae.now },
	}
	first, err := activation.NewRecord(seed)
	require.NoError(t, err)
	_, err = ae.svc.Store.Seed(t.Context(), first)
	require.NoError(t, err)
	ae.svc.Tick(t.Context())

	gw := gwfix.WithDeps(&pipeline.Config{
		DisableLogging: true,
		Region:         gwfix.Region,
		Credentials:    credverify.New(e.counter, e.sts),
		PublicRoutes:   awsgw.PublicRoutes(nil, nil, nil, activation.NewHandler(ae.svc)),
	}, gwfix.Deps{NATS: e.nc, Nodes: 1, IAM: e.counter, STS: e.sts})
	withCapabilities(gw)
	withIAMAndSTS(gw)
	withServices(gw, iamRegistration(gw), stsRegistration(gw), operatoradmin.NewRegistration(operatoradmin.Deps{Activation: ae.svc}))
	ae.h = ae.svc.Header(gw.SetupRoutes())
	e.putUserPolicy(t, "alice", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["spinifex:*","sts:*"],"Resource":"*"}]}`)
	return ae
}

// public calls the unsigned console route.
func (e *activationEnv) public(t *testing.T, method, body string) (*httptest.ResponseRecorder, activation.Status) {
	t.Helper()
	req := httptest.NewRequest(method, activation.PublicPath, strings.NewReader(body))
	req.RemoteAddr = "192.0.2.10:4000"
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	var st activation.Status
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &st), w.Body.String())
	}
	return w, st
}

// adminCall sends a spinifex Query action signed by alice, in account 1.
func (e *activationEnv) adminCall(t *testing.T, form url.Values, out any) *httptest.ResponseRecorder {
	t.Helper()
	rec := e.request(t, e.h, e.alice, "spinifex", form)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), out))
	return rec
}

// Verifies: Q-529
// The whole flow through the real public route, admin actions and header,
// against an activation API stub.
func TestActivationFlow_InProcess(t *testing.T) {
	stub := activationstub.New(t)
	stub.Latest, stub.ChangelogURL = "v1.4.0", "https://mulgadc.com/changelog?ref=abcd1234"
	e := newActivationEnv(t, stub.URL, activation.Seed{ClusterID: flowClusterID, Email: "ops@example.com", Activation: "required"})
	require.Equal(t, 1, stub.Cluster(flowClusterID).Starts, "the gateway sends the first code at start")

	w, st := e.public(t, http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, activation.Status{Mode: "required", State: "pending", Reachable: true, EmailMasked: "o***@example.com"}, st)
	assert.Equal(t, "required", w.Header().Get(activation.HeaderName))

	w, _ = e.public(t, http.MethodPost, `{"action":"code","code":"111111"}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"error":"That code is not correct or has expired."}`, w.Body.String())

	w, _ = e.public(t, http.MethodPost, `{"action":"resend"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 2, stub.Cluster(flowClusterID).Starts)

	w, st = e.public(t, http.MethodPost, `{"action":"email","email":"new@example.com"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "n***@example.com", st.EmailMasked)
	assert.Equal(t, "new@example.com", stub.Cluster(flowClusterID).Email)

	var admin activation.AdminStatus
	signed := e.adminCall(t, url.Values{"Action": {"GetActivationStatus"}}, &admin)
	assert.Equal(t, activation.AdminStatus{
		ClusterID: flowClusterID, Mode: "required", State: "pending", Reachable: true,
		Email: "new@example.com", EmailMasked: "n***@example.com",
	}, admin)
	assert.Equal(t, "required", signed.Header().Get(activation.HeaderName), "a signed API call carries the header too")

	e.adminCall(t, url.Values{"Action": {"ActivateCluster"}, "Resend": {"true"}}, &admin)
	assert.Equal(t, 4, stub.Cluster(flowClusterID).Starts)

	w, st = e.public(t, http.MethodPost, `{"action":"code","code":"`+activationstub.Code+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, activation.StateActivated, st.State)
	assert.Empty(t, w.Header().Get(activation.HeaderName))

	w, st = e.public(t, http.MethodGet, "")
	assert.Equal(t, activation.StateActivated, st.State)
	assert.Empty(t, w.Header().Get(activation.HeaderName))
	assert.Empty(t, e.callerIdentity(t, e.alice).Header().Get(activation.HeaderName), "the header is gone from API calls")

	w, _ = e.public(t, http.MethodPost, `{"action":"email","email":"late@example.com"}`)
	assert.Equal(t, http.StatusConflict, w.Code, "the console route cannot change an activated cluster")

	var up activation.UpdateStatus
	e.adminCall(t, url.Values{"Action": {"GetUpdateStatus"}}, &up)
	assert.Equal(t, activation.UpdateStatus{Current: "v1.3.0", Latest: "v1.4.0", ChangelogURL: "https://mulgadc.com/changelog?ref=abcd1234", UpdateAvailable: true}, up)

	stub.Close()
	e.now = e.now.Add(time.Hour)
	before := stub.Calls("/state")
	w, st = e.public(t, http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, activation.Status{Mode: "required", State: "activated", Reachable: true, EmailMasked: "n***@example.com"}, st,
		"an activated cluster never asks the activation API again")
	assert.Equal(t, before, stub.Calls("/state"))
	session := e.getSessionToken(t, e.alice)
	assert.Equal(t, http.StatusOK, e.callerIdentity(t, session).Code, "sign-in works with the activation API gone")
}

// An activation by link while no gateway was looking is seen on the first
// console load, and the header clears with it.
func TestActivationFlow_RemoteActivationSeenOnFirstLoad(t *testing.T) {
	stub := activationstub.New(t)
	e := newActivationEnv(t, stub.URL, activation.Seed{ClusterID: flowClusterID, Email: "ops@example.com", Activation: "required"})
	assert.True(t, e.svc.Gated())
	stub.Activate(flowClusterID)
	e.now = e.now.Add(24 * time.Hour)

	w, st := e.public(t, http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, activation.StateActivated, st.State)
	assert.Empty(t, w.Header().Get(activation.HeaderName))
	assert.Empty(t, e.callerIdentity(t, e.alice).Header().Get(activation.HeaderName))
}

// Verifies: Q-529
// A cluster with call home off has no gate and signs in with no outbound
// call.
func TestActivationFlow_ModeOffMakesNoOutboundCall(t *testing.T) {
	never := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to the activation API: %s", r.URL.Path)
	}))
	t.Cleanup(never.Close)
	e := newActivationEnv(t, never.URL, activation.Seed{ClusterID: flowClusterID, Email: "ops@example.com", Activation: "off"})

	w, st := e.public(t, http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, activation.ModeOff, st.Mode)
	assert.Empty(t, w.Header().Get(activation.HeaderName))

	session := e.getSessionToken(t, e.alice)
	rec := e.callerIdentity(t, session)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Get(activation.HeaderName))

	var up activation.UpdateStatus
	e.adminCall(t, url.Values{"Action": {"GetUpdateStatus"}}, &up)
	assert.Equal(t, activation.UpdateStatus{Current: "v1.3.0"}, up)
	e.svc.Tick(t.Context())
}

func TestActivationAdminActions_Errors(t *testing.T) {
	stub := activationstub.New(t)
	e := newActivationEnv(t, stub.URL, activation.Seed{ClusterID: flowClusterID, Activation: "required"})
	cases := []struct {
		form url.Values
		code string
	}{
		{url.Values{"Action": {"ActivateCluster"}}, "MissingParameter"},
		{url.Values{"Action": {"ActivateCluster"}, "Code": {"123456"}, "Resend": {"true"}}, "InvalidParameterCombination"},
		{url.Values{"Action": {"ActivateCluster"}, "Code": {"12"}}, "InvalidParameterValue"},
		{url.Values{"Action": {"ActivateCluster"}, "Resend": {"true"}}, "InvalidParameterValue"},
		{url.Values{"Action": {"SetActivationEmail"}}, "MissingParameter"},
		{url.Values{"Action": {"SetActivationEmail"}, "Email": {"nope"}}, "InvalidParameterValue"},
	}
	for _, c := range cases {
		rec := e.request(t, e.h, e.alice, "spinifex", c.form)
		assert.Equal(t, c.code, cbXML(rec.Body.String(), "Code"), "%v: %s", c.form, rec.Body.String())
	}

	var admin activation.AdminStatus
	e.adminCall(t, url.Values{"Action": {"SetActivationEmail"}, "Email": {"ops@example.com"}}, &admin)
	assert.Equal(t, "ops@example.com", admin.Email)
	e.adminCall(t, url.Values{"Action": {"ActivateCluster"}, "Code": {activationstub.Code}}, &admin)
	assert.Equal(t, activation.StateActivated, admin.State)
	rec := e.request(t, e.h, e.alice, "spinifex", url.Values{"Action": {"ActivateCluster"}, "Code": {activationstub.Code}})
	assert.Equal(t, "IncorrectState", cbXML(rec.Body.String(), "Code"))
}
