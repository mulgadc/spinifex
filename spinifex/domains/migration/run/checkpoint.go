package run

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// Bounds of the private apply objects and of what a worker returns.
const (
	// MaxStateBytes bounds the OpenTofu state of one checkpoint.
	MaxStateBytes = 32 << 20
	// MaxLockBytes bounds the provider lock file that a worker returns.
	MaxLockBytes = 64 << 10
	// maxIntentBytes bounds the encoded apply intent.
	maxIntentBytes = 1 << 20
	// maxAddressBytes bounds one resource address of an intent.
	maxAddressBytes = 512
	// maxHeaderText bounds the lineage and the version texts of a checkpoint.
	maxHeaderText = 64
)

// Intent states. An open intent may have effects that no checkpoint covers.
const (
	IntentOpen    = "open"
	IntentSettled = "settled"
)

// sealMagic starts every sealed private object.
const sealMagic = "SPXMIG1\x00"

// ApplyIntent is the planned change of one apply generation, stored before
// its apply command starts.
type ApplyIntent struct {
	AccountID   string `json:"accountId"`
	MigrationID string `json:"migrationId"`
	Gen         int64  `json:"gen"`
	Epoch       int64  `json:"epoch"`
	RunID       string `json:"runId"`
	// PlanDigest is the sha256 of the saved plan that the worker reported.
	PlanDigest string `json:"planDigest"`
	// BaseCheckpoint is the digest of the checkpoint that the plan read, or empty.
	BaseCheckpoint string   `json:"baseCheckpoint,omitempty"`
	Creates        []string `json:"creates,omitempty"`
	Imports        []string `json:"imports,omitempty"`
	Updates        []string `json:"updates,omitempty"`
}

// IntentPointer names the stored intent of a generation and its state.
type IntentPointer struct {
	Key    string `json:"key"`
	Digest string `json:"digest"`
	Gen    int64  `json:"gen"`
	Epoch  int64  `json:"epoch"`
	RunID  string `json:"runId"`
	State  string `json:"state"`
}

// QuiescentReceipt is the proof that a worker run stopped cleanly: every
// connection joined, the unit stopped, its cgroup empty and its keys revoked.
type QuiescentReceipt struct {
	RunID       string `json:"runId"`
	Node        string `json:"node"`
	Epoch       int64  `json:"epoch"`
	Gen         int64  `json:"gen"`
	ConnsJoined bool   `json:"connsJoined"`
	UnitStopped bool   `json:"unitStopped"`
	CgroupEmpty bool   `json:"cgroupEmpty"`
	Revoked     int    `json:"revoked"`
	// KeysDigest is the sha256 of the sorted revoked key IDs, never the IDs.
	KeysDigest string `json:"keysDigest"`
	StoppedAt  int64  `json:"stoppedAt"`
}

// CheckpointPointer names the stored state of a settled generation.
type CheckpointPointer struct {
	Key             string           `json:"key"`
	Digest          string           `json:"digest"`
	Size            int64            `json:"size"`
	Lineage         string           `json:"lineage"`
	Serial          int64            `json:"serial"`
	TofuVersion     string           `json:"tofuVersion"`
	ProviderVersion string           `json:"providerVersion,omitempty"`
	ProjectDigest   string           `json:"projectDigest"`
	LockDigest      string           `json:"lockDigest"`
	LedgerDigest    string           `json:"ledgerDigest"`
	Gen             int64            `json:"gen"`
	Epoch           int64            `json:"epoch"`
	Receipt         QuiescentReceipt `json:"receipt"`
}

func privatePrefix(accountID, migrationID, kind string, gen, epoch int64) string {
	return "migration/" + accountID + "/migrations/" + migrationID + "/private/" + kind + "/" +
		strconv.FormatInt(gen, 10) + "/" + strconv.FormatInt(epoch, 10) + "/"
}

func checkpointKey(accountID, migrationID string, gen, epoch int64, digest string) string {
	return privatePrefix(accountID, migrationID, "checkpoint", gen, epoch) + digest + ".state"
}

func intentKey(accountID, migrationID string, gen, epoch int64, digest string) string {
	return privatePrefix(accountID, migrationID, "intent", gen, epoch) + digest + ".json"
}

// privateKey is true for a checkpoint or intent key of the job, split at
// "/" after the account prefix.
func privateKey(accountID, id, key string, parts []string) bool {
	if len(parts) != 7 {
		return false
	}
	gen, gerr := strconv.ParseInt(parts[4], 10, 64)
	epoch, eerr := strconv.ParseInt(parts[5], 10, 64)
	if gerr != nil || eerr != nil || gen < 1 || epoch < 1 {
		return false
	}
	switch parts[3] {
	case "checkpoint":
		d, _ := strings.CutSuffix(parts[6], ".state")
		return validDigest(d) && checkpointKey(accountID, id, gen, epoch, d) == key
	case "intent":
		d, _ := strings.CutSuffix(parts[6], ".json")
		return validDigest(d) && intentKey(accountID, id, gen, epoch, d) == key
	}
	return false
}

// lowerHex is true for exactly n lowercase hexadecimal characters.
func lowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validDigest(s string) bool { return lowerHex(s, 64) }
func validRunID(s string) bool  { return lowerHex(s, 16) }

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// sealObject encrypts plain for key. The key is the additional data, so the
// bytes do not open under another key.
func sealObject(aead cipher.AEAD, key string, plain []byte) ([]byte, error) {
	if aead == nil {
		return nil, errors.New("no key seals the private migration objects")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(sealMagic), nonce...)
	return aead.Seal(out, nonce, plain, []byte(key)), nil
}

// openObject decrypts the bytes of key and checks their bound and digest.
func openObject(aead cipher.AEAD, key, digest string, limit int, raw []byte) ([]byte, error) {
	bad := func(why string) ([]byte, error) { return nil, fmt.Errorf("private object %s: %s", key, why) }
	if aead == nil {
		return bad("no key opens it")
	}
	rest, ok := bytes.CutPrefix(raw, []byte(sealMagic))
	if !ok || len(rest) < aead.NonceSize() {
		return bad("not a sealed object")
	}
	plain, err := aead.Open(nil, rest[:aead.NonceSize()], rest[aead.NonceSize():], []byte(key))
	switch {
	case err != nil:
		return bad("it does not open")
	case len(plain) > limit:
		return bad("it is over its bound")
	case digestOf(plain) != digest || !strings.Contains(key, "/"+digest+"."):
		return bad("its digest does not match")
	}
	return plain, nil
}

// SealLabel names the key of the private apply objects among the keys
// derived from the cluster master key.
const SealLabel = "spinifex-migration-private-v1"

// SealFromMasterKey makes the seal of the private apply objects. Each node
// derives the same key from the shared master key, so any node opens them.
func SealFromMasterKey(master []byte) (cipher.AEAD, error) {
	if len(master) != masterkey.MasterKeySize {
		return nil, fmt.Errorf("the master key must be %d bytes, not %d", masterkey.MasterKeySize, len(master))
	}
	key, err := hkdf.Key(sha256.New, master, nil, SealLabel, masterkey.MasterKeySize)
	if err != nil {
		return nil, fmt.Errorf("derive the seal key: %w", err)
	}
	return masterkey.NewAEAD(key)
}

// putPrivate seals and stores one private object and reads back its size.
func (s *Store) putPrivate(ctx context.Context, aead cipher.AEAD, key string, plain []byte) error {
	sealed, err := sealObject(aead, key, plain)
	if err != nil {
		return err
	}
	if err := s.putObject(ctx, key, sealed); err != nil {
		return err
	}
	head, err := s.Objects.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("read back %s: %w", key, err)
	}
	if aws.Int64Value(head.ContentLength) != int64(len(sealed)) {
		return fmt.Errorf("read back %s: the store holds %d bytes, not %d", key, aws.Int64Value(head.ContentLength), len(sealed))
	}
	return nil
}

// getPrivate reads and opens one private object.
func (s *Store) getPrivate(ctx context.Context, aead cipher.AEAD, key, digest string, limit int) ([]byte, error) {
	raw, err := s.getObject(ctx, key)
	if err != nil {
		return nil, err
	}
	return openObject(aead, key, digest, limit, raw)
}

// stateHeader is the part of the OpenTofu state that a checkpoint records.
type stateHeader struct {
	Lineage     string
	Serial      int64
	TofuVersion string
}

// readStateHeader checks the header of an OpenTofu state. The state is
// OpenTofu's format, so fields beside the header are not checked.
func readStateHeader(raw []byte) (stateHeader, error) {
	var h struct {
		Version          *int   `json:"version"`
		Lineage          string `json:"lineage"`
		Serial           *int64 `json:"serial"`
		TerraformVersion string `json:"terraform_version"`
	}
	if len(raw) == 0 || len(raw) > MaxStateBytes {
		return stateHeader{}, errors.New("the state is empty or over its bound")
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return stateHeader{}, errors.New("the state is not JSON")
	}
	switch {
	case h.Version == nil || *h.Version != 4:
		return stateHeader{}, errors.New("the state is not format version 4")
	case h.Lineage == "" || len(h.Lineage) > maxHeaderText:
		return stateHeader{}, errors.New("the state has no valid lineage")
	case h.Serial == nil || *h.Serial < 0:
		return stateHeader{}, errors.New("the state has no valid serial")
	case len(h.TerraformVersion) > maxHeaderText:
		return stateHeader{}, errors.New("the state version text is too long")
	}
	return stateHeader{Lineage: h.Lineage, Serial: *h.Serial, TofuVersion: h.TerraformVersion}, nil
}

// lockVersion is the first provider version of a lock file, or empty.
func lockVersion(lock []byte) string {
	for line := range strings.Lines(string(lock)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.TrimSpace(k) != "version" {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if len(v) <= maxHeaderText {
			return v
		}
		return ""
	}
	return ""
}

// projectDigest is the sha256 over the sorted names and body digests of files.
// The endpoints file differs on each node, so it is not part of the digest.
func projectDigest(files map[string][]byte) string {
	h := sha256.New()
	for _, n := range slices.Sorted(maps.Keys(files)) {
		if n == generate.EndpointsFile {
			continue
		}
		fmt.Fprintf(h, "%s\x00%s\n", n, digestOf(files[n]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ledgerDigest is the sha256 of the effect ledger of m. An empty list and
// no list give the same digest, as the record stores them the same way.
func ledgerDigest(m *Migration) (string, error) {
	raw, err := json.Marshal(struct {
		Applied []AppliedResource `json:"applied"`
		Started []string          `json:"started"`
	}{nonEmpty(m.Applied), nonEmpty(m.Started)})
	if err != nil {
		return "", err
	}
	return digestOf(raw), nil
}

func validAddresses(addrs []string) bool {
	for _, a := range addrs {
		if a == "" || len(a) > maxAddressBytes {
			return false
		}
	}
	return true
}

func (i *ApplyIntent) check() error {
	bad := fmt.Errorf("%w: apply intent of migration %s", ErrRecordShape, i.MigrationID)
	switch {
	case len(i.AccountID) != 12 || strings.Trim(i.AccountID, "0123456789") != "",
		len(i.MigrationID) > maxJobIDBytes || !validJobID("mig", i.MigrationID),
		i.Gen < 1, i.Epoch < 1, !validRunID(i.RunID), !validDigest(i.PlanDigest),
		i.BaseCheckpoint != "" && !validDigest(i.BaseCheckpoint),
		!validAddresses(i.Creates), !validAddresses(i.Imports), !validAddresses(i.Updates):
		return bad
	}
	return nil
}

// encodeIntent checks and encodes an intent within its bound.
func encodeIntent(i *ApplyIntent) ([]byte, error) {
	if err := i.check(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(i)
	if err != nil {
		return nil, fmt.Errorf("encode apply intent: %w", err)
	}
	if len(raw) > maxIntentBytes {
		return nil, fmt.Errorf("%w: apply intent of %d bytes", ErrRecordShape, len(raw))
	}
	return raw, nil
}

// decodeIntent reads an intent strictly.
func decodeIntent(raw []byte) (*ApplyIntent, error) {
	var i ApplyIntent
	if len(raw) > maxIntentBytes || strict(raw, &i) != nil {
		return nil, fmt.Errorf("%w: apply intent", ErrRecordShape)
	}
	if err := i.check(); err != nil {
		return nil, err
	}
	return &i, nil
}

func (p *IntentPointer) check(accountID, id string) bool {
	return validDigest(p.Digest) && p.Gen >= 1 && p.Epoch >= 1 && validRunID(p.RunID) &&
		(p.State == IntentOpen || p.State == IntentSettled) && p.Key == intentKey(accountID, id, p.Gen, p.Epoch, p.Digest)
}

func (r *QuiescentReceipt) check(gen, epoch int64) bool {
	return validRunID(r.RunID) && r.Node != "" && len(r.Node) <= maxHeaderText && r.Gen == gen && r.Epoch == epoch &&
		r.ConnsJoined && r.UnitStopped && r.CgroupEmpty && r.Revoked >= 0 && validDigest(r.KeysDigest) && r.StoppedAt > 0
}

func (p *CheckpointPointer) check(accountID, id string, claimEpoch int64) bool {
	return validDigest(p.Digest) && p.Gen >= 1 && p.Epoch >= 1 && p.Epoch <= claimEpoch &&
		p.Key == checkpointKey(accountID, id, p.Gen, p.Epoch, p.Digest) &&
		p.Size > 0 && p.Size <= MaxStateBytes && p.Lineage != "" && len(p.Lineage) <= maxHeaderText && p.Serial >= 0 &&
		len(p.TofuVersion) <= maxHeaderText && len(p.ProviderVersion) <= maxHeaderText &&
		validDigest(p.ProjectDigest) && validDigest(p.LockDigest) && validDigest(p.LedgerDigest) &&
		p.Receipt.check(p.Gen, p.Epoch)
}

// checkPointers refuses a pointer that does not name its own key, or that
// is on a record with no role.
func (m *Migration) checkPointers(accountID, id string) error {
	if m.Intent == nil && m.Checkpoint == nil {
		return nil
	}
	bad := fmt.Errorf("%w: apply pointers of migration %s", ErrRecordShape, id)
	if m.Role == nil {
		return bad
	}
	if m.Intent != nil && !m.Intent.check(accountID, id) {
		return bad
	}
	if m.Checkpoint != nil && !m.Checkpoint.check(accountID, id, m.ClaimEpoch) {
		return bad
	}
	return nil
}

// nonEmpty is s, or nil when s is empty.
func nonEmpty[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}
