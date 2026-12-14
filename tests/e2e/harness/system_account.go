//go:build e2e

package harness

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
)

// systemCredentialsFile holds the gateway credentials for the system account,
// written root-owned 0600 at bootstrap.
const systemCredentialsFile = "system-credentials.json"

// The on-disk shape the cluster bootstrap writes.
type systemCredentials struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// SystemAWSClient builds an AWSClient authenticated as the system account.
//
// A VM a service owns on a customer's behalf — an RDS DB instance's engine VM,
// an ELBv2 load balancer — is hidden from every caller but the system account,
// so a suite's own tenant credentials describe nothing about it. Every
// assertion about the resources behind a managed service needs this client.
//
// Reading the credential file requires passwordless sudo, and its absence is a
// hard failure rather than a skip: a suite that silently loses its system-side
// assertions still reports green.
func SystemAWSClient(t *testing.T, env *Env) *AWSClient {
	t.Helper()
	accessKey, secretKey := SystemCredentials(t, env)
	return NewAWSClientWithCreds(t, env, accessKey, secretKey)
}

// SystemCredentials returns the system account's access key and secret key.
// The node's Predastore config holds the same keys, so a client built with
// them sees the buckets that spx admin s3 sees on this node.
func SystemCredentials(t *testing.T, env *Env) (string, string) {
	t.Helper()
	if env.ConfigDir == "" {
		t.Fatalf("SystemCredentials: no config dir located; set SPINIFEX_CONFIG_DIR")
	}
	path := filepath.Join(env.ConfigDir, systemCredentialsFile)
	out, err := exec.Command("sudo", "-n", "cat", path).Output()
	if err != nil {
		t.Fatalf("SystemCredentials: sudo -n cat %s: %v", path, err)
	}
	var creds systemCredentials
	if err := json.Unmarshal(out, &creds); err != nil {
		t.Fatalf("SystemCredentials: parse %s: %v", path, err)
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		t.Fatalf("SystemCredentials: %s carries no credentials", path)
	}
	return creds.AccessKeyID, creds.SecretAccessKey
}
