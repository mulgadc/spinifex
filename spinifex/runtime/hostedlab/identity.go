//go:build hostedlab

package hostedlab

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The console identity inputs, separate from the shared node configuration.
// PlatformCertsEnv names a root-provisioned copy of the public platform
// endpoint certificates, which the console key must not share.
const (
	RegionEnv        = "SPINIFEX_UI_REGION"
	ServerNameEnv    = "SPINIFEX_UI_SERVER_NAME"
	ProxyCACertEnv   = "SPINIFEX_UI_PROXY_CA_CERT"
	PlatformCertsEnv = "SPINIFEX_UI_PLATFORM_CERTS"
)

// consoleIdentity is the dedicated serving identity a hosted console needs.
type consoleIdentity struct {
	Region        string
	ServerName    string
	ProxyCACert   string
	PlatformCerts string
	TLSCert       string
	TLSKey        string
}

// readIdentity reads the console-only inputs. It reads no shared node file.
func readIdentity(tlsCert, tlsKey string) (consoleIdentity, error) {
	id := consoleIdentity{
		Region:        strings.TrimSpace(os.Getenv(RegionEnv)),
		ServerName:    strings.ToLower(strings.TrimSpace(os.Getenv(ServerNameEnv))),
		ProxyCACert:   strings.TrimSpace(os.Getenv(ProxyCACertEnv)),
		PlatformCerts: strings.TrimSpace(os.Getenv(PlatformCertsEnv)),
		TLSCert:       tlsCert,
		TLSKey:        tlsKey,
	}
	for env, v := range map[string]string{RegionEnv: id.Region, ServerNameEnv: id.ServerName,
		ProxyCACertEnv: id.ProxyCACert, PlatformCertsEnv: id.PlatformCerts} {
		if v == "" {
			return id, fmt.Errorf("%s is required", env)
		}
	}
	if tlsCert == "" || tlsKey == "" {
		return id, errors.New("the console TLS certificate and key must be named explicitly")
	}
	return id, nil
}

// check refuses an identity that is not the console's own: a key file that
// is not private to this user, a leaf the deployment CA does not verify for
// the server name, a server name that is not the origin host, or a key that
// the CA or a platform endpoint certificate also uses.
func (id consoleIdentity) check(origin string, now time.Time) error {
	if err := processCustody(); err != nil {
		return err
	}
	if err := keyFileCustody(id.TLSKey); err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair(id.TLSCert, id.TLSKey)
	if err != nil {
		return errors.New("the console TLS certificate and key do not load as one pair")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return errors.New("the console TLS certificate does not parse")
	}
	if originHost(origin) != id.ServerName {
		return fmt.Errorf("%s must be the console origin host", ServerNameEnv)
	}
	cas, err := readRootCerts(id.ProxyCACert, "the deployment CA")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	for _, ca := range cas {
		roots.AddCert(ca)
	}
	inter := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		if c, err := x509.ParseCertificate(der); err == nil {
			inter.AddCert(c)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: id.ServerName, Roots: roots, Intermediates: inter,
		CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return fmt.Errorf("the deployment CA does not verify the console certificate for %s", id.ServerName)
	}
	platform, err := readRootCerts(id.PlatformCerts, "the platform certificates")
	if err != nil {
		return err
	}
	for _, c := range platform {
		if _, err := c.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
			return errors.New("a platform certificate is not issued by the deployment CA")
		}
	}
	for _, c := range append(cas, platform...) {
		if bytes.Equal(c.RawSubjectPublicKeyInfo, leaf.RawSubjectPublicKeyInfo) {
			return errors.New("the console key is a platform key; a hosted console needs its own key")
		}
	}
	return nil
}

func originHost(origin string) string {
	host := strings.TrimPrefix(origin, "https://")
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	return strings.ToLower(host)
}

// The dedicated console account and group. A stock install runs the same
// account in the shared platform group, which a hosted console refuses.
const (
	consoleAccount = "spinifex-ui"
	consoleGroup   = "spinifex-ui"
	platformGroup  = "spinifex"
)

type processIDs struct {
	uid, euid, gid, egid int
	groups               []int
}

// Test seams for the running process and the account database.
var (
	currentProcess = func() (processIDs, error) {
		groups, err := os.Getgroups()
		return processIDs{os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid(), groups}, err
	}
	lookupUID = func(name string) (int, error) {
		u, err := user.Lookup(name)
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(u.Uid)
	}
	lookupGID = func(name string) (int, error) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(g.Gid)
	}
)

// processCustody requires the process to run as the dedicated console
// account and group, with no other supplementary group.
func processCustody() error {
	p, err := currentProcess()
	if err != nil {
		return errors.New("the console process identity cannot be read")
	}
	uid, uerr := lookupUID(consoleAccount)
	gid, gerr := lookupGID(consoleGroup)
	if uerr != nil || gerr != nil || uid == 0 || gid == 0 {
		return fmt.Errorf("the %s account and group must exist and must not be root", consoleAccount)
	}
	if shared, err := lookupGID(platformGroup); err == nil && shared == gid {
		return fmt.Errorf("group %s must not share a GID with group %s", consoleGroup, platformGroup)
	}
	if p.uid != uid || p.euid != uid || p.gid != gid || p.egid != gid {
		return fmt.Errorf("a hosted console must run as user %s and group %s", consoleAccount, consoleGroup)
	}
	for _, g := range p.groups {
		if g != gid {
			return fmt.Errorf("a hosted console must have no supplementary group other than %s", consoleGroup)
		}
	}
	return nil
}

// keyFileCustody accepts only one regular file, not a link, with mode 0600
// and owned by this process's user.
func keyFileCustody(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("the console TLS key cannot be inspected")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 {
		return errors.New("the console TLS key must be one regular file that is not a link")
	}
	if info.Mode().Perm() != 0o600 || int(st.Uid) != os.Geteuid() {
		return errors.New("the console TLS key must be mode 0600 and owned by the console user")
	}
	return nil
}

// readRootCerts reads the certificates of a regular file that the profile
// owner owns and that no other user can write. It needs at least one.
func readRootCerts(path, what string) ([]*x509.Certificate, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read", what)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read", what)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Uid != profileOwner || info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s must be a regular file that only its operator owner can write", what)
	}
	data := make([]byte, 0, info.Size())
	buf := bytes.NewBuffer(data)
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, fmt.Errorf("%s cannot be read", what)
	}
	var certs []*x509.Certificate
	for block, rest := pem.Decode(buf.Bytes()); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%s must hold only certificates", what)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s holds a certificate that does not parse", what)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("%s holds no certificate", what)
	}
	return certs, nil
}
