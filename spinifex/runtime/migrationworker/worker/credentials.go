package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
)

// processCredentials is the credential_process output that the AWS SDKs read.
type processCredentials struct {
	Version         int    `json:"Version"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken"`
	Expiration      string `json:"Expiration,omitempty"`
}

// Credentials asks the daemon for the run's session and writes it to w in
// the credential_process format. A refusal writes nothing to w.
func Credentials(w io.Writer, mountDir string) error {
	if mountDir == "" {
		mountDir = mw.MountDir
	}
	c, err := net.DialTimeout("unix", filepath.Join(mountDir, mw.CredSocket), 10*time.Second)
	if err != nil {
		return fmt.Errorf("reach the daemon's credential socket: %w", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if err := json.NewEncoder(c).Encode(mw.CredentialRequest{Version: mw.Version}); err != nil {
		return err
	}
	var r mw.CredentialReply
	if err := json.NewDecoder(io.LimitReader(c, 64<<10)).Decode(&r); err != nil {
		return fmt.Errorf("read the daemon's credential reply: %w", err)
	}
	switch {
	case r.Error != "":
		return errors.New(r.Error)
	case r.Version != mw.Version || r.AccessKeyID == "" || r.SecretAccessKey == "":
		return errors.New("the daemon's credential reply is incomplete")
	}
	return json.NewEncoder(w).Encode(processCredentials{Version: 1, AccessKeyID: r.AccessKeyID,
		SecretAccessKey: r.SecretAccessKey, SessionToken: r.SessionToken, Expiration: r.Expiration})
}
