package awsgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	operatoradmin "github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/pelletier/go-toml/v2"
)

// The account-teardown credential's path from render to use: the installer
// renders the pair into a gateway-only file when the deployment turned the
// enforcement gate on, spinifex.toml names the file, and the gateway builds
// the reaper's store from it only after the local predastore asserts it
// enforces service-account policies tied to authorized teardowns. A CLI flag
// and a rendered file are not verification, and a gate that does not tie each
// mutation to an authorized teardown must not carry the grant.

// teardownCredentials is the gateway-only credential file's shape.
type teardownCredentials struct {
	AccessKey string `toml:"accesskey"`
	SecretKey string `toml:"secretkey"`
}

// readTeardownCredentials loads the account-teardown pair from the
// gateway-only credential file. A file that is missing, unreadable or
// carries an incomplete pair is an error: the caller keeps the reaper on the
// system store and says so.
func readTeardownCredentials(path string) (string, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	var creds teardownCredentials
	if err := toml.Unmarshal(b, &creds); err != nil {
		return "", "", fmt.Errorf("parse %s: %w", path, err)
	}
	if creds.AccessKey == "" || creds.SecretKey == "" {
		return "", "", fmt.Errorf("%s carries no complete pair", path)
	}
	return creds.AccessKey, creds.SecretKey, nil
}

// teardownEnforcement is the assertion predastore's admin endpoint returns
// when the build enforces service-account policies tied to authorized
// teardowns. The endpoint is the enforcing build's contract: a build that
// does not serve it, or serves it with either assertion false, is not
// verified, and the gateway does not load the teardown credential.
type teardownEnforcement struct {
	ServiceAccountPolicies      bool `json:"service_account_policies"`
	TeardownAuthorizedMutations bool `json:"teardown_authorized_mutations"`
}

// predastoreAdminURL is the local predastore's admin endpoint the gateway
// verifies its enforcement assertion against: the S3 host's address on the
// admin port.
func predastoreAdminURL(nodeConfig config.Config) string {
	host := nodeConfig.Predastore.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(operatoradmin.PredastoreAdminPort))
}

// verifyTeardownEnforcement asks predastore's admin endpoint whether it
// enforces service-account policies tied to authorized teardowns. Any
// failure — an unreachable endpoint, a build that does not serve the
// assertion, an assertion that is not true on both counts — is unverified,
// and the caller keeps the reaper off the teardown credential.
func verifyTeardownEnforcement(ctx context.Context, adminURL string, rootCAs *x509.CertPool) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, adminURL+"/admin/policy-enforcement", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("the enforcement assertion is unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the enforcement assertion returned %s", resp.Status)
	}
	var asserted teardownEnforcement
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&asserted); err != nil {
		return fmt.Errorf("the enforcement assertion is unreadable: %w", err)
	}
	if !asserted.ServiceAccountPolicies || !asserted.TeardownAuthorizedMutations {
		return fmt.Errorf("the build does not assert enforcement (service_account_policies=%t, teardown_authorized_mutations=%t)",
			asserted.ServiceAccountPolicies, asserted.TeardownAuthorizedMutations)
	}
	return nil
}
