package gwsign

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
)

// GatewayHTTPClient builds a TLS 1.3 client for the AWS gateway. caPath
// optionally pins the gateway CA; empty relies on the system trust store.
// timeout bounds one call. Callers add their own error prefix.
func GatewayHTTPClient(caPath string, timeout time.Duration) (*http.Client, error) {
	tlsCfg := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: tlsconfig.Curves,
	}
	if caPath != "" {
		pem, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read gateway CA %q: %w", caPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("gateway CA %q has no usable certificates", caPath)
		}
		tlsCfg.RootCAs = pool
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{TLSClientConfig: tlsCfg, MaxIdleConns: 2, IdleConnTimeout: 30 * time.Second},
	}, nil
}

// DecodeQueryResult decodes the <actionResult> element of a Query protocol
// response into out. It scans for the element because the wrapper names
// change with the action.
func DecodeQueryResult(body []byte, action string, out any) error {
	want := action + "Result"
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("response carries no <%s> element", want)
		}
		if err != nil {
			return err
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local == want {
			return dec.DecodeElement(out, &start)
		}
	}
}

// ParseQueryError reads the code and message of a Query protocol
// <ErrorResponse>. ok is false when body is not that envelope or has no code.
func ParseQueryError(body []byte) (code, message string, ok bool) {
	var env struct {
		XMLName xml.Name `xml:"ErrorResponse"`
		Error   struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
	}
	if err := xml.Unmarshal(body, &env); err != nil || env.Error.Code == "" {
		return "", "", false
	}
	return env.Error.Code, env.Error.Message, true
}
