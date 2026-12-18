package ssm

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
)

// TypeSecureString is the parameter type whose value is stored encrypted.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html.
const TypeSecureString = "SecureString"

// defaultKeyID is the key a SecureString is encrypted under when PutParameter
// names none: the AWS managed key with the aws/ssm alias. Spinifex has no KMS,
// so every SecureString is sealed under the deployment master key and KeyID
// only records the name AWS would report: this alias form provisionally,
// until characterised against AWS.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html.
const defaultKeyID = "alias/aws/ssm"

// ErrValueUndecryptable is a SecureString value that does not open under the
// master key and the parameter's ARN: a different deployment key, or a value
// moved from another parameter's record.
var ErrValueUndecryptable = errors.New("parameter value cannot be decrypted")

// seal encrypts a SecureString's value in place. As Parameter Store passes
// the parameter's ARN to KMS as encryption context, the ARN is the AES-GCM
// additional data, so a value opens only for the parameter it was written
// for. The ciphertext is base64(nonce‖ciphertext‖tag), the format
// iam.EncryptSecret uses.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html#parameter-store-encryption-context.
func (s *Store) seal(account, region string, p *Parameter) error {
	if p.Type != TypeSecureString {
		return nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("generate nonce: %w", err)
	}
	sealed := s.aead.Seal(nonce, nonce, []byte(p.Value), encryptionContext(account, region, p.Name))
	p.Value = base64.StdEncoding.EncodeToString(sealed)
	return nil
}

// Decrypt returns p with its value in plaintext, as a read with
// WithDecryption returns it. A parameter that is not a SecureString is
// returned unchanged, as WithDecryption is ignored for String and StringList.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameter.html.
func (s *Store) Decrypt(account, region string, p Parameter) (Parameter, error) {
	if p.Type != TypeSecureString {
		return p, nil
	}
	data, err := base64.StdEncoding.DecodeString(p.Value)
	if err != nil || len(data) < s.aead.NonceSize() {
		return Parameter{}, ErrValueUndecryptable
	}
	nonce, sealed := data[:s.aead.NonceSize()], data[s.aead.NonceSize():]
	plain, err := s.aead.Open(nil, nonce, sealed, encryptionContext(account, region, p.Name))
	if err != nil {
		return Parameter{}, ErrValueUndecryptable
	}
	p.Value = string(plain)
	return p, nil
}

// encryptionContext is the parameter's ARN, which names a root parameter the
// same with and without its leading slash.
func encryptionContext(account, region, name string) []byte {
	return []byte(arn.FormatSSMParameter(region, account, name))
}
