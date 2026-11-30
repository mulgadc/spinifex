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
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	operatoradmin "github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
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

// The resolution retry: a slow predastore start or a transient blip is what
// retries cover, and a build that does not serve the assertion fails all of
// them quickly. Vars so tests shrink the wait.
var (
	teardownEnforcementAttempts = 5
	teardownEnforcementRetry    = time.Second
)

// teardownStoreSource resolves the reaper's store lazily: at teardown time,
// with the enforcement assertion re-checked and retried, so a slow
// predastore start or a transient blip does not pin the reaper to the system
// credential for the gateway's whole life. A source whose enforcement never
// verifies fails the teardown with the cause — the conservative direction,
// rather than silently deleting through the unscoped system credential.
type teardownStoreSource struct {
	nodeConfig config.Config
	rootCAs    *x509.CertPool
	fallback   *objectstore.S3ObjectStore
	verify     func(ctx context.Context, adminURL string, rootCAs *x509.CertPool) error

	mu       sync.Mutex
	resolved *objectstore.S3ObjectStore
}

// newTeardownStoreSource wraps the system store as the reaper's lazy source:
// the reaper's credential is selected on the teardown path, not at startup.
func newTeardownStoreSource(nodeConfig config.Config, rootCAs *x509.CertPool, fallback *objectstore.S3ObjectStore) *teardownStoreSource {
	return &teardownStoreSource{
		nodeConfig: nodeConfig,
		rootCAs:    rootCAs,
		fallback:   fallback,
		verify:     verifyTeardownEnforcement,
	}
}

// store resolves the teardown store: verify with retries, load the
// gateway-only credential file, build the store, cache it. A verification
// that never lands is an error carrying the cause, and the next teardown
// attempt resolves again.
func (l *teardownStoreSource) store(ctx context.Context) (*objectstore.S3ObjectStore, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.resolved != nil {
		return l.resolved, nil
	}
	url := predastoreAdminURL(l.nodeConfig)
	var err error
	for attempt := 0; attempt < teardownEnforcementAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(teardownEnforcementRetry)
		}
		if err = l.verify(ctx, url, l.rootCAs); err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the local predastore does not assert teardown policy enforcement: %w", err)
	}
	accessKey, secretKey, err := readTeardownCredentials(l.nodeConfig.Predastore.TeardownCredentialsFile)
	if err != nil {
		return nil, fmt.Errorf("read the account-teardown credential file: %w", err)
	}
	l.resolved = objectstore.NewS3ObjectStoreFromConfig(
		netaddr.DialTarget(l.nodeConfig.Predastore.Host),
		l.nodeConfig.Predastore.Region,
		accessKey, secretKey,
	)
	return l.resolved, nil
}

// The BucketStore surface, each method resolving the store first: the
// reaper's credential is selected on the teardown path, at the first call
// that needs it, with the enforcement assertion re-checked and retried.

func (l *teardownStoreSource) ListBucketsForOwner(ctx context.Context, accountID string) ([]string, error) {
	s, err := l.store(ctx)
	if err != nil {
		return nil, err
	}
	return s.ListBucketsForOwner(ctx, accountID)
}

func (l *teardownStoreSource) GetBucketVersioning(ctx context.Context, bucket, accountID string) (string, error) {
	s, err := l.store(ctx)
	if err != nil {
		return "", err
	}
	return s.GetBucketVersioning(ctx, bucket, accountID)
}

func (l *teardownStoreSource) ListObjectsV2(ctx context.Context, input *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	s, err := l.store(ctx)
	if err != nil {
		return nil, err
	}
	return s.ListObjectsV2(ctx, input)
}

func (l *teardownStoreSource) ListObjectVersions(ctx context.Context, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
	s, err := l.store(ctx)
	if err != nil {
		return nil, err
	}
	return s.ListObjectVersions(ctx, input)
}

func (l *teardownStoreSource) DeleteObject(ctx context.Context, input *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	s, err := l.store(ctx)
	if err != nil {
		return nil, err
	}
	return s.DeleteObject(ctx, input)
}

func (l *teardownStoreSource) ListMultipartUploads(ctx context.Context, bucket, accountID string) ([]objectstore.MultipartUploadRef, error) {
	s, err := l.store(ctx)
	if err != nil {
		return nil, err
	}
	return s.ListMultipartUploads(ctx, bucket, accountID)
}

func (l *teardownStoreSource) AbortMultipartUpload(ctx context.Context, upload objectstore.MultipartUploadRef, accountID string) error {
	s, err := l.store(ctx)
	if err != nil {
		return err
	}
	return s.AbortMultipartUpload(ctx, upload, accountID)
}

func (l *teardownStoreSource) DeleteBucket(ctx context.Context, bucket, accountID string) error {
	s, err := l.store(ctx)
	if err != nil {
		return err
	}
	return s.DeleteBucket(ctx, bucket, accountID)
}
