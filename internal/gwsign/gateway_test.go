package gwsign

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCA writes srv's certificate as a PEM CA file and returns its path.
func writeCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func tlsServer(t *testing.T, maxVersion uint16) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = &tls.Config{MaxVersion: maxVersion}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestGatewayHTTPClient_RefusesUnusableCA(t *testing.T) {
	if _, err := GatewayHTTPClient(filepath.Join(t.TempDir(), "nope.pem"), time.Second); err == nil {
		t.Error("missing CA file: client built")
	}
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := GatewayHTTPClient(bad, time.Second); err == nil {
		t.Error("CA file with no certificates: client built")
	}
}

func TestGatewayHTTPClient_PinsCAAndTimeout(t *testing.T) {
	srv := tlsServer(t, tls.VersionTLS13)
	c, err := GatewayHTTPClient(writeCA(t, srv), 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if c.Timeout != 7*time.Second {
		t.Errorf("Timeout = %s, want 7s", c.Timeout)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("TLS 1.3 server with pinned CA: %v", err)
	}
	_ = resp.Body.Close()

	// Without the pin the test CA is not trusted.
	sys, err := GatewayHTTPClient("", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := sys.Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Error("system trust store accepted the test CA")
	}
}

func TestGatewayHTTPClient_RefusesTLS12(t *testing.T) {
	srv := tlsServer(t, tls.VersionTLS12)
	c, err := GatewayHTTPClient(writeCA(t, srv), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := c.Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("client negotiated TLS 1.2")
	}
}

func TestDecodeQueryResult(t *testing.T) {
	var out struct {
		Name string `xml:"Name"`
	}
	body := []byte(`<DoThingResponse><ResponseMetadata/><DoThingResult><Name>x</Name></DoThingResult></DoThingResponse>`)
	if err := DecodeQueryResult(body, "DoThing", &out); err != nil || out.Name != "x" {
		t.Fatalf("DecodeQueryResult = %v, Name %q", err, out.Name)
	}
	err := DecodeQueryResult([]byte(`<OtherResponse><OtherResult/></OtherResponse>`), "DoThing", &out)
	if err == nil || !strings.Contains(err.Error(), "<DoThingResult>") {
		t.Errorf("wrong result element: err = %v", err)
	}
	if err := DecodeQueryResult([]byte(`<DoThingResponse><DoThingResult>`), "DoThing", &out); err == nil {
		t.Error("truncated body decoded")
	}
}

func TestParseQueryError(t *testing.T) {
	code, msg, ok := ParseQueryError([]byte(`<ErrorResponse><Error><Code>Throttling</Code><Message>slow down</Message></Error></ErrorResponse>`))
	if !ok || code != "Throttling" || msg != "slow down" {
		t.Errorf("envelope: got %q %q %v", code, msg, ok)
	}
	for name, body := range map[string]string{
		"not XML":    "Bad Gateway",
		"no code":    `<ErrorResponse><Error><Message>m</Message></Error></ErrorResponse>`,
		"other root": `<Response><Error><Code>X</Code></Error></Response>`,
	} {
		if _, _, ok := ParseQueryError([]byte(body)); ok {
			t.Errorf("%s: parsed as an error envelope", name)
		}
	}
}
