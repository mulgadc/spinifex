package connect

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	caKey      = "ca"
	caLifetime = 5 * 365 * 24 * time.Hour
	caKeyBits  = 2048
)

// CA is the migration certificate authority. Customer trust anchors trust
// only this CA, never the cluster CA, so it can sign nothing else in AWS.
type CA struct {
	ClusterID string
	Cert      *x509.Certificate
	CertPEM   string
	key       *rsa.PrivateKey
}

// Key returns the signing key for the issuer.
func (c *CA) Key() *rsa.PrivateKey { return c.key }

// String never prints the key.
func (c *CA) String() string { return "CA{redacted}" }

type storedCA struct {
	ClusterID string `json:"clusterId"`
	CertPEM   string `json:"certPem"`
	SealedKey string `json:"sealedKey"`
}

// ErrNoCA means no migration CA is stored yet.
var ErrNoCA = errors.New("migration CA: none is stored")

// LoadCA reads the CA from kv and never makes one, so a process that only
// signs with the CA cannot start a second authority.
func LoadCA(ctx context.Context, kv jetstream.KeyValue, masterKey []byte) (*CA, error) {
	seal, err := masterkey.New(masterKey)
	if err != nil {
		return nil, fmt.Errorf("migration CA: %w", err)
	}
	entry, err := kv.Get(ctx, caKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, ErrNoCA
	}
	if err != nil {
		return nil, fmt.Errorf("migration CA: read: %w", err)
	}
	return openCA(entry.Value(), seal)
}

// LoadOrCreateCA reads the CA from kv, or makes one if none is stored. The
// key is sealed with the master key. The first writer wins a race, and the
// other gateways read its CA.
func LoadOrCreateCA(ctx context.Context, kv jetstream.KeyValue, masterKey []byte, now time.Time) (*CA, error) {
	seal, err := masterkey.New(masterKey)
	if err != nil {
		return nil, fmt.Errorf("migration CA: %w", err)
	}
	entry, err := kv.Get(ctx, caKey)
	if err == nil {
		return openCA(entry.Value(), seal)
	}
	if !errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, fmt.Errorf("migration CA: read: %w", err)
	}

	stored, err := newCA(seal, now)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("migration CA: %w", err)
	}
	if _, err := kv.Create(ctx, caKey, raw); err != nil {
		if !errors.Is(err, jetstream.ErrKeyExists) {
			return nil, fmt.Errorf("migration CA: store: %w", err)
		}
		entry, err := kv.Get(ctx, caKey)
		if err != nil {
			return nil, fmt.Errorf("migration CA: read: %w", err)
		}
		raw = entry.Value()
	}
	return openCA(raw, seal)
}

func newCA(seal *masterkey.Key, now time.Time) (storedCA, error) {
	id := make([]byte, 5)
	if _, err := rand.Read(id); err != nil {
		return storedCA{}, fmt.Errorf("migration CA: cluster id: %w", err)
	}
	clusterID := hex.EncodeToString(id)
	key, err := rsa.GenerateKey(rand.Reader, caKeyBits)
	if err != nil {
		return storedCA{}, fmt.Errorf("migration CA: generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return storedCA{}, fmt.Errorf("migration CA: serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial.Add(serial, big.NewInt(1)),
		Subject:               pkix.Name{CommonName: "Spinifex migration CA " + clusterID, Organization: []string{"Spinifex"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return storedCA{}, fmt.Errorf("migration CA: sign: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return storedCA{}, fmt.Errorf("migration CA: marshal key: %w", err)
	}
	sealed, err := seal.EncryptBase64(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})))
	if err != nil {
		return storedCA{}, fmt.Errorf("migration CA: seal key: %w", err)
	}
	return storedCA{
		ClusterID: clusterID,
		CertPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		SealedKey: sealed,
	}, nil
}

func openCA(raw []byte, seal *masterkey.Key) (*CA, error) {
	var s storedCA
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("migration CA: decode: %w", err)
	}
	block, _ := pem.Decode([]byte(s.CertPEM))
	if block == nil {
		return nil, errors.New("migration CA: certificate PEM does not decode")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("migration CA: parse certificate: %w", err)
	}
	keyPEM, err := seal.DecryptBase64(s.SealedKey)
	if err != nil {
		return nil, fmt.Errorf("migration CA: the master key does not open the stored key: %w", err)
	}
	keyBlock, _ := pem.Decode([]byte(keyPEM))
	if keyBlock == nil {
		return nil, errors.New("migration CA: key PEM does not decode")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("migration CA: parse key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("migration CA: key is not RSA")
	}
	return &CA{ClusterID: s.ClusterID, Cert: cert, CertPEM: s.CertPEM, key: key}, nil
}
