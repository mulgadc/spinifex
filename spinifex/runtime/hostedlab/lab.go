//go:build hostedlab

// Package hostedlab holds the opt-in lab profile for the hosted console
// sign-in. This build reads one operator-owned profile, named by
// SPINIFEX_HOSTED_LAB_PROFILE, for one exact issuer and console origin.
package hostedlab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go/aws/arn"

	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/spinifexui"
)

// ProfileEnv names the profile path. When it is unset, the lab build behaves
// like the default build.
const ProfileEnv = "SPINIFEX_HOSTED_LAB_PROFILE"

const callbackPath = "/auth/oidc/callback"

// profileOwner is the required file owner; tests set their own user ID.
var profileOwner uint32

// Profile is the lab configuration for one issuer, client, origin, role and
// subject. IssuerAddress is the only address that the issuer host reaches.
type Profile struct {
	Issuer        string   `json:"issuer"`
	ClientID      string   `json:"client_id"`
	Origin        string   `json:"origin"`
	RedirectURI   string   `json:"redirect_uri"`
	RoleARN       string   `json:"role_arn"`
	Subject       string   `json:"subject"`
	Thumbprints   []string `json:"thumbprints"`
	IssuerAddress string   `json:"issuer_address"`
	// BrandingRole lets sessions of RoleARN call the console branding methods,
	// still subject to IAM. It is off unless the operator sets it.
	BrandingRole bool `json:"branding_role"`
	// BoundedNetworkHistory reads network-test history from the recent-test
	// index. Only a single gateway that writes the index may set it.
	BoundedNetworkHistory bool `json:"bounded_network_history"`
	// IdleLimit and MaxLifetime are Go durations. They default to 60 minutes
	// and 12 hours; the 12 hour federation cap and STS expiry still apply.
	IdleLimit   string `json:"idle_limit"`
	MaxLifetime string `json:"max_lifetime"`
	// SessionStore keeps the console sessions in a sealed KV entry. The
	// console needs it and is the only reader of its files.
	SessionStore *StoreProfile `json:"session_store"`

	host        string
	idle, maxLife time.Duration
	port uint16
	addr netip.AddrPort
}

// Load reads and checks the profile. It returns nil when ProfileEnv is unset.
func Load() (*Profile, error) {
	path := os.Getenv(ProfileEnv)
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("hosted lab profile: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("hosted lab profile: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || !ok || st.Uid != profileOwner {
		return nil, errors.New("hosted lab profile must be a regular file that only its operator owner can write")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("hosted lab profile: %w", err)
	}
	return parse(raw)
}

func parse(raw []byte) (*Profile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("hosted lab profile: %w", err)
	}
	if dec.More() {
		return nil, errors.New("hosted lab profile: trailing data")
	}
	if err := p.check(); err != nil {
		return nil, fmt.Errorf("hosted lab profile: %w", err)
	}
	return &p, nil
}

func (p *Profile) check() error {
	if p.ClientID == "" || p.RoleARN == "" || p.Subject == "" {
		return errors.New("client_id, role_arn and subject are required")
	}
	issuer, err := plainHTTPS(p.Issuer, true)
	if err != nil {
		return fmt.Errorf("issuer: %w", err)
	}
	if _, err := netip.ParseAddr(issuer.Hostname()); err == nil {
		return errors.New("issuer must use a host name")
	}
	origin, err := plainHTTPS(p.Origin, false)
	if err != nil {
		return fmt.Errorf("origin: %w", err)
	}
	if p.RedirectURI != origin.String()+callbackPath {
		return fmt.Errorf("redirect_uri must be the origin followed by %s", callbackPath)
	}
	p.host = oidcdiscovery.NormalizeHost(issuer.Hostname())
	port, err := strconv.ParseUint(portOr443(issuer), 10, 16)
	if err != nil {
		return errors.New("issuer port is not valid")
	}
	p.port = uint16(port)
	p.addr, err = netip.ParseAddrPort(p.IssuerAddress)
	if err != nil {
		return errors.New("issuer_address must be an IP address and port")
	}
	a := p.addr.Addr().Unmap()
	if a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.IsLinkLocalUnicast() {
		return errors.New("issuer_address is not a usable unicast address")
	}
	if p.idle, err = duration(p.IdleLimit, defaultIdle); err != nil {
		return fmt.Errorf("idle_limit: %w", err)
	}
	if p.maxLife, err = duration(p.MaxLifetime, defaultMaxLifetime); err != nil {
		return fmt.Errorf("max_lifetime: %w", err)
	}
	if p.idle > p.maxLife {
		return errors.New("idle_limit must not be above max_lifetime")
	}
	if p.SessionStore != nil {
		if err := p.SessionStore.check(); err != nil {
			return fmt.Errorf("session_store: %w", err)
		}
	}
	return nil
}

const (
	defaultIdle        = 60 * time.Minute
	defaultMaxLifetime = 12 * time.Hour
)

func duration(raw string, def time.Duration) (time.Duration, error) {
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, errors.New("must be a positive duration")
	}
	return d, nil
}

func plainHTTPS(raw string, pathAllowed bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("must be an https URL with no user, query or fragment")
	}
	if !pathAllowed && u.Path != "" {
		return nil, errors.New("must have no path")
	}
	return u, nil
}

func portOr443(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return "443"
}

// Route pins the exact issuer host name and port to IssuerAddress. Other
// hosts and IP literals keep the existing egress checks.
func (p *Profile) Route(cfg *oidcdiscovery.Config) {
	cfg.LabRoute = &oidcdiscovery.LabRoute{Host: p.host, Port: p.port, Dest: p.addr}
}

// Console returns the hosted sign-in for the profile, or nil when no profile
// is set. Its issuer requests use system TLS trust and the lab route, and its
// sessions use the sealed session store, which the profile must name. The
// console identity is checked before the store opens.
func Console(tlsCert, tlsKey string) (*spinifexui.HostedSignIn, error) {
	p, err := Load()
	if p == nil || err != nil {
		return nil, err
	}
	slog.Warn("hosted lab profile active for the console", "issuer_host", p.host)
	if p.SessionStore == nil {
		return nil, errors.New("hosted lab profile: the console needs a session_store")
	}
	id, err := readIdentity(tlsCert, tlsKey)
	if err == nil {
		err = id.check(p.Origin, time.Now())
	}
	if err != nil {
		return nil, fmt.Errorf("hosted lab console identity: %w", err)
	}
	hosted := p.signIn()
	hosted.Region, hosted.ProxyCACert = id.Region, id.ProxyCACert
	if hosted.Store, err = p.SessionStore.open(); err != nil {
		return nil, fmt.Errorf("hosted lab session store: %w", err)
	}
	slog.Info("hosted lab session store connected", "bucket", p.SessionStore.Bucket, "current_key_id", p.SessionStore.SealingKeys.Current.ID)
	return hosted, nil
}

// signIn is the console configuration from the profile, without its store.
func (p *Profile) signIn() *spinifexui.HostedSignIn {
	var discovery oidcdiscovery.Config
	discovery.LabOnly = true
	p.Route(&discovery)
	return &spinifexui.HostedSignIn{
		Issuer: p.Issuer, ClientID: p.ClientID, RedirectURI: p.RedirectURI, RoleARN: p.RoleARN,
		Subject: p.Subject, Origin: p.Origin, Thumbprints: p.Thumbprints, Discovery: discovery,
		IssuerClient: oidcdiscovery.New(discovery).LabClient(),
		IdleLimit:    p.idle, MaxLifetime: p.maxLife,
	}
}

// BrandingRole returns the profile role when the profile opts it in to the
// console branding methods, else "". The role must be in the default account.
func BrandingRole() (string, error) {
	p, err := Load()
	if p == nil || err != nil || !p.BrandingRole {
		return "", err
	}
	role, err := arn.Parse(p.RoleARN)
	if err != nil || role.AccountID != awsidentifiers.DefaultAccountID() {
		return "", errors.New("hosted lab profile: the branding role must be in the default account")
	}
	slog.Warn("hosted lab profile role may call the console branding methods", "role", p.RoleARN)
	return p.RoleARN, nil
}

// BoundedNetworkHistory reports whether the profile selects the bounded
// network-test history read.
func BoundedNetworkHistory() (bool, error) {
	p, err := Load()
	if p == nil || err != nil || !p.BoundedNetworkHistory {
		return false, err
	}
	slog.Warn("hosted lab profile selects the bounded network-test history")
	return true, nil
}

// ExternalOIDC adds the lab route to the gateway issuer network when a
// profile is set.
func ExternalOIDC(cfg *oidcdiscovery.Config) error {
	p, err := Load()
	if p == nil || err != nil {
		return err
	}
	p.Route(cfg)
	slog.Warn("hosted lab profile active for the gateway issuer route", "issuer_host", p.host)
	return nil
}
