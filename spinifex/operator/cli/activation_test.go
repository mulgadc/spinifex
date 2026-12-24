package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/activationstub"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/runtime/formation"
	"github.com/nats-io/nats.go/jetstream"
	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCID = "6f1d2c3b-4a59-4e8f-9a0b-1c2d3e4f5a6b"

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestResolveOperatorEmail_Precedence(t *testing.T) {
	t.Parallel()
	installEnv := writeFile(t, "install.env", "OTHER=1\nSPINIFEX_EMAIL=\"file@example.com\"\n")
	tomlPath := writeFile(t, "spinifex.toml", "[operator]\nemail = \"toml@example.com\"\n")
	env := envOf(map[string]string{emailEnv: "env@example.com"})
	prompt := func() emailSources {
		return emailSources{Interactive: true, In: strings.NewReader("tty@example.com\n"), Out: io.Discard}
	}

	cases := []struct {
		name string
		src  emailSources
		want string
	}{
		{"flag wins", emailSources{Flag: " flag@example.com ", Getenv: env, InstallEnv: installEnv, TOMLPath: tomlPath}, "flag@example.com"},
		{"then SPINIFEX_EMAIL", emailSources{Getenv: env, InstallEnv: installEnv, TOMLPath: tomlPath}, "env@example.com"},
		{"then install.env", emailSources{Getenv: envOf(nil), InstallEnv: installEnv, TOMLPath: tomlPath}, "file@example.com"},
		{"then the existing spinifex.toml", emailSources{InstallEnv: filepath.Join(t.TempDir(), "absent"), TOMLPath: tomlPath}, "toml@example.com"},
		{"then the prompt", func() emailSources { s := prompt(); s.TOMLPath = filepath.Join(t.TempDir(), "absent"); return s }(), "tty@example.com"},
	}
	for _, c := range cases {
		got, err := resolveOperatorEmail(c.src)
		require.NoError(t, err, c.name)
		assert.Equal(t, c.want, got, c.name)
	}
}

func TestResolveOperatorEmail_InvalidSourcesFail(t *testing.T) {
	t.Parallel()
	_, err := resolveOperatorEmail(emailSources{Flag: "nope"})
	require.ErrorContains(t, err, "--email")
	_, err = resolveOperatorEmail(emailSources{Getenv: envOf(map[string]string{emailEnv: "nope"})})
	require.ErrorContains(t, err, emailEnv)
	_, err = resolveOperatorEmail(emailSources{InstallEnv: writeFile(t, "install.env", "SPINIFEX_EMAIL=nope\n")})
	require.ErrorContains(t, err, "install.env")
	dir := filepath.Join(t.TempDir(), "dir")
	require.NoError(t, os.Mkdir(dir, 0o700))
	_, err = resolveOperatorEmail(emailSources{InstallEnv: dir})
	require.Error(t, err, "an unreadable install.env is an error, not a skip")
}

func TestResolveOperatorEmail_NoTTYNeverPrompts(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	got, err := resolveOperatorEmail(emailSources{Interactive: false, In: strings.NewReader("tty@example.com\n"), Out: &out})
	require.NoError(t, err)
	assert.Empty(t, got, "a scripted init continues without an email")
	assert.Empty(t, out.String(), "nothing is asked without a terminal")
}

func TestPromptOperatorEmail(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	assert.Empty(t, promptOperatorEmail(strings.NewReader("\n"), &out), "Enter skips")
	assert.Contains(t, out.String(), "Enter to skip")

	out.Reset()
	assert.Equal(t, "ok@example.com", promptOperatorEmail(strings.NewReader("bad\nok@example.com\n"), &out))
	assert.Contains(t, out.String(), `"bad" is not a valid email address`)

	out.Reset()
	assert.Empty(t, promptOperatorEmail(strings.NewReader("a\nb\nc\nd@example.com\n"), &out))
	assert.Contains(t, out.String(), "The console asks for one")

	assert.Empty(t, promptOperatorEmail(strings.NewReader("bad"), io.Discard), "end of input stops the prompt")
}

func TestClusterActivation(t *testing.T) {
	t.Parallel()
	tomlPath := writeFile(t, "spinifex.toml", "[operator]\ncluster_id = \""+testCID+"\"\nactivation = \"required\"\n")
	id, mode, err := clusterActivation(tomlPath, false)
	require.NoError(t, err)
	assert.Equal(t, testCID, id, "a re-init keeps the cluster id")
	assert.Equal(t, activation.ModeRequired, mode)

	id, mode, err = clusterActivation(filepath.Join(t.TempDir(), "absent"), true)
	require.NoError(t, err)
	assert.True(t, activation.ValidClusterID(id))
	assert.Equal(t, activation.ModeOff, mode, "call home off writes mode off")

	// Verifies: Q-529
	offPath := writeFile(t, "off.toml", "[operator]\ncluster_id = \""+testCID+"\"\nactivation = \"off\"\n")
	id, mode, err = clusterActivation(offPath, false)
	require.NoError(t, err)
	assert.Equal(t, testCID, id)
	assert.Equal(t, activation.ModeOff, mode, "init --force without the opt-out keeps an opted-out cluster off")
	assert.False(t, initSendsCallHome(initOperator(id, mode, "ops@example.com"), false), "an opted-out cluster does not call home on re-init")
	assert.True(t, initSendsCallHome(initOperator(id, activation.ModeRequired, ""), false))
	assert.False(t, initSendsCallHome(initOperator(id, activation.ModeRequired, ""), true))

	noModePath := writeFile(t, "nomode.toml", "[operator]\ncluster_id = \""+testCID+"\"\n")
	_, mode, err = clusterActivation(noModePath, true)
	require.NoError(t, err)
	assert.Equal(t, activation.ModeOff, mode, "with no recorded mode this run decides")

	assert.True(t, telemetryDisabled(true, envOf(nil)))
	assert.True(t, telemetryDisabled(false, envOf(map[string]string{"SPX_NO_TELEMETRY": "1"})))
	assert.False(t, telemetryDisabled(false, envOf(map[string]string{"SPX_NO_TELEMETRY": "0"})))
}

func TestJoinOperator_FromFormationResponse(t *testing.T) {
	t.Parallel()
	assert.Equal(t, formation.OperatorInfo{}, joinOperator(&formation.StatusResponse{}), "an old init node sends none")
	assert.Equal(t, formation.OperatorInfo{}, joinOperator(&formation.StatusResponse{Operator: &formation.OperatorInfo{ClusterID: "x"}}))
	assert.Equal(t, formation.OperatorInfo{ClusterID: testCID, Activation: "required"},
		joinOperator(&formation.StatusResponse{Operator: &formation.OperatorInfo{ClusterID: testCID, Activation: "notice"}}))
	assert.Equal(t, formation.OperatorInfo{ClusterID: testCID, Activation: "off"},
		joinOperator(&formation.StatusResponse{Operator: &formation.OperatorInfo{ClusterID: testCID, Activation: "off"}}))
	assert.Equal(t, formation.OperatorInfo{ClusterID: testCID, Activation: "required", Email: "ops@example.com"},
		joinOperator(&formation.StatusResponse{Operator: &formation.OperatorInfo{ClusterID: testCID, Activation: "required", Email: "ops@example.com"}}))
	assert.Empty(t, joinOperator(&formation.StatusResponse{Operator: &formation.OperatorInfo{ClusterID: testCID, Email: "bad"}}).Email)
	assert.Equal(t, "local@example.com", joinEmail(formation.OperatorInfo{}, "local@example.com"), "an old init node sends no email")
}

// The join node writes the cluster id from the formation response into its
// own spinifex.toml, where the gateway config reads it back.
func TestJoinWritesClusterIDToConfig(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(formation.StatusResponse{Complete: true, Operator: &formation.OperatorInfo{ClusterID: testCID, Activation: "required"}})
	require.NoError(t, err)
	var resp formation.StatusResponse
	require.NoError(t, json.Unmarshal(raw, &resp))
	op := joinOperator(&resp)

	path := filepath.Join(t.TempDir(), "spinifex.toml")
	require.NoError(t, admin.GenerateConfigFile(path, spinifexTomlTemplate, admin.ConfigSettings{
		Node: "node2", Region: "ap-southeast-2", ClusterID: op.ClusterID, ActivationMode: op.Activation,
	}))
	assert.Equal(t, admin.OperatorSection{ClusterID: testCID, Activation: "required"}, admin.ReadOperatorSection(path))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())
	var cfg config.ClusterConfig
	require.NoError(t, v.Unmarshal(&cfg))
	assert.Equal(t, config.OperatorConfig{ClusterID: testCID, Activation: "required"}, cfg.Operator)
}

func TestSpinifexTomlOperatorBlock(t *testing.T) {
	t.Parallel()
	render := func(s admin.ConfigSettings) map[string]any {
		path := filepath.Join(t.TempDir(), "spinifex.toml")
		s.Node, s.Region = "node1", "ap-southeast-2"
		require.NoError(t, admin.GenerateConfigFile(path, spinifexTomlTemplate, s))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, toml.Unmarshal(raw, &doc))
		return doc
	}
	assert.NotContains(t, render(admin.ConfigSettings{}), "operator")
	assert.Equal(t, map[string]any{"email": "ops@example.com"}, render(admin.ConfigSettings{OperatorEmail: "ops@example.com"})["operator"])
	assert.Equal(t, map[string]any{"email": "ops@example.com", "cluster_id": testCID, "activation": "off"},
		render(admin.ConfigSettings{OperatorEmail: "ops@example.com", ClusterID: testCID, ActivationMode: "off"})["operator"])
}

// startFormation runs a real formation server for one node, holding the
// [operator] block that init builds, and returns its status URL.
func startFormation(t *testing.T, op formation.OperatorInfo) string {
	t.Helper()
	admin.ShortenCertKeyBitsForTest(t, 1024)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	require.NoError(t, admin.GenerateCACert(certPath, keyPath))
	cert, err := os.ReadFile(certPath)
	require.NoError(t, err)
	key, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	const token = "spx_join_dGVzdHRva2VuMTIz"
	fs := formation.NewFormationServer(2, &formation.SharedCredentials{}, string(cert), string(key), nil, token, time.Hour)
	fs.SetOperator(op)
	require.NoError(t, fs.Start(addr))
	t.Cleanup(func() { _ = fs.Shutdown(context.Background()) })
	require.NoError(t, fs.RegisterNode(formation.NodeInfo{Name: "node1", BindIP: "10.0.0.1"}))
	require.NoError(t, fs.RegisterNode(formation.NodeInfo{Name: "node2", BindIP: "10.0.0.2"}))
	return "https://" + addr + "/formation/status?token=" + token
}

// joinStatus fetches the formation status the way join does.
func joinStatus(t *testing.T, statusURL string) formation.StatusResponse {
	t.Helper()
	u, token, _ := strings.Cut(statusURL, "?token=")
	resp, err := waitFormationStatus(formationHTTPClient(), u, token, func(formation.StatusResponse) {})
	require.NoError(t, err)
	return resp
}

// Verifies: Q-529
// Init and join call home with one cluster id, so the install Worker groups
// them as one cluster. The join payload is built from the real formation
// response that the init node serves.
func TestCallHome_InitAndJoinCarryOneClusterID(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []admin.TelemetryPayload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/install", r.URL.Path)
		var p admin.TelemetryPayload
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(admin.CallHomeURLEnv, srv.URL+"/")

	clusterID, mode, err := clusterActivation(filepath.Join(t.TempDir(), "absent"), false)
	require.NoError(t, err)
	op := initOperator(clusterID, mode, "ops@example.com")
	var wg sync.WaitGroup
	callHomeInit(&wg, op, false, telemetryNode{Region: "ap-southeast-2", AZ: "ap-southeast-2a", Node: "node1", Nodes: 2, BindIP: "10.0.0.1"}, "pool")
	wg.Wait()

	resp := joinStatus(t, startFormation(t, op))
	callHomeJoin(&wg, &resp, false, telemetryNode{Region: "ap-southeast-2", AZ: "ap-southeast-2a", Node: "node2", BindIP: "10.0.0.2"})
	wg.Wait()

	// An opted-out cluster calls home from neither path.
	off := initOperator(clusterID, activation.ModeOff, "ops@example.com")
	callHomeInit(&wg, off, false, telemetryNode{Node: "node1"}, "pool")
	offResp := joinStatus(t, startFormation(t, off))
	callHomeJoin(&wg, &offResp, false, telemetryNode{Node: "node2"})
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, payloads, 2)
	initP, joinP := payloads[0], payloads[1]
	assert.Equal(t, "init", initP.Event)
	assert.Equal(t, "join", joinP.Event)
	assert.True(t, activation.ValidClusterID(initP.ClusterID))
	assert.Equal(t, initP.ClusterID, joinP.ClusterID, "the join reports the init node's cluster id")
	for _, p := range payloads {
		assert.Equal(t, admin.ReadMachineID(), p.MachineID)
		assert.Equal(t, Version, p.Version)
		assert.NotEmpty(t, p.BindIP)
	}
	assert.Equal(t, "ops@example.com", initP.Email)
	assert.Empty(t, joinP.Email, "join sends no email, although formation gave it one")
}

// A joined node whose gateway seeds the record first seeds it with the init
// email from the formation response, and the first code goes to that address.
func TestJoinedGatewaySeedsInitEmail(t *testing.T) {
	op := initOperator(testCID, activation.ModeRequired, "ops@example.com")
	resp := joinStatus(t, startFormation(t, op))
	joined := joinOperator(&resp)

	path := filepath.Join(t.TempDir(), "spinifex.toml")
	require.NoError(t, admin.GenerateConfigFile(path, spinifexTomlTemplate, admin.ConfigSettings{
		Node: "node2", Region: "ap-southeast-2",
		OperatorEmail: joinEmail(joined, "joiner@example.com"), ClusterID: joined.ClusterID, ActivationMode: joined.Activation,
	}))
	section := admin.ReadOperatorSection(path)
	require.Equal(t, admin.OperatorSection{Email: "ops@example.com", ClusterID: testCID, Activation: "required"}, section)

	stub := activationstub.New(t)
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "spinifex-cluster-config"})
	require.NoError(t, err)
	api := activation.NewClient()
	api.BaseURL = stub.URL
	svc := &activation.Service{
		Store: activation.Store{Open: func(context.Context) (jetstream.KeyValue, error) { return kv, nil }},
		API:   api, Version: "v1.3.0",
	}
	first, err := activation.NewRecord(activation.Seed{ClusterID: section.ClusterID, Email: section.Email, Activation: section.Activation})
	require.NoError(t, err)
	rec, err := svc.Store.Seed(t.Context(), first)
	require.NoError(t, err)
	assert.Equal(t, "ops@example.com", rec.Email)
	svc.Tick(t.Context())
	require.NotNil(t, stub.Cluster(testCID))
	assert.Equal(t, "ops@example.com", stub.Cluster(testCID).Email)
}

func TestNoTelemetryFlagHiddenFromHelp(t *testing.T) {
	t.Parallel()
	for _, c := range []*struct {
		name  string
		usage string
		flag  bool
	}{
		{"init", adminInitCmd.UsageString(), adminInitCmd.Flags().Lookup("no-telemetry") != nil},
		{"join", adminJoinCmd.UsageString(), adminJoinCmd.Flags().Lookup("no-telemetry") != nil},
	} {
		assert.NotContains(t, c.usage, "no-telemetry", c.name)
		assert.True(t, c.flag, "%s still accepts --no-telemetry", c.name)
	}
}

func TestActivateRequest(t *testing.T) {
	t.Parallel()
	form, err := activateRequest(nil, false, "")
	require.NoError(t, err)
	assert.Equal(t, "GetActivationStatus", form.Get("Action"))

	form, err = activateRequest([]string{" 123456 "}, false, "")
	require.NoError(t, err)
	assert.Equal(t, "ActivateCluster", form.Get("Action"))
	assert.Equal(t, "123456", form.Get("Code"))

	form, err = activateRequest(nil, true, "")
	require.NoError(t, err)
	assert.Equal(t, "true", form.Get("Resend"))

	form, err = activateRequest(nil, false, "new@example.com")
	require.NoError(t, err)
	assert.Equal(t, "SetActivationEmail", form.Get("Action"))
	assert.Equal(t, "new@example.com", form.Get("Email"))

	_, err = activateRequest([]string{"123456"}, true, "")
	require.Error(t, err)
	_, err = activateRequest(nil, false, "nope")
	require.ErrorContains(t, err, "--email")
}

func TestRenderActivation(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	renderActivation(&out, activation.AdminStatus{ClusterID: testCID, Mode: "required", State: "no-email", Reachable: true})
	assert.Contains(t, out.String(), "Email:       (none)")
	assert.Contains(t, out.String(), "spx admin activate --email")

	out.Reset()
	renderActivation(&out, activation.AdminStatus{ClusterID: testCID, Mode: "required", State: "pending", Email: "a@b.co"})
	assert.Contains(t, out.String(), "spx admin activate <code>")
	assert.Contains(t, out.String(), "cannot be reached")

	out.Reset()
	renderActivation(&out, activation.AdminStatus{ClusterID: testCID, Mode: "required", State: "activated", Reachable: true, Email: "a@b.co"})
	assert.NotContains(t, out.String(), "spx admin activate")
}

type headerRoundTripper struct{ header string }

func (h headerRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
	if h.header != "" {
		resp.Header.Set(activation.HeaderName, h.header)
	}
	return resp, nil
}

func TestActivationBanner_OncePerCommand(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	once := &sync.Once{}
	gated := &activationBanner{next: headerRoundTripper{header: "required"}, out: &out, once: once}
	client := &http.Client{Transport: gated}
	for range 3 {
		resp, err := client.Get("https://gateway.invalid/")
		require.NoError(t, err)
		resp.Body.Close()
	}
	assert.Equal(t, activationBannerText+"\n", out.String(), "one plain banner, with no colour off a terminal")

	var quiet bytes.Buffer
	open := &http.Client{Transport: &activationBanner{next: headerRoundTripper{}, out: &quiet, once: &sync.Once{}}}
	resp, err := open.Get("https://gateway.invalid/")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Empty(t, quiet.String())
}

func TestReadEnvFileValue(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "install.env", "# comment\nSPINIFEX_EMAIL='a@b.co'\nSPINIFEX_EMAIL_X=no\n")
	v, err := readEnvFileValue(path, emailEnv)
	require.NoError(t, err)
	assert.Equal(t, "a@b.co", v)
	v, err = readEnvFileValue(filepath.Join(t.TempDir(), "absent"), emailEnv)
	require.NoError(t, err)
	assert.Empty(t, v)
}
