package key

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/md5" //nolint:gosec // G501: MD5 is the digest EC2 puts on the wire, not a security choice
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the digest EC2 puts on the wire, not a security choice
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/tagmirror"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	awstags "github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"golang.org/x/crypto/ssh"
)

// Ensure KeyServiceImpl implements KeyService.
var _ KeyService = (*KeyServiceImpl)(nil)

// KeyServiceImpl handles key pair operations with in-process key generation and
// S3 storage.
type KeyServiceImpl struct {
	config     *config.Config
	store      objectstore.ObjectStore
	bucketName string

	// Optional: injected after construction. Nil leaves the central tag store
	// untouched by create, import and delete.
	centralTags CentralTagStore

	// rsaKeyBits sizes the RSA keys CreateKeyPair generates. Zero takes
	// defaultRSAKeyBits, which is what production runs; only tests set it.
	rsaKeyBits int
}

// defaultRSAKeyBits is the size of the RSA key pairs AWS CreateKeyPair returns.
const defaultRSAKeyBits = 2048

// CentralTagStore keeps the central tag index in step with key-pair records, so
// DescribeTags sees creation tags. Implemented by domains/ec2/tags.TagsServiceImpl.
type CentralTagStore interface {
	PutResourceTags(ctx context.Context, accountID, resourceID string, tags map[string]string) error
	DeleteAllTags(ctx context.Context, accountID, resourceID string) error
}

// SetCentralTagStore injects the central tag store that create and import
// project their tags into and delete clears.
func (s *KeyServiceImpl) SetCentralTagStore(st CentralTagStore) {
	s.centralTags = st
}

// projectRecordTags writes creation tags into the central tag store. A failure
// is logged, not returned: the key pair already exists.
func (s *KeyServiceImpl) projectRecordTags(ctx context.Context, accountID, keyPairID string, tags map[string]string) {
	if s.centralTags == nil || len(tags) == 0 {
		return
	}
	if err := s.centralTags.PutResourceTags(ctx, accountID, keyPairID, tags); err != nil {
		slog.ErrorContext(ctx, "central tag store write failed", "keyPairId", keyPairID, "err", err)
	}
}

// clearRecordTags drops a deleted key pair's central tags. Call it only once the
// delete has succeeded; a failure is logged, since the key pair is already gone.
func (s *KeyServiceImpl) clearRecordTags(ctx context.Context, accountID, keyPairID string) {
	if s.centralTags == nil {
		return
	}
	if err := s.centralTags.DeleteAllTags(ctx, accountID, keyPairID); err != nil {
		slog.ErrorContext(ctx, "central tag store clear failed", "keyPairId", keyPairID, "err", err)
	}
}

// NewKeyServiceImpl creates a new daemon-side key service.
func NewKeyServiceImpl(cfg *config.Config) *KeyServiceImpl {
	store := objectstore.NewS3ObjectStoreFromConfig(
		cfg.Predastore.Host,
		cfg.Predastore.Region,
		cfg.Predastore.AccessKey,
		cfg.Predastore.SecretKey,
	)

	return &KeyServiceImpl{
		config:     cfg,
		store:      store,
		bucketName: cfg.Predastore.Bucket,
	}
}

// NewKeyServiceImplWithStore creates a key service with a custom object store (for testing).
func NewKeyServiceImplWithStore(store objectstore.ObjectStore, bucketName string) *KeyServiceImpl {
	return &KeyServiceImpl{
		store:      store,
		bucketName: bucketName,
	}
}

// CreateKeyPair generates a new SSH key pair, storing the public half and
// returning the private half to the caller once.
func (s *KeyServiceImpl) CreateKeyPair(ctx context.Context, input *ec2.CreateKeyPairInput, accountID string) (*ec2.CreateKeyPairOutput, error) {
	if input == nil || input.KeyName == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	keyName := *input.KeyName
	slog.InfoContext(ctx, "Creating key pair", "keyName", keyName)

	// Validate key name contains only allowed characters
	if err := ValidateKeyPairName(keyName); err != nil {
		slog.ErrorContext(ctx, "Invalid key pair name", "keyName", keyName, "err", err)
		return nil, errors.New(awserrors.ErrorInvalidKeyPairFormat)
	}

	// Check if key already exists in S3
	keyPath := fmt.Sprintf("keys/%s/%s", accountID, keyName)
	if err := s.checkKeyPairNameFree(ctx, keyPath, keyName); err != nil {
		return nil, err
	}

	// Determine key type (default: ed25519, optional: rsa). This deviates from
	// AWS, which defaults to rsa. Only rsa can wrap a Windows administrator
	// password, so a Windows launch has to ask for it explicitly.
	keyType := "ed25519"
	if input.KeyType != nil {
		switch *input.KeyType {
		case "rsa":
			keyType = "rsa"
		case "ed25519":
			keyType = "ed25519"
		default:
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"1 validation error detected: Value '%s' at 'keyType' failed to satisfy constraint: Member must satisfy enum value set: [rsa, ed25519]", *input.KeyType)
		}
	}

	// A declared divergence: AWS returns a PuTTY key for ppk, Spinifex refuses
	// it rather than silently returning a PEM the caller did not ask for.
	if input.KeyFormat != nil {
		switch *input.KeyFormat {
		case ec2.KeyFormatPem:
		case ec2.KeyFormatPpk:
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"The ppk key format is not supported; use pem.")
		default:
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
				"1 validation error detected: Value '%s' at 'keyFormat' failed to satisfy constraint: Member must satisfy enum value set: [pem, ppk]", *input.KeyFormat)
		}
	}

	// Generate the key in process; the private half never reaches local disk.
	privateKeyData, publicKey, err := generateKeyPair(keyType, s.rsaBits())
	if err != nil {
		slog.ErrorContext(ctx, "Failed to generate key pair", "keyName", keyName, "keyType", keyType, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// The key line plus a trailing newline, the form the store serves to guests
	// as their authorized_keys.
	publicKeyData := ssh.MarshalAuthorizedKey(publicKey)

	// Fingerprint the key we just generated; the digest algorithm follows the
	// key algorithm, so it is derived from the key rather than keyType.
	fingerprint, err := createdKeyFingerprint(privateKeyData, publicKey)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to fingerprint generated key pair", "keyName", keyName, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// From here keyType describes the key that exists rather than the one that
	// was asked for, so that the type stored alongside the fingerprint is read
	// off the same key the fingerprint was taken from. The import path types its
	// keys the same way. createdKeyFingerprint has already rejected every
	// algorithm this can refuse, so the error is unreachable and stated only so
	// an unsupported key can never be stored under a type EC2 cannot report.
	keyType, err = keyPairType(publicKey)
	if err != nil {
		slog.ErrorContext(ctx, "Generated key has an unsupported algorithm", "algorithm", publicKey.Type(), "keyName", keyName, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Upload public key to S3
	_, err = s.store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(keyPath),
		Body:   bytes.NewReader(publicKeyData),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to upload public key to S3", "err", err, "path", keyPath)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Build response (similar to AWS EC2)
	keyPairID := awsidentifiers.GenerateResourceID("key")
	tagMap := awstags.Extract(input.TagSpecifications, "key-pair")
	tags := awstags.MapToEC2(tagMap)
	// AWS ends RSA material at its END line, while OpenSSH-format Ed25519
	// material keeps the trailing newline.
	keyMaterial := string(privateKeyData)
	if keyType == "rsa" {
		keyMaterial = strings.TrimSuffix(keyMaterial, "\n")
	}
	output := &ec2.CreateKeyPairOutput{
		KeyFingerprint: aws.String(fingerprint),
		KeyMaterial:    aws.String(keyMaterial),
		KeyName:        aws.String(keyName),
		KeyPairId:      aws.String(keyPairID),
		Tags:           tags,
	}

	// Store metadata file (everything but the private key) for keyPairId lookups
	err = s.storeKeyPairMetadata(ctx, accountID, keyPairID, &keyPairMetadata{
		KeyFingerprint: aws.String(fingerprint),
		KeyName:        aws.String(keyName),
		KeyPairId:      aws.String(keyPairID),
		KeyType:        keyType,
		Tags:           tags,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to store key pair metadata", "err", err, "keyPairId", keyPairID)
		// Try to cleanup the public key we just uploaded
		if _, err := s.store.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    aws.String(keyPath),
		}); err != nil {
			slog.ErrorContext(ctx, "Failed to cleanup public key", "err", err, "key", keyPath)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	s.projectRecordTags(ctx, accountID, keyPairID, tagMap)

	slog.InfoContext(ctx, "Key pair created successfully", "keyName", keyName, "fingerprint", fingerprint, "keyPairId", keyPairID)

	return output, nil
}

// rsaBits returns the RSA key size CreateKeyPair generates.
func (s *KeyServiceImpl) rsaBits() int {
	if s.rsaKeyBits > 0 {
		return s.rsaKeyBits
	}
	return defaultRSAKeyBits
}

// generateKeyPair generates a key pair of the given EC2 key type, returning the
// private key in the PEM container AWS hands back for that type alongside the
// public half. rsaBits sizes an RSA key and is ignored for ED25519.
func generateKeyPair(keyType string, rsaBits int) ([]byte, ssh.PublicKey, error) {
	var block *pem.Block
	var cryptoPub crypto.PublicKey

	switch keyType {
	case "ed25519":
		// ED25519 has no PEM representation, so it stays in OpenSSH format.
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, fmt.Errorf("generate ed25519 key: %w", err)
		}
		if block, err = ssh.MarshalPrivateKey(priv, ""); err != nil {
			return nil, nil, fmt.Errorf("marshal ed25519 private key: %w", err)
		}
		cryptoPub = pub

	case "rsa":
		// RSA in PKCS#1 PEM, as AWS returns it. OpenSSH reads that format for SSH
		// either way, but GetPasswordData's --priv-launch-key cannot read the
		// OpenSSH container at all.
		priv, err := rsa.GenerateKey(rand.Reader, rsaBits)
		if err != nil {
			return nil, nil, fmt.Errorf("generate rsa key: %w", err)
		}
		block = &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)}
		cryptoPub = &priv.PublicKey

	default:
		// The caller has already rejected every other type, so this only guards a
		// future type being generated under a container AWS does not use.
		return nil, nil, fmt.Errorf("unsupported key type %q", keyType)
	}

	publicKey, err := ssh.NewPublicKey(cryptoPub)
	if err != nil {
		return nil, nil, fmt.Errorf("wrap generated public key: %w", err)
	}
	return pem.EncodeToMemory(block), publicKey, nil
}

// importedKeyFingerprint fingerprints a key supplied to ImportKeyPair: the MD5
// of the DER SubjectPublicKeyInfo for RSA, and the SHA-256 of the SSH wire blob
// for ED25519, both matching AWS.
func importedKeyFingerprint(publicKey ssh.PublicKey) (string, error) {
	switch publicKey.Type() {
	case ssh.KeyAlgoED25519:
		return ed25519Fingerprint(publicKey), nil

	case ssh.KeyAlgoRSA:
		// AWS hashes the DER SubjectPublicKeyInfo, not the RFC 4253 wire blob
		// that ssh.FingerprintLegacyMD5 uses, so unwrap to the crypto key and
		// re-encode.
		cryptoKey, ok := publicKey.(ssh.CryptoPublicKey)
		if !ok {
			return "", fmt.Errorf("key algorithm %q exposes no crypto public key", publicKey.Type())
		}
		der, err := x509.MarshalPKIXPublicKey(cryptoKey.CryptoPublicKey())
		if err != nil {
			return "", fmt.Errorf("marshal public key: %w", err)
		}

		sum := md5.Sum(der) //nolint:gosec // G401: MD5 is the digest EC2 puts on the wire, not a security choice
		return colonHex(sum[:]), nil

	default:
		// keyPairType rejects these first, so this is unreachable in the import
		// path. It is stated rather than left to x509, which happily marshals an
		// ECDSA key and would hand back a digest AWS has no counterpart for.
		return "", fmt.Errorf("unsupported key algorithm %q", publicKey.Type())
	}
}

// createdKeyFingerprint fingerprints a key EC2 generated itself. For RSA that is
// the SHA-1 of the DER PKCS#8 private key, a 20-byte digest over material the
// caller receives once and the store never keeps. ED25519 hashes the public key,
// exactly as the import path does.
func createdKeyFingerprint(privateKeyPEM []byte, publicKey ssh.PublicKey) (string, error) {
	switch publicKey.Type() {
	// Matched ahead of the PKCS#8 path deliberately: ParseRawPrivateKey hands
	// back *ed25519.PrivateKey, a pointer type MarshalPKCS8PrivateKey rejects,
	// so an ED25519 key reaching that path would fail at runtime.
	case ssh.KeyAlgoED25519:
		return ed25519Fingerprint(publicKey), nil

	case ssh.KeyAlgoRSA:
		rawKey, err := ssh.ParseRawPrivateKey(privateKeyPEM)
		if err != nil {
			return "", fmt.Errorf("parse generated private key: %w", err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(rawKey)
		if err != nil {
			return "", fmt.Errorf("marshal private key: %w", err)
		}

		sum := sha1.Sum(der) //nolint:gosec // G401: SHA-1 is the digest EC2 puts on the wire, not a security choice
		return colonHex(sum[:]), nil

	default:
		return "", fmt.Errorf("unsupported key algorithm %q", publicKey.Type())
	}
}

// ed25519Fingerprint renders the SHA-256 of the SSH wire blob as EC2 spells it:
// bare padded base64, without the "SHA256:" prefix OpenSSH prepends and with the
// padding OpenSSH omits.
func ed25519Fingerprint(publicKey ssh.PublicKey) string {
	sum := sha256.Sum256(publicKey.Marshal())
	return base64.StdEncoding.EncodeToString(sum[:])
}

// colonHex renders digest bytes the way EC2 spells a fingerprint: lowercase hex
// byte pairs joined by colons.
func colonHex(digest []byte) string {
	encoded := hex.EncodeToString(digest)
	pairs := make([]string, 0, len(digest))
	for i := 0; i < len(encoded); i += 2 {
		pairs = append(pairs, encoded[i:i+2])
	}
	return strings.Join(pairs, ":")
}

// keyPairType maps an SSH public key algorithm to the EC2 key type string. EC2
// key pairs are RSA or ED25519 only, so every other algorithm -- ECDSA
// included -- is rejected rather than stored under a type the API has no
// way to report back.
func keyPairType(publicKey ssh.PublicKey) (string, error) {
	switch publicKey.Type() {
	case ssh.KeyAlgoED25519:
		return "ed25519", nil
	case ssh.KeyAlgoRSA:
		return "rsa", nil
	default:
		return "", fmt.Errorf("unsupported key algorithm %q", publicKey.Type())
	}
}

// storeKeyPairMetadata stores key pair metadata (without private key) to S3 for keyPairId lookups.
func (s *KeyServiceImpl) storeKeyPairMetadata(ctx context.Context, accountID, keyPairID string, metadata *keyPairMetadata) error {
	// Store metadata with keyPairId as filename for efficient lookup when keyPairId is provided
	metadataPath := fmt.Sprintf("keys/%s/%s.json", accountID, keyPairID)

	// Marshal metadata to JSON
	jsonData, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	// Upload metadata to S3
	_, err = s.store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(metadataPath),
		Body:   bytes.NewReader(jsonData),
	})
	if err != nil {
		return fmt.Errorf("failed to upload metadata: %w", err)
	}

	return nil
}

// errDuplicateKeyPair is AWS's error for a name already in use, on create and
// import alike.
// checkKeyPairNameFree answers Duplicate when the key exists and ServerInternal
// when the store cannot say, so a failed read never lets a write replace a key.
func (s *KeyServiceImpl) checkKeyPairNameFree(ctx context.Context, keyPath, keyName string) error {
	result, err := s.store.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(keyPath),
	})
	if err == nil {
		if cerr := result.Body.Close(); cerr != nil {
			slog.DebugContext(ctx, "Failed to close key body", "keyName", keyName, "err", cerr)
		}
		slog.ErrorContext(ctx, "Key pair already exists", "keyName", keyName)
		return errDuplicateKeyPair()
	}
	if objectstore.IsNoSuchKeyError(err) {
		return nil
	}
	slog.ErrorContext(ctx, "Failed to check for an existing key pair", "keyName", keyName, "err", err)
	return errors.New(awserrors.ErrorServerInternal)
}

func errDuplicateKeyPair() error {
	return awserrors.Errorf(awserrors.ErrorInvalidKeyPairDuplicate, "The keypair already exists")
}

// errInvalidKeyFormat is AWS's error for import material it cannot use.
func errInvalidKeyFormat() error {
	return awserrors.Errorf(awserrors.ErrorInvalidKeyFormat, "Key is not in valid OpenSSH public key format")
}

// getKeyNameFromKeyPairId retrieves the key name by directly reading the metadata file for a given keyPairId.
func (s *KeyServiceImpl) getKeyNameFromKeyPairId(ctx context.Context, accountID, keyPairID string) (string, error) {
	metadataPath := fmt.Sprintf("keys/%s/%s.json", accountID, keyPairID)

	// Get metadata from S3
	result, err := s.store.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(metadataPath),
	})
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return "", errors.New(awserrors.ErrorInvalidKeyPairNotFound)
		}
		slog.Error("Failed to get key pair metadata", "keyPairId", keyPairID, "err", err)
		return "", fmt.Errorf("failed to get metadata: %w", err)
	}
	defer result.Body.Close()

	// Read and parse metadata
	body, err := io.ReadAll(result.Body)
	if err != nil {
		slog.Error("Failed to read metadata body", "err", err)
		return "", fmt.Errorf("failed to read metadata: %w", err)
	}

	metadata, err := decodeKeyPairMetadata(body)
	if err != nil {
		slog.Error("Failed to unmarshal metadata", "err", err)
		return "", fmt.Errorf("failed to unmarshal metadata: %w", err)
	}

	if metadata.KeyName == nil {
		slog.Error("Metadata missing KeyName field", "keyPairId", keyPairID)
		return "", fmt.Errorf("invalid metadata: missing KeyName")
	}

	return *metadata.KeyName, nil
}

// findKeyPairIdFromKeyName finds the keyPairId by searching metadata files for a given keyName.
func (s *KeyServiceImpl) findKeyPairIdFromKeyName(ctx context.Context, accountID, keyName string) (string, error) {
	prefix := fmt.Sprintf("keys/%s/", accountID)

	// List all objects with the keys prefix
	objects, _, err := objectstore.ListAll(ctx, s.store, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucketName),
		Prefix: aws.String(prefix),
	})
	if err != nil {
		slog.Error("Failed to list S3 objects", "prefix", prefix, "err", err)
		return "", fmt.Errorf("failed to list objects: %w", err)
	}

	// An unreadable record may be this name's key pair, so it makes absence
	// unproven, but it cannot hide a match found elsewhere in the listing.
	var unreadable error
	for _, obj := range objects {
		if obj == nil || obj.Key == nil {
			continue
		}

		// Only check .json files (metadata files)
		if !strings.HasSuffix(*obj.Key, ".json") {
			continue
		}

		// Get the metadata file
		// TODO: Have a more elegant solution, temporary until we have a proper key/value DB
		getResult, err := s.store.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    obj.Key,
		})
		if err != nil {
			if objectstore.IsNoSuchKeyError(err) {
				continue
			}
			slog.ErrorContext(ctx, "Failed to get metadata file", "key", *obj.Key, "err", err)
			if unreadable == nil {
				unreadable = fmt.Errorf("read metadata %s: %w", *obj.Key, err)
			}
			continue
		}

		body, err := io.ReadAll(getResult.Body)
		if err := getResult.Body.Close(); err != nil {
			slog.Debug("Failed to close metadata body", "key", *obj.Key, "err", err)
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to read metadata body", "key", *obj.Key, "err", err)
			if unreadable == nil {
				unreadable = fmt.Errorf("read metadata %s: %w", *obj.Key, err)
			}
			continue
		}

		metadata, err := decodeKeyPairMetadata(body)
		if err != nil {
			slog.ErrorContext(ctx, "Undecodable key-pair metadata", "key", *obj.Key, "err", err)
			if unreadable == nil {
				unreadable = fmt.Errorf("decode metadata %s: %w", *obj.Key, err)
			}
			continue
		}

		// Check if this metadata matches the keyName
		if metadata.KeyName != nil && *metadata.KeyName == keyName {
			if metadata.KeyPairId != nil {
				return *metadata.KeyPairId, nil
			}
		}
	}
	if unreadable != nil {
		return "", unreadable
	}

	// Key pair not found
	return "", errors.New(awserrors.ErrorInvalidKeyPairNotFound)
}

// ValidateKeyPairExists checks if a key pair with the given name exists.
// Returns nil if the key pair exists, or an error with ErrorInvalidKeyPairNotFound if not.
// The stored material is addressed by name, so this reads it directly rather
// than listing the account's keys and scanning for a match. A listing is served
// from one replica's view and can lag a write that has already been
// acknowledged, which reports a key created moments earlier as absent.
func (s *KeyServiceImpl) ValidateKeyPairExists(ctx context.Context, accountID, keyName string) error {
	// A name no key pair can have is absent, and reading it would let ".."
	// segments address objects outside the caller's keys.
	if ValidateKeyPairName(keyName) != nil {
		return errors.New(awserrors.ErrorInvalidKeyPairNotFound)
	}
	keyPath := fmt.Sprintf("keys/%s/%s", accountID, keyName)
	if _, err := s.store.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(keyPath),
	}); err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return errors.New(awserrors.ErrorInvalidKeyPairNotFound)
		}
		// Not "absent": saying so would send the caller off to fix a key that is
		// there, and a launch would keep failing until the read recovered.
		slog.ErrorContext(ctx, "Failed to read key pair for validation", "keyName", keyName, "err", err)
		return fmt.Errorf("validate key pair %s: %w", keyPath, err)
	}
	return nil
}

// GetPublicKeyMaterial returns the stored OpenSSH public key line, trimmed to a single
// line. NoSuchKey maps to ErrorInvalidKeyPairNotFound; other errors are returned as-is.
func (s *KeyServiceImpl) GetPublicKeyMaterial(accountID, keyName string) (string, error) {
	// A name no key pair can have is absent, and reading it would let ".."
	// segments address objects outside the caller's keys.
	if ValidateKeyPairName(keyName) != nil {
		return "", errors.New(awserrors.ErrorInvalidKeyPairNotFound)
	}
	keyPath := fmt.Sprintf("keys/%s/%s", accountID, keyName)
	result, err := s.store.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(keyPath),
	})
	if err != nil {
		if objectstore.IsNoSuchKeyError(err) {
			return "", errors.New(awserrors.ErrorInvalidKeyPairNotFound)
		}
		slog.Error("Failed to get public key material", "keyName", keyName, "err", err)
		return "", fmt.Errorf("get public key %s: %w", keyPath, err)
	}
	defer result.Body.Close()

	body, err := io.ReadAll(result.Body)
	if err != nil {
		slog.Error("Failed to read public key material", "keyName", keyName, "err", err)
		return "", fmt.Errorf("read public key %s: %w", keyPath, err)
	}

	material := strings.TrimSpace(string(body))
	if material == "" {
		// An empty stored object is corruption, not "no key": surface a backend
		// error (→ 500) rather than claim definitive absence (→ 404 keyless boot).
		slog.Error("Empty public key material", "keyName", keyName, "path", keyPath)
		return "", fmt.Errorf("empty public key material at %s", keyPath)
	}
	return material, nil
}

// describedPublicKey returns the stored key as AWS reports it: one OpenSSH
// line whose comment is the key pair's name, whatever comment was imported.
func (s *KeyServiceImpl) describedPublicKey(accountID, keyName string) (string, error) {
	material, err := s.GetPublicKeyMaterial(accountID, keyName)
	if err != nil {
		return "", err
	}
	publicKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(material))
	if err != nil {
		return "", fmt.Errorf("parse public key %s: %w", keyName, err)
	}
	return fmt.Sprintf("%s %s\n", bytes.TrimSpace(ssh.MarshalAuthorizedKey(publicKey)), keyName), nil
}

// DeleteKeyPair removes a key pair: its public key, metadata and tag-index entry.
func (s *KeyServiceImpl) DeleteKeyPair(ctx context.Context, input *ec2.DeleteKeyPairInput, accountID string) (*ec2.DeleteKeyPairOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	var keyName string
	var keyPairID string
	var err error

	// Determine keyName and keyPairId from input
	if input.KeyPairId != nil && *input.KeyPairId != "" {
		// KeyPairId provided - validate and look up keyName from metadata
		keyPairID = *input.KeyPairId

		// Validate keyPairId format (strip "key-" prefix before validation)
		keyPairIDStripped := strings.TrimPrefix(keyPairID, "key-")
		if err := ValidateKeyPairName(keyPairIDStripped); err != nil {
			slog.ErrorContext(ctx, "Invalid key pair ID format", "keyPairId", keyPairID, "err", err)
			return nil, errors.New(awserrors.ErrorInvalidKeyPairFormat)
		}

		keyName, err = s.getKeyNameFromKeyPairId(ctx, accountID, keyPairID)
		if err != nil {
			// AWS DeleteKeyPair is idempotent — return success for non-existent keys
			if err.Error() == awserrors.ErrorInvalidKeyPairNotFound {
				slog.DebugContext(ctx, "DeleteKeyPair: key pair not found, returning success (idempotent)", "keyPairId", keyPairID)
				return &ec2.DeleteKeyPairOutput{Return: aws.Bool(true)}, nil
			}
			slog.ErrorContext(ctx, "Failed to get keyName from keyPairId", "keyPairId", keyPairID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	} else if input.KeyName != nil && *input.KeyName != "" {
		// KeyName provided - validate and find the keyPairId
		keyName = *input.KeyName

		// Validate keyName format
		if err := ValidateKeyPairName(keyName); err != nil {
			slog.ErrorContext(ctx, "Invalid key pair name format", "keyName", keyName, "err", err)
			return nil, errors.New(awserrors.ErrorInvalidKeyPairFormat)
		}

		keyPairID, err = s.findKeyPairIdFromKeyName(ctx, accountID, keyName)
		if err != nil {
			// AWS DeleteKeyPair is idempotent. A public key left with no metadata
			// is this name's key, so it goes too and the name becomes reusable.
			if err.Error() == awserrors.ErrorInvalidKeyPairNotFound {
				if rmErr := s.deleteObject(ctx, publicKeyPath(accountID, keyName)); rmErr != nil {
					slog.ErrorContext(ctx, "DeleteKeyPair: failed to remove leftover public key", "keyName", keyName, "err", rmErr)
					return nil, errors.New(awserrors.ErrorServerInternal)
				}
				slog.DebugContext(ctx, "DeleteKeyPair: key pair not found, returning success (idempotent)", "keyName", keyName)
				return &ec2.DeleteKeyPairOutput{Return: aws.Bool(true)}, nil
			}
			slog.ErrorContext(ctx, "Failed to find keyPairId from keyName", "keyName", keyName, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	} else {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	slog.InfoContext(ctx, "Deleting key pair", "keyName", keyName, "keyPairId", keyPairID)
	if err := s.deleteKeyPairRecords(ctx, accountID, keyName, keyPairID); err != nil {
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	slog.InfoContext(ctx, "Key pair deleted successfully", "keyName", keyName, "keyPairId", keyPairID)

	// AWS names the key only when one was actually deleted.
	return &ec2.DeleteKeyPairOutput{Return: aws.Bool(true), KeyPairId: aws.String(keyPairID)}, nil
}

// deleteKeyPairRecords removes the public key, then the metadata, then the
// tag-index entry. Metadata goes last: while it exists the key pair is still
// described and found by name or ID, so a retried delete finishes the job.
func (s *KeyServiceImpl) deleteKeyPairRecords(ctx context.Context, accountID, keyName, keyPairID string) error {
	if err := s.deleteObject(ctx, publicKeyPath(accountID, keyName)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete public key", "keyName", keyName, "keyPairId", keyPairID, "err", err)
		return fmt.Errorf("delete public key: %w", err)
	}
	if err := s.deleteObject(ctx, metadataPath(accountID, keyPairID)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete key pair metadata", "keyPairId", keyPairID, "err", err)
		return fmt.Errorf("delete metadata: %w", err)
	}
	s.clearRecordTags(ctx, accountID, keyPairID)
	return nil
}

// deleteObject deletes one object; an absent object is already deleted.
func (s *KeyServiceImpl) deleteObject(ctx context.Context, key string) error {
	_, err := s.store.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(key),
	})
	if err != nil && !objectstore.IsNoSuchKeyError(err) {
		return err
	}
	return nil
}

func publicKeyPath(accountID, keyName string) string {
	return fmt.Sprintf("keys/%s/%s", accountID, keyName)
}

func metadataPath(accountID, keyPairID string) string {
	return fmt.Sprintf("keys/%s/%s.json", accountID, keyPairID)
}

// DescribeKeyPairs lists available key pairs by reading metadata files from S3
// describeKeyPairsValidFilters defines the set of filter names accepted by DescribeKeyPairs.
var describeKeyPairsValidFilters = map[string]bool{
	"key-pair-id": true,
	"key-name":    true,
	"fingerprint": true,
}

func (s *KeyServiceImpl) DescribeKeyPairs(ctx context.Context, input *ec2.DescribeKeyPairsInput, accountID string) (*ec2.DescribeKeyPairsOutput, error) {
	if input == nil {
		input = &ec2.DescribeKeyPairsInput{}
	}

	slog.InfoContext(ctx, "Describing key pairs", "filters", input.Filters)

	parsedFilters, err := awsfilters.ParseFilters(input.Filters, describeKeyPairsValidFilters)
	if err != nil {
		slog.WarnContext(ctx, "DescribeKeyPairs: invalid filter", "err", err)
		return nil, err
	}

	prefix := fmt.Sprintf("keys/%s/", accountID)

	// List all objects with the keys prefix
	objects, _, err := objectstore.ListAll(ctx, s.store, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucketName),
		Prefix: aws.String(prefix),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to list S3 objects", "prefix", prefix, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Extract key-pair-id filter values for early S3 skip. The metadata
	// filename is keys/<account>/<keyPairID>.json, so we can match the ID
	// from the path before fetching the object.
	var keyPairIDFilterValues []string
	if parsedFilters != nil {
		keyPairIDFilterValues = parsedFilters["key-pair-id"]
	}

	var keyPairs []*ec2.KeyPairInfo
	// A skipped record may be a named key pair, so it makes NotFound unproven.
	skippedUnreadable := false

	// Check each .json metadata file
	for _, obj := range objects {
		if obj == nil || obj.Key == nil {
			continue
		}

		// Only check .json files (metadata files)
		if !strings.HasSuffix(*obj.Key, ".json") {
			continue
		}

		// Early skip: if key-pair-id filter is set, derive the ID from the
		// S3 object path (keys/<account>/<keyPairID>.json) before fetching.
		if len(keyPairIDFilterValues) > 0 {
			objKey := *obj.Key
			kpID := strings.TrimSuffix(strings.TrimPrefix(objKey, prefix), ".json")
			if !awsfilters.MatchesAny(keyPairIDFilterValues, kpID) {
				continue
			}
		}

		// Get the metadata file
		getResult, err := s.store.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    obj.Key,
		})
		if err != nil {
			if objectstore.IsNoSuchKeyError(err) {
				continue
			}
			slog.WarnContext(ctx, "DescribeKeyPairs: skipping metadata the store cannot read", "key", *obj.Key, "err", err)
			skippedUnreadable = true
			continue
		}

		body, err := io.ReadAll(getResult.Body)
		if err := getResult.Body.Close(); err != nil {
			slog.DebugContext(ctx, "Failed to close metadata body", "key", *obj.Key, "err", err)
		}
		if err != nil {
			slog.WarnContext(ctx, "DescribeKeyPairs: skipping metadata whose body cannot be read", "key", *obj.Key, "err", err)
			skippedUnreadable = true
			continue
		}

		// The decoder's message is not logged: it can quote the stored bytes.
		metadata, err := decodeKeyPairMetadata(body)
		if err != nil {
			slog.WarnContext(ctx, "DescribeKeyPairs: skipping undecodable metadata", "key", *obj.Key)
			skippedUnreadable = true
			continue
		}

		// Filter by KeyName if specified
		if len(input.KeyNames) > 0 {
			if !slices.ContainsFunc(input.KeyNames, func(filterName *string) bool {
				return filterName != nil && metadata.KeyName != nil && *filterName == *metadata.KeyName
			}) {
				continue
			}
		}

		// Filter by KeyPairId if specified
		if len(input.KeyPairIds) > 0 {
			if !slices.ContainsFunc(input.KeyPairIds, func(filterID *string) bool {
				return filterID != nil && metadata.KeyPairId != nil && *filterID == *metadata.KeyPairId
			}) {
				continue
			}
		}

		// Build KeyPairInfo from metadata. Records predating the stored KeyType
		// were typed by the decoder, which also normalised the fingerprint they
		// were typed from; the object itself is left as it was found, so a list
		// does not turn into a write per key pair.
		keyPairInfo := &ec2.KeyPairInfo{
			KeyPairId:      metadata.KeyPairId,
			KeyFingerprint: metadata.KeyFingerprint,
			KeyName:        metadata.KeyName,
			KeyType:        aws.String(metadata.KeyType),
			Tags:           metadata.Tags,
		}

		// Use S3 object LastModified as CreateTime
		if obj.LastModified != nil {
			keyPairInfo.CreateTime = obj.LastModified
		}

		// Apply filters
		if len(parsedFilters) > 0 && !keyPairMatchesFilters(keyPairInfo, parsedFilters) {
			continue
		}

		if aws.BoolValue(input.IncludePublicKey) && metadata.KeyName != nil {
			publicKey, err := s.describedPublicKey(accountID, *metadata.KeyName)
			if err != nil {
				slog.ErrorContext(ctx, "DescribeKeyPairs: failed to read public key", "keyName", *metadata.KeyName, "err", err)
				return nil, errors.New(awserrors.ErrorServerInternal)
			}
			keyPairInfo.PublicKey = aws.String(publicKey)
		}

		keyPairs = append(keyPairs, keyPairInfo)
	}

	// Naming a specific key name/ID that doesn't exist is an error, unlike an
	// unfiltered list or a --filters query that simply matches nothing.
	if len(input.KeyNames) > 0 || len(input.KeyPairIds) > 0 {
		foundNames := make(map[string]bool, len(keyPairs))
		foundIDs := make(map[string]bool, len(keyPairs))
		for _, kp := range keyPairs {
			if kp.KeyName != nil {
				foundNames[*kp.KeyName] = true
			}
			if kp.KeyPairId != nil {
				foundIDs[*kp.KeyPairId] = true
			}
		}
		missing := slices.ContainsFunc(input.KeyNames, func(n *string) bool { return n != nil && !foundNames[*n] }) ||
			slices.ContainsFunc(input.KeyPairIds, func(id *string) bool { return id != nil && !foundIDs[*id] })
		if missing && skippedUnreadable {
			slog.ErrorContext(ctx, "DescribeKeyPairs: a requested key pair may be an unreadable record")
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		for _, name := range input.KeyNames {
			if name != nil && !foundNames[*name] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidKeyPairNotFound, "The key pair '%s' does not exist", *name)
			}
		}
		for _, id := range input.KeyPairIds {
			if id != nil && !foundIDs[*id] {
				return nil, awserrors.Errorf(awserrors.ErrorInvalidKeyPairNotFound, "The keyPairId '%s' does not exist", *id)
			}
		}
	}

	slog.InfoContext(ctx, "DescribeKeyPairs completed", "count", len(keyPairs))

	return &ec2.DescribeKeyPairsOutput{
		KeyPairs: keyPairs,
	}, nil
}

// keyPairMatchesFilters checks whether a KeyPairInfo satisfies all parsed awsfilters.
func keyPairMatchesFilters(kp *ec2.KeyPairInfo, filters map[string][]string) bool {
	for name, values := range filters {
		if strings.HasPrefix(name, "tag:") {
			continue
		}

		var field string
		switch name {
		case "key-pair-id":
			if kp.KeyPairId != nil {
				field = *kp.KeyPairId
			}
		case "key-name":
			if kp.KeyName != nil {
				field = *kp.KeyName
			}
		case "fingerprint":
			if kp.KeyFingerprint != nil {
				field = *kp.KeyFingerprint
			}
		default:
			return false
		}

		if !awsfilters.MatchesAny(values, field) {
			return false
		}
	}

	// Check tag:Key filters
	tags := awsfilters.EC2TagsToMap(kp.Tags)
	return awsfilters.MatchesTags(filters, tags)
}

// ImportKeyPair imports an existing public key.
func (s *KeyServiceImpl) ImportKeyPair(ctx context.Context, input *ec2.ImportKeyPairInput, accountID string) (*ec2.ImportKeyPairOutput, error) {
	if input == nil || input.KeyName == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	if len(input.PublicKeyMaterial) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	keyName := *input.KeyName
	slog.InfoContext(ctx, "Importing key pair", "keyName", keyName)

	// Validate key name contains only allowed characters
	if err := ValidateKeyPairName(keyName); err != nil {
		slog.ErrorContext(ctx, "Invalid key pair name", "keyName", keyName, "err", err)
		return nil, errors.New(awserrors.ErrorInvalidKeyPairFormat)
	}

	// Check if key already exists in S3
	keyPath := fmt.Sprintf("keys/%s/%s", accountID, keyName)
	if err := s.checkKeyPairNameFree(ctx, keyPath, keyName); err != nil {
		return nil, err
	}

	// The material is stored verbatim and later served to instances as their
	// authorized_keys, so it must hold exactly the one key the returned
	// fingerprint describes. ParseAuthorizedKey skips leading comment and junk
	// lines and stops at the first key, so a multi-line blob would otherwise be
	// stored -- and trusted by the guest -- in full while only its first key was
	// validated. Requiring a single line is how that rule is enforced; RFC 4716
	// material is multi-line and would need normalising to an OpenSSH line
	// before it reached here.
	//
	// This binds new imports only. Records written before the check exists are
	// never revalidated, so material already in the object store may still be
	// multi-line or option-prefixed and is still served to guests as-is.
	publicKeyData := bytes.TrimSpace(input.PublicKeyMaterial)
	if bytes.ContainsAny(publicKeyData, "\r\n") {
		slog.ErrorContext(ctx, "Public key material is not a single key", "keyName", keyName)
		return nil, errInvalidKeyFormat()
	}

	// Parse the authorized-key line ("ssh-rsa AAAAB... comment"), which also
	// validates the base64 body against the algorithm's wire encoding.
	publicKey, _, options, _, err := ssh.ParseAuthorizedKey(publicKeyData)
	if err != nil {
		slog.ErrorContext(ctx, "Invalid public key format", "keyName", keyName, "err", err)
		return nil, errInvalidKeyFormat()
	}

	// An option prefix ("command=...", "from=...") is not covered by the
	// fingerprint, yet sshd would apply it to every login on every instance
	// launched with this key pair. Refuse to import access the API cannot report.
	if len(options) > 0 {
		slog.ErrorContext(ctx, "Public key material carries authorized_keys options", "keyName", keyName, "options", options)
		return nil, errInvalidKeyFormat()
	}

	keyType, err := keyPairType(publicKey)
	if err != nil {
		slog.ErrorContext(ctx, "Unsupported key type", "algorithm", publicKey.Type(), "keyName", keyName, "err", err)
		return nil, errInvalidKeyFormat()
	}

	fingerprint, err := importedKeyFingerprint(publicKey)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to fingerprint imported key", "keyName", keyName, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Upload public key to S3
	_, err = s.store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(keyPath),
		Body:   bytes.NewReader(publicKeyData),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to upload public key to S3", "err", err, "path", keyPath)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	// Generate key pair ID
	keyPairID := awsidentifiers.GenerateResourceID("key")

	// Build response output
	tagMap := awstags.Extract(input.TagSpecifications, "key-pair")
	tags := awstags.MapToEC2(tagMap)
	output := &ec2.ImportKeyPairOutput{
		KeyFingerprint: aws.String(fingerprint),
		KeyName:        aws.String(keyName),
		KeyPairId:      aws.String(keyPairID),
		Tags:           tags,
	}

	// Store metadata file (without public key material)
	err = s.storeKeyPairMetadata(ctx, accountID, keyPairID, &keyPairMetadata{
		KeyFingerprint: aws.String(fingerprint),
		KeyName:        aws.String(keyName),
		KeyPairId:      aws.String(keyPairID),
		KeyType:        keyType,
		Tags:           tags,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to store key pair metadata", "err", err, "keyPairId", keyPairID)
		// Try to cleanup the public key we just uploaded
		if _, err := s.store.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    aws.String(keyPath),
		}); err != nil {
			slog.ErrorContext(ctx, "Failed to cleanup public key", "err", err, "key", keyPath)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	s.projectRecordTags(ctx, accountID, keyPairID, tagMap)

	slog.InfoContext(ctx, "Key pair imported successfully", "keyName", keyName, "fingerprint", fingerprint, "keyPairId", keyPairID, "keyType", keyType)

	return output, nil
}

// ApplyRecordTags mirrors CreateTags into the owning key-pair metadata so
// DescribeKeyPairs observes tags added after create. Non-key ids and key pairs
// absent from the caller's account prefix are skipped.
func (s *KeyServiceImpl) ApplyRecordTags(input *ec2.CreateTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return s.mirrorKeyPairTags(context.Background(), input.Resources, accountID, tagmirror.MergeTagsMut(input))
}

// RemoveRecordTags mirrors DeleteTags into the owning key-pair metadata with
// AWS-faithful delete semantics.
func (s *KeyServiceImpl) RemoveRecordTags(input *ec2.DeleteTagsInput, accountID string) error {
	if input == nil {
		return nil
	}
	return s.mirrorKeyPairTags(context.Background(), input.Resources, accountID, tagmirror.RemoveTagsMut(input))
}

// mirrorKeyPairTags read-modify-writes the metadata Tags slice for each key-
// id, converting through a map to reuse the shared merge/remove semantics.
// Metadata is stored under the caller's account prefix, so a cross-account or
// absent key pair simply misses and no-ops.
func (s *KeyServiceImpl) mirrorKeyPairTags(ctx context.Context, resources []*string, accountID string, mut func(map[string]string)) error {
	for _, res := range resources {
		if res == nil || !strings.HasPrefix(*res, "key-") {
			continue
		}
		metadataPath := fmt.Sprintf("keys/%s/%s.json", accountID, *res)
		result, err := s.store.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    aws.String(metadataPath),
		})
		if err != nil {
			if objectstore.IsNoSuchKeyError(err) {
				continue
			}
			return fmt.Errorf("failed to get key pair metadata: %w", err)
		}
		body, err := io.ReadAll(result.Body)
		result.Body.Close()
		if err != nil {
			return fmt.Errorf("failed to read key pair metadata: %w", err)
		}
		// The whole record is rewritten, not just its Tags, so a legacy record is
		// persisted here in the form the decoder upgraded it to.
		metadata, err := decodeKeyPairMetadata(body)
		if err != nil {
			return fmt.Errorf("failed to unmarshal key pair metadata: %w", err)
		}
		tags := awsfilters.EC2TagsToMap(metadata.Tags)
		if tags == nil {
			tags = map[string]string{}
		}
		mut(tags)
		metadata.Tags = awstags.MapToEC2(tags)
		if err := s.storeKeyPairMetadata(ctx, accountID, *res, metadata); err != nil {
			return err
		}
	}
	return nil
}
