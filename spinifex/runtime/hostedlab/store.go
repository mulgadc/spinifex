//go:build hostedlab

package hostedlab

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	"github.com/nats-io/nats.go"

	"github.com/mulgadc/spinifex/spinifex/runtime/roles/spinifexui"
)

// StoreProfile names the isolated console JetStream service and the files
// that only the console identity can read.
type StoreProfile struct {
	// URL is a tls:// URL with a loopback IP address and port.
	URL          string      `json:"url"`
	ServerName   string      `json:"server_name"`
	CAFile       string      `json:"ca_file"`
	User         string      `json:"user"`
	PasswordFile string      `json:"password_file"`
	InboxPrefix  string      `json:"inbox_prefix"`
	Bucket       string      `json:"bucket"`
	Key          string      `json:"key"`
	Cluster      string      `json:"cluster"`
	SealingKeys  SealingKeys `json:"sealing_keys"`
}

// SealingKeys names the current key and an optional previous key that only
// opens records it sealed. Each file holds 32 raw bytes.
type SealingKeys struct {
	Current  KeyFile  `json:"current"`
	Previous *KeyFile `json:"previous"`
}

// KeyFile is one named sealing key file.
type KeyFile struct {
	ID   string `json:"id"`
	File string `json:"file"`
}

func (s *StoreProfile) check() error {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "tls" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("url must be a tls:// URL with no user, path or query")
	}
	addr, err := netip.ParseAddrPort(u.Host)
	if err != nil || !addr.Addr().Unmap().IsLoopback() {
		return errors.New("url must name a loopback IP address and port")
	}
	if s.ServerName == "" || s.User == "" || s.Bucket == "" || s.Key == "" || s.Cluster == "" {
		return errors.New("server_name, user, bucket, key and cluster are required")
	}
	if s.InboxPrefix == "" || strings.HasPrefix(s.InboxPrefix, "_INBOX") || strings.ContainsAny(s.InboxPrefix, "*> \t") {
		return errors.New("inbox_prefix must be a private subject prefix")
	}
	keys := []KeyFile{s.SealingKeys.Current}
	if s.SealingKeys.Previous != nil {
		keys = append(keys, *s.SealingKeys.Previous)
		if s.SealingKeys.Previous.ID == s.SealingKeys.Current.ID {
			return errors.New("sealing key IDs must differ")
		}
	}
	for _, k := range keys {
		if k.ID == "" || !filepath.IsAbs(k.File) {
			return errors.New("each sealing key needs an id and an absolute file path")
		}
	}
	if !filepath.IsAbs(s.CAFile) || !filepath.IsAbs(s.PasswordFile) {
		return errors.New("ca_file and password_file must be absolute paths")
	}
	return nil
}

// open reads the scoped files and connects to the store. It returns no
// fallback: every failure stops the console.
func (s *StoreProfile) open() (*spinifexui.HostedKVStore, error) {
	ca, err := readFile(s.CAFile, 0o022, 64<<10)
	if err != nil {
		return nil, fmt.Errorf("ca_file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("ca_file holds no PEM certificate")
	}
	password, err := readFile(s.PasswordFile, 0o077, 4<<10)
	if err != nil {
		return nil, fmt.Errorf("password_file: %w", err)
	}
	password = bytes.TrimRight(password, "\r\n")
	if len(password) == 0 {
		return nil, errors.New("password_file is empty")
	}
	keys := &fileKeys{current: s.SealingKeys.Current.ID, keys: map[string][]byte{}}
	for _, k := range append([]KeyFile{s.SealingKeys.Current}, previous(s.SealingKeys.Previous)...) {
		key, err := readFile(k.File, 0o077, 64)
		if err != nil {
			return nil, fmt.Errorf("sealing key %s: %w", k.ID, err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("sealing key %s is not 32 bytes", k.ID)
		}
		keys.keys[k.ID] = key
	}
	nc, err := nats.Connect(s.URL, s.connectOptions(roots, string(password))...)
	if err != nil {
		return nil, errors.New("cannot connect to the session store with the configured TLS and credentials")
	}
	return &spinifexui.HostedKVStore{Conn: nc, Bucket: s.Bucket, Key: s.Key, Cluster: s.Cluster, Keys: keys}, nil
}

// connectOptions keep every connect and reconnect on the configured loopback
// endpoint; servers that the store announces are ignored.
func (s *StoreProfile) connectOptions(roots *x509.CertPool, password string) []nats.Option {
	return append(spinifexui.HostedKVConnectOptions(s.InboxPrefix),
		nats.Secure(&tls.Config{RootCAs: roots, ServerName: s.ServerName, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}),
		nats.UserInfo(s.User, password),
		nats.Name("spinifex-ui-session-store"),
		nats.Timeout(5*time.Second),
		nats.MaxReconnects(-1),
		nats.IgnoreDiscoveredServers())
}

func previous(k *KeyFile) []KeyFile {
	if k == nil {
		return nil
	}
	return []KeyFile{*k}
}

// readFile reads a regular file owned by this process user that has none of
// the denied permission bits.
func readFile(path string, denied os.FileMode, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open the file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, errors.New("cannot read the file")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&denied != 0 || !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("must be a regular file of this user with no %#o permission bits", denied)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("cannot read the file within its size limit")
	}
	return raw, nil
}

// fileKeys is the current sealing key and the named previous key.
type fileKeys struct {
	current string
	keys    map[string][]byte
}

var _ spinifexui.HostedKeys = (*fileKeys)(nil)

func (k *fileKeys) Current() (string, []byte, error) { return k.current, k.keys[k.current], nil }

func (k *fileKeys) Key(id string) ([]byte, error) {
	if key, ok := k.keys[id]; ok {
		return key, nil
	}
	return nil, errors.New("sealing key is not configured")
}
