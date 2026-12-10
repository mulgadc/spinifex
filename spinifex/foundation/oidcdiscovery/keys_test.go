package oidcdiscovery

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withField(jwk map[string]string, k, v string) map[string]string {
	out := maps.Clone(jwk)
	if v == "" {
		delete(out, k)
	} else {
		out[k] = v
	}
	return out
}

func ecJWKOn(t *testing.T, curve elliptic.Curve, crv, kid string) map[string]string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	require.NoError(t, err)
	raw, err := key.PublicKey.Bytes()
	require.NoError(t, err)
	size := (len(raw) - 1) / 2
	return map[string]string{
		"kty": "EC", "kid": kid, "crv": crv,
		"x": base64.RawURLEncoding.EncodeToString(raw[1 : 1+size]),
		"y": base64.RawURLEncoding.EncodeToString(raw[1+size:]),
	}
}

func keySet(t *testing.T, keys ...map[string]string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"keys": keys})
	require.NoError(t, err)
	return body
}

func TestParseKeySet_ExplicitAlgMustFitKey(t *testing.T) {
	rsaKey := withField(rsaJWK(t, "rsa"), "alg", "")
	p256 := ecJWKOn(t, elliptic.P256(), "P-256", "p256")
	p384 := ecJWKOn(t, elliptic.P384(), "P-384", "p384")
	p521 := ecJWKOn(t, elliptic.P521(), "P-521", "p521")

	incompatible := map[string]map[string]string{
		"RSA with ES256":   withField(rsaKey, "alg", "ES256"),
		"RSA with HS256":   withField(rsaKey, "alg", "HS256"),
		"RSA with none":    withField(rsaKey, "alg", "none"),
		"P-256 with ES384": withField(p256, "alg", "ES384"),
		"P-384 with ES256": withField(p384, "alg", "ES256"),
		"P-521 with RS256": withField(p521, "alg", "RS256"),
	}
	for name, jwk := range incompatible {
		t.Run(name, func(t *testing.T) {
			_, err := parseKeySet(keySet(t, jwk))
			require.ErrorIs(t, err, ErrInvalidMetadata)
		})
	}

	compatible := []map[string]string{
		rsaKey, withField(rsaKey, "alg", "RS384"), withField(rsaKey, "alg", "RS512"),
		p256, withField(p256, "alg", "ES256"),
		p384, withField(p384, "alg", "ES384"),
		p521, withField(p521, "alg", "ES512"),
	}
	for _, jwk := range compatible {
		keys, err := parseKeySet(keySet(t, jwk))
		require.NoError(t, err, "%s %s alg=%q", jwk["kty"], jwk["crv"], jwk["alg"])
		require.Len(t, keys, 1)
		assert.Equal(t, jwk["alg"], keys[0].Alg)
	}

	keys, err := parseKeySet(keySet(t, incompatible["RSA with ES256"], p256, incompatible["P-384 with ES256"]))
	require.NoError(t, err)
	require.Len(t, keys, 1, "only the compatible key is kept")
	assert.Equal(t, "p256", keys[0].KID)
}

func TestParseKeySet_SizeBounds(t *testing.T) {
	bigKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	base := rsaJWK(t, "rsa")

	oversized := new(big.Int).Lsh(big.NewInt(1), maxRSABits+8)
	oversized.Add(oversized, bigKey.N)
	cases := map[string]map[string]string{
		"modulus over the maximum": withField(base, "n", base64.RawURLEncoding.EncodeToString(oversized.Bytes())),
		"huge encoded modulus":     withField(base, "n", strings.Repeat("A", 1<<20)),
		"exponent over four bytes": withField(base, "e", base64.RawURLEncoding.EncodeToString([]byte{1, 0, 0, 0, 1})),
		"EC coordinate too long":   withField(ecJWKOn(t, elliptic.P256(), "P-256", "p"), "x", strings.Repeat("A", 44)),
		"EC coordinate too short":  withField(ecJWKOn(t, elliptic.P256(), "P-256", "p"), "y", "AAAA"),
	}
	for name, jwk := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseKeySet(keySet(t, jwk))
			require.ErrorIs(t, err, ErrInvalidMetadata)
		})
	}

	maxKey := withField(base, "n", base64.RawURLEncoding.EncodeToString(
		new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), maxRSABits), big.NewInt(1)).Bytes()))
	_, err = parseKeySet(keySet(t, maxKey))
	require.NoError(t, err, "a modulus at the maximum is accepted")
}
