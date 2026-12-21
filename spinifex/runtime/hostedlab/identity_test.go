//go:build hostedlab

package hostedlab

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const consoleHost = "console.lab.test"

// asConsole makes the test process the dedicated console account and group.
// The shared platform group has a different GID.
func asConsole(t *testing.T) (uid, gid int) {
	t.Helper()
	uid, gid = os.Getuid(), os.Getgid()
	setProcess(t, processIDs{uid, uid, gid, gid, []int{gid}})
	prevUID, prevGID := lookupUID, lookupGID
	lookupUID = func(name string) (int, error) {
		if name == consoleAccount {
			return uid, nil
		}
		return 0, errors.New("unknown user")
	}
	lookupGID = func(name string) (int, error) {
		switch name {
		case consoleGroup:
			return gid, nil
		case platformGroup:
			return gid + 1, nil
		}
		return 0, errors.New("unknown group")
	}
	t.Cleanup(func() { lookupUID, lookupGID = prevUID, prevGID })
	return uid, gid
}

func setProcess(t *testing.T, p processIDs) {
	t.Helper()
	prev := currentProcess
	currentProcess = func() (processIDs, error) { return p, nil }
	t.Cleanup(func() { currentProcess = prev })
}

type issued struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

// issue signs a certificate for key. A nil parent makes a self-signed CA.
func issue(t *testing.T, parent *issued, key *ecdsa.PrivateKey, dnsName string) issued {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: dnsName},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	signer, signerKey := tmpl, crypto.Signer(key)
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid = true, true
		tmpl.KeyUsage = x509.KeyUsageCertSign
	} else {
		tmpl.DNSNames = []string{dnsName}
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return issued{cert, key}
}

func writeCerts(t *testing.T, path string, mode os.FileMode, certs ...*x509.Certificate) {
	t.Helper()
	var data []byte
	for _, c := range certs {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	require.NoError(t, os.WriteFile(path, data, mode))
	require.NoError(t, os.Chmod(path, mode))
}

func writeKey(t *testing.T, path string, key *ecdsa.PrivateKey) {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600))
}

// identityFixture is the isolated layout: the console certificate, its key
// and the deployment CA in one console directory, and a separate inventory
// of the platform endpoint certificates.
type identityFixture struct {
	dir, cert, key, ca, inventory string
	caIssued, platform            issued
}

func newIdentityFixture(t *testing.T) identityFixture {
	t.Helper()
	ownedByTest(t)
	f := identityFixture{dir: t.TempDir()}
	f.cert, f.key = filepath.Join(f.dir, "console.pem"), filepath.Join(f.dir, "console.key")
	f.ca = filepath.Join(f.dir, "ca.pem")
	f.inventory = filepath.Join(t.TempDir(), "platform-certs.pem")
	f.caIssued = issue(t, nil, newKey(t), "deployment CA")
	f.platform = issue(t, &f.caIssued, newKey(t), "gateway.lab.test")
	writeCerts(t, f.ca, 0o644, f.caIssued.cert)
	writeCerts(t, f.inventory, 0o644, f.platform.cert)
	f.serve(t, newKey(t), consoleHost)
	t.Setenv(RegionEnv, "ap-southeast-2")
	t.Setenv(ServerNameEnv, consoleHost)
	t.Setenv(ProxyCACertEnv, f.ca)
	t.Setenv(PlatformCertsEnv, f.inventory)
	return f
}

// serve writes the console certificate and key for key and dnsName.
func (f identityFixture) serve(t *testing.T, key *ecdsa.PrivateKey, dnsName string) {
	t.Helper()
	writeCerts(t, f.cert, 0o644, issue(t, &f.caIssued, key, dnsName).cert)
	if err := os.Remove(f.key); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	writeKey(t, f.key, key)
}

func (f identityFixture) check(t *testing.T) error {
	t.Helper()
	id, err := readIdentity(f.cert, f.key)
	if err != nil {
		return err
	}
	return id.check("https://"+consoleHost, time.Now())
}

func TestIdentity_DedicatedKeyPasses(t *testing.T) {
	asConsole(t)
	f := newIdentityFixture(t)
	id, err := readIdentity(f.cert, f.key)
	require.NoError(t, err)
	require.NoError(t, id.check("https://"+consoleHost, time.Now()))
	assert.Equal(t, "ap-southeast-2", id.Region)
	assert.Equal(t, f.ca, id.ProxyCACert)
}

// A copied platform key is refused even though the CA sits in the console
// directory and no platform certificate is beside it.
func TestIdentity_RefusesASharedPlatformKey(t *testing.T) {
	asConsole(t)
	f := newIdentityFixture(t)
	f.serve(t, f.platform.key, consoleHost)
	entries, err := os.ReadDir(f.dir)
	require.NoError(t, err)
	assert.Len(t, entries, 3, "only the console certificate, key and CA")
	require.ErrorContains(t, f.check(t), "platform key")

	f.serve(t, f.caIssued.key, consoleHost)
	require.ErrorContains(t, f.check(t), "platform key", "the CA key is refused too")
}

func TestIdentity_RefusesUnsafeKeyFiles(t *testing.T) {
	asConsole(t)
	cases := map[string]func(t *testing.T, f identityFixture){
		"group readable": func(t *testing.T, f identityFixture) { require.NoError(t, os.Chmod(f.key, 0o640)) },
		"other readable": func(t *testing.T, f identityFixture) { require.NoError(t, os.Chmod(f.key, 0o604)) },
		"symlink": func(t *testing.T, f identityFixture) {
			target := filepath.Join(t.TempDir(), "real.key")
			require.NoError(t, os.Rename(f.key, target))
			require.NoError(t, os.Symlink(target, f.key))
		},
		"hardlink": func(t *testing.T, f identityFixture) {
			require.NoError(t, os.Link(f.key, filepath.Join(f.dir, "copy.key")))
		},
		"missing": func(t *testing.T, f identityFixture) { require.NoError(t, os.Remove(f.key)) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t)
			breakIt(t, f)
			require.ErrorContains(t, f.check(t), "console TLS key")
		})
	}
}

func TestIdentity_RefusesTheWrongNameOrIssuer(t *testing.T) {
	asConsole(t)
	t.Run("certificate for another name", func(t *testing.T) {
		f := newIdentityFixture(t)
		f.serve(t, newKey(t), "other.lab.test")
		require.ErrorContains(t, f.check(t), "does not verify")
	})
	t.Run("server name is not the origin", func(t *testing.T) {
		f := newIdentityFixture(t)
		f.serve(t, newKey(t), "other.lab.test")
		t.Setenv(ServerNameEnv, "other.lab.test")
		require.ErrorContains(t, f.check(t), "origin host")
	})
	t.Run("another CA", func(t *testing.T) {
		f := newIdentityFixture(t)
		writeCerts(t, f.ca, 0o644, issue(t, nil, newKey(t), "other CA").cert)
		require.ErrorContains(t, f.check(t), "does not verify")
	})
	t.Run("key does not match", func(t *testing.T) {
		f := newIdentityFixture(t)
		require.NoError(t, os.Remove(f.key))
		writeKey(t, f.key, newKey(t))
		require.ErrorContains(t, f.check(t), "one pair")
	})
}

func TestIdentity_RequiresEveryInput(t *testing.T) {
	asConsole(t)
	for _, env := range []string{RegionEnv, ServerNameEnv, ProxyCACertEnv, PlatformCertsEnv} {
		t.Run(env, func(t *testing.T) {
			f := newIdentityFixture(t)
			t.Setenv(env, " ")
			require.ErrorContains(t, f.check(t), env)
		})
	}
	f := newIdentityFixture(t)
	_, err := readIdentity("", f.key)
	require.ErrorContains(t, err, "named explicitly")
	_, err = readIdentity(f.cert, "")
	require.ErrorContains(t, err, "named explicitly")
}

func TestIdentity_RefusesBadInventories(t *testing.T) {
	asConsole(t)
	cases := map[string]func(t *testing.T, f identityFixture){
		"group writable": func(t *testing.T, f identityFixture) { require.NoError(t, os.Chmod(f.inventory, 0o664)) },
		"empty": func(t *testing.T, f identityFixture) { require.NoError(t, os.WriteFile(f.inventory, nil, 0o644)) },
		"private key": func(t *testing.T, f identityFixture) {
			require.NoError(t, os.WriteFile(f.inventory, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}}), 0o644))
		},
		"another issuer": func(t *testing.T, f identityFixture) {
			other := issue(t, nil, newKey(t), "other CA")
			writeCerts(t, f.inventory, 0o644, issue(t, &other, newKey(t), "gateway.lab.test").cert)
		},
		"directory": func(t *testing.T, f identityFixture) {
			require.NoError(t, os.Remove(f.inventory))
			require.NoError(t, os.Mkdir(f.inventory, 0o755))
		},
		"missing": func(t *testing.T, f identityFixture) { require.NoError(t, os.Remove(f.inventory)) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t)
			breakIt(t, f)
			require.ErrorContains(t, f.check(t), "platform certificate")
		})
	}
	t.Run("owned by another user", func(t *testing.T) {
		f := newIdentityFixture(t)
		profileOwner++
		require.ErrorContains(t, f.check(t), "only its operator owner can write")
	})
	t.Run("CA others can write", func(t *testing.T) {
		f := newIdentityFixture(t)
		require.NoError(t, os.Chmod(f.ca, 0o646))
		require.ErrorContains(t, f.check(t), "deployment CA")
	})
}

// The stock install runs spinifex-ui in the shared spinifex group. Files the
// process owns do not make it a hosted console.
func TestIdentity_RequiresTheDedicatedProcessIdentity(t *testing.T) {
	cases := map[string]func(uid, gid int) processIDs{
		"stock shared group":      func(uid, gid int) processIDs { return processIDs{uid, uid, gid + 1, gid + 1, []int{gid + 1}} },
		"shared supplementary":    func(uid, gid int) processIDs { return processIDs{uid, uid, gid, gid, []int{gid, gid + 1}} },
		"any other supplementary": func(uid, gid int) processIDs { return processIDs{uid, uid, gid, gid, []int{gid, 4}} },
		"root":                    func(_, gid int) processIDs { return processIDs{0, 0, gid, gid, []int{gid}} },
		"another account":         func(uid, gid int) processIDs { return processIDs{uid + 1, uid + 1, gid, gid, []int{gid}} },
		"effective group only":    func(uid, gid int) processIDs { return processIDs{uid, uid, gid + 1, gid, []int{gid}} },
	}
	for name, ids := range cases {
		t.Run(name, func(t *testing.T) {
			uid, gid := asConsole(t)
			f := newIdentityFixture(t)
			setProcess(t, ids(uid, gid))
			require.ErrorContains(t, f.check(t), "hosted console must")
		})
	}
	t.Run("console group is the platform group", func(t *testing.T) {
		_, gid := asConsole(t)
		f := newIdentityFixture(t)
		prev := lookupGID
		lookupGID = func(string) (int, error) { return gid, nil }
		t.Cleanup(func() { lookupGID = prev })
		require.ErrorContains(t, f.check(t), "must not share a GID")
	})
	t.Run("no console account", func(t *testing.T) {
		asConsole(t)
		f := newIdentityFixture(t)
		prev := lookupUID
		lookupUID = func(string) (int, error) { return 0, errors.New("unknown user") }
		t.Cleanup(func() { lookupUID = prev })
		require.ErrorContains(t, f.check(t), "must exist")
	})
}

// A refused identity stops the console before it opens the store files.
func TestConsole_RefusesASharedKeyBeforeTheStore(t *testing.T) {
	asConsole(t)
	f := newIdentityFixture(t)
	f.serve(t, f.platform.key, consoleHost)
	dir := t.TempDir()
	v := storeProfile(t, dir)
	require.NoError(t, os.Chmod(filepath.Join(dir, "password"), 0o000))
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	hosted, err := Console(f.cert, f.key)
	require.ErrorContains(t, err, "hosted lab console identity")
	require.ErrorContains(t, err, "platform key")
	assert.Nil(t, hosted)

	setProcess(t, processIDs{os.Getuid(), os.Getuid(), os.Getgid() + 1, os.Getgid() + 1, []int{os.Getgid() + 1}})
	f.serve(t, newKey(t), consoleHost)
	_, err = Console(f.cert, f.key)
	require.ErrorContains(t, err, "hosted console must", "the stock group is refused before the store")
}
