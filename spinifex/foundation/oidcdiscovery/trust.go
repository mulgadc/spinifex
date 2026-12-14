package oidcdiscovery

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // IAM OIDC thumbprints are SHA-1 by AWS definition.
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrUntrusted is returned when an endpoint's certificate chain passes
// neither the platform roots nor a registered thumbprint.
var ErrUntrusted = errors.New("oidcdiscovery: endpoint certificate is not trusted")

// Thumbprint returns the IAM thumbprint of cert: lowercase hex SHA-1 of its DER.
func Thumbprint(cert *x509.Certificate) string {
	sum := sha1.Sum(cert.Raw) //nolint:gosec // IAM OIDC thumbprints are SHA-1 by AWS definition.
	return hex.EncodeToString(sum[:])
}

// endpointVerifier checks one endpoint: platform roots first, then a
// registered thumbprint of the top intermediate CA the server presents.
type endpointVerifier struct {
	host        string
	roots       *x509.CertPool
	thumbprints []string
	now         func() time.Time
	result      EndpointTLS
}

// EndpointTLS records how one endpoint was trusted.
type EndpointTLS struct {
	// RootTrusted is true when the platform roots verified the chain.
	RootTrusted bool
	// TopIntermediateThumbprint is set only when RootTrusted is true and the
	// verified chain has an intermediate CA below its root.
	TopIntermediateThumbprint string
}

func (v *endpointVerifier) verify(cs tls.ConnectionState) error {
	certs := cs.PeerCertificates
	if len(certs) == 0 {
		return fmt.Errorf("%w: %s sent no certificate", ErrUntrusted, v.host)
	}
	leaf := certs[0]
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	opts := x509.VerifyOptions{
		DNSName:       v.host,
		Roots:         v.roots,
		Intermediates: intermediates,
		CurrentTime:   v.now(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	chains, rootErr := leaf.Verify(opts)
	if rootErr == nil {
		v.result = EndpointTLS{RootTrusted: true}
		if chain := chains[0]; len(chain) >= 3 {
			v.result.TopIntermediateThumbprint = Thumbprint(chain[len(chain)-2])
		}
		return nil
	}
	// Only a missing authority can use the pin; host, time or usage failures stop here.
	if _, unknown := errors.AsType[x509.UnknownAuthorityError](rootErr); !unknown {
		return fmt.Errorf("%w: %s: %w", ErrUntrusted, v.host, rootErr)
	}

	top := topIntermediate(certs)
	if top == nil {
		return fmt.Errorf("%w: %s: %w", ErrUntrusted, v.host, rootErr)
	}
	if !slices.Contains(v.thumbprints, Thumbprint(top)) {
		return fmt.Errorf("%w: %s: no registered thumbprint matches the top intermediate CA", ErrUntrusted, v.host)
	}
	anchor := x509.NewCertPool()
	anchor.AddCert(top)
	opts.Roots = anchor
	if _, err := leaf.Verify(opts); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUntrusted, v.host, err)
	}
	return nil
}

// topIntermediate follows issuer links from the leaf through the presented
// certificates and returns the highest CA that is not self-signed, or nil
// when the leaf has no presented issuer.
func topIntermediate(certs []*x509.Certificate) *x509.Certificate {
	var top *x509.Certificate
	cur := certs[0]
	for range certs {
		parent := presentedIssuer(cur, certs)
		if parent == nil || isSelfSigned(parent) {
			break
		}
		top, cur = parent, parent
	}
	return top
}

func presentedIssuer(child *x509.Certificate, certs []*x509.Certificate) *x509.Certificate {
	for _, c := range certs {
		if c == child || !c.IsCA || !bytes.Equal(c.RawSubject, child.RawIssuer) {
			continue
		}
		if child.CheckSignatureFrom(c) == nil {
			return c
		}
	}
	return nil
}

func isSelfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawSubject, c.RawIssuer) && c.CheckSignatureFrom(c) == nil
}

// normalizeThumbprints lowercases each thumbprint and drops malformed ones,
// which can never match a computed SHA-1.
func normalizeThumbprints(in []string) []string {
	out := make([]string, 0, len(in))
	for _, t := range in {
		t = strings.ToLower(t)
		if len(t) == hex.EncodedLen(sha1.Size) {
			if _, err := hex.DecodeString(t); err == nil {
				out = append(out, t)
			}
		}
	}
	return out
}
