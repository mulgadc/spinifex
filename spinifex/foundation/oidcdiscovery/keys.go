package oidcdiscovery

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
)

// RSA modulus and exponent bounds for an accepted signing key.
const (
	minRSABits          = 2048
	maxRSABits          = 8192
	maxRSAExponentBytes = 4
)

// rsaAlgs and ecCurves are the AWS-supported JWS algorithms per key type.
var rsaAlgs = []string{"RS256", "RS384", "RS512"}

var ecCurves = map[string]struct {
	curve elliptic.Curve
	alg   string
}{
	"P-256": {elliptic.P256(), "ES256"},
	"P-384": {elliptic.P384(), "ES384"},
	"P-521": {elliptic.P521(), "ES512"},
}

// Key is one usable signing key from a provider's key set.
type Key struct {
	KID string
	// Alg is the key's declared algorithm, empty when the set omits it.
	Alg    string
	Public crypto.PublicKey
}

type jsonWebKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// parseKeySet keeps the RSA and EC signing keys that parse and have a key ID.
// A set with no usable key is invalid metadata.
func parseKeySet(body []byte) ([]Key, error) {
	var set struct {
		Keys []jsonWebKey `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("%w: key set: %w", ErrInvalidMetadata, err)
	}
	var keys []Key
	for _, jwk := range set.Keys {
		if jwk.Kid == "" || (jwk.Use != "" && jwk.Use != "sig") {
			continue
		}
		pub, err := jwk.publicKey()
		if err != nil {
			continue
		}
		keys = append(keys, Key{KID: jwk.Kid, Alg: jwk.Alg, Public: pub})
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: key set has no usable signing key", ErrInvalidMetadata)
	}
	return keys, nil
}

func (k jsonWebKey) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		if k.Alg != "" && !slices.Contains(rsaAlgs, k.Alg) {
			return nil, fmt.Errorf("alg %q does not fit an RSA key", k.Alg)
		}
		return k.rsaKey()
	case "EC":
		curve, ok := ecCurves[k.Crv]
		if !ok {
			return nil, fmt.Errorf("unsupported crv %q", k.Crv)
		}
		if k.Alg != "" && k.Alg != curve.alg {
			return nil, fmt.Errorf("alg %q does not fit curve %s", k.Alg, k.Crv)
		}
		return k.ecKey(curve.curve)
	default:
		return nil, fmt.Errorf("unsupported kty %q", k.Kty)
	}
}

func (k jsonWebKey) rsaKey() (*rsa.PublicKey, error) {
	// Lengths are checked on the encoded form so an oversized value is not decoded.
	if len(k.N) > base64.RawURLEncoding.EncodedLen(maxRSABits/8) || len(k.E) > base64.RawURLEncoding.EncodedLen(maxRSAExponentBytes) {
		return nil, errors.New("RSA key value too large")
	}
	n, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, err
	}
	e, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, err
	}
	modulus := new(big.Int).SetBytes(n)
	exponent := new(big.Int).SetBytes(e)
	if modulus.BitLen() < minRSABits {
		return nil, fmt.Errorf("RSA modulus has %d bits", modulus.BitLen())
	}
	if !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 1<<31-1 || exponent.Bit(0) == 0 {
		return nil, fmt.Errorf("RSA exponent %s is not usable", exponent)
	}
	return &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}, nil
}

func (k jsonWebKey) ecKey(curve elliptic.Curve) (*ecdsa.PublicKey, error) {
	size := (curve.Params().BitSize + 7) / 8
	if len(k.X) != base64.RawURLEncoding.EncodedLen(size) || len(k.Y) != base64.RawURLEncoding.EncodedLen(size) {
		return nil, fmt.Errorf("EC coordinates must be %d bytes", size)
	}
	x, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, err
	}
	y, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, err
	}
	if len(x) != size || len(y) != size {
		return nil, fmt.Errorf("EC coordinates must be %d bytes", size)
	}
	point := make([]byte, 0, 1+2*size)
	point = append(point, 0x04)
	point = append(point, x...)
	point = append(point, y...)
	return ecdsa.ParseUncompressedPublicKey(curve, point)
}
