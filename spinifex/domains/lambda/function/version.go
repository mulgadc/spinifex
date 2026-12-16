package function

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// VersionFormat is the layout of a published version and of a version floor.
const VersionFormat = 1

// MaxVersionDescription is the longest version description, in characters.
const MaxVersionDescription = 256

// History bucket and key layout. The bucket is per account, separate from the
// function records, and holds archived versions and per-name version floors.
const (
	KVBucketHistoryPrefix  = "lambda-history-"
	KVBucketHistoryHistory = 1
	kvVersionKeyPrefix     = "version."
	kvFloorKeyPrefix       = "floor."
)

// KVHistoryBucket returns the per-account history bucket name.
func KVHistoryBucket(accountID string) string { return KVBucketHistoryPrefix + accountID }

// KVVersionKey returns the archive key of one published version.
func KVVersionKey(region, functionID string, version uint64) string {
	return kvVersionKeyPrefix + region + "." + functionID + "." + strconv.FormatUint(version, 10)
}

// KVFloorKey returns the key of a function name's version floor.
func KVFloorKey(region, name string) string { return kvFloorKeyPrefix + region + "." + name }

// Source is the configuration a published version keeps from $LATEST. The
// environment stays sealed for the function ID.
type Source struct {
	Role        string `json:"role"`
	Runtime     string `json:"runtime"`
	Handler     string `json:"handler"`
	Description string `json:"description,omitempty"`
	Timeout     int64  `json:"timeout"`
	MemorySize  int64  `json:"memorySize"`
	EnvCipher   string `json:"envCipher,omitempty"`
}

func sourceOf(rec Record) Source {
	return Source{Role: rec.Role, Runtime: rec.Runtime, Handler: rec.Handler, Description: rec.Description,
		Timeout: rec.Timeout, MemorySize: rec.MemorySize, EnvCipher: rec.EnvCipher}
}

// Version is one immutable published version of a function. RevisionID is
// its response revision; Description is the version description, and
// LastModified is that of the $LATEST record it was published from.
type Version struct {
	FormatVersion int       `json:"formatVersion"`
	AccountID     string    `json:"accountId"`
	Region        string    `json:"region"`
	FunctionName  string    `json:"functionName"`
	FunctionID    string    `json:"functionId"`
	Version       uint64    `json:"version"`
	RevisionID    string    `json:"revisionId"`
	Description   string    `json:"description,omitempty"`
	Source        Source    `json:"source"`
	Code          Code      `json:"code"`
	ImagePin      string    `json:"imagePin"`
	LastModified  time.Time `json:"lastModified"`
}

// belongsTo reports whether v is a complete version of rec's function ID.
func (v *Version) belongsTo(rec Record) bool {
	src := v.Source
	return v.FormatVersion == VersionFormat && v.Version > 0 && v.RevisionID != "" && !v.LastModified.IsZero() &&
		src.Role != "" && src.Runtime != "" && src.Handler != "" && src.Timeout > 0 && src.MemorySize > 0 &&
		v.AccountID == rec.AccountID && v.Region == rec.Region && v.FunctionName == rec.FunctionName &&
		v.FunctionID == rec.FunctionID && v.Code.State == CodeStored && idRE.MatchString(v.Code.RevisionID) &&
		digestRE.MatchString(v.Code.SHA256) && digestRE.MatchString(v.ImagePin)
}

// versionFloor is the highest version number a deleted function of this name
// published; a later function ID of the name publishes above it.
type versionFloor struct {
	FormatVersion int    `json:"formatVersion"`
	AccountID     string `json:"accountId"`
	Region        string `json:"region"`
	FunctionName  string `json:"functionName"`
	Floor         uint64 `json:"floor"`
}

// PublishVersionRequest publishes the function read at Revision. EnvEqual
// states that the record's environment at Revision equals the environment of
// its published version; the owner trusts it at that revision only.
type PublishVersionRequest struct {
	Region       string `json:"region"`
	FunctionName string `json:"functionName"`
	FunctionID   string `json:"functionId"`
	Revision     uint64 `json:"revision"`
	CodeSHA256   string `json:"codeSha256,omitempty"`
	Description  string `json:"description,omitempty"`
	EnvEqual     bool   `json:"envEqual,omitempty"`
}

// PublishVersionResponse returns the accepted version. Created is false when
// the request matched the newest version, which is returned unchanged.
type PublishVersionResponse struct {
	Version  Version `json:"version"`
	Revision uint64  `json:"revision"`
	Created  bool    `json:"created"`
}

// EnableVersions lets this owner publish versions pinned to imagePin. Only a
// caller that owns a disposable store and has checked the image may call it.
func (s *MetaService) EnableVersions(imagePin string) error {
	if !digestRE.MatchString(imagePin) {
		return errors.New("lambda: version image pin is invalid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imagePin = imagePin
	return nil
}

func (s *MetaService) versionPin() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.imagePin
}

func (s *MetaService) history(ctx context.Context, accountID string) (jetstream.KeyValue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kv, ok := s.histories[accountID]; ok {
		return kv, nil
	}
	name := KVHistoryBucket(accountID)
	kv, err := kvstore.GetOrCreateBucket(ctx, s.js, name, KVBucketHistoryHistory)
	if err != nil {
		return nil, fmt.Errorf("lambda: open history bucket %s: %w", name, err)
	}
	s.histories[accountID] = kv
	return kv, nil
}

func historyFault(format string, args ...any) error {
	return awserrors.Errorf(awserrors.ErrorServiceException, format, args...)
}

func newVersionRevision() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// PublishVersion accepts a new version of the function read at Revision by
// one compare-and-swap at that revision, after it archives the previous
// version. A request that matches the newest version returns it unchanged.
func (s *MetaService) PublishVersion(ctx context.Context, req *PublishVersionRequest, accountID string) (*PublishVersionResponse, error) {
	if !regionRE.MatchString(req.Region) {
		return nil, badRegion()
	}
	if !ValidName(req.FunctionName) || !idRE.MatchString(req.FunctionID) || accountID == "" || req.Revision == 0 ||
		(req.CodeSHA256 != "" && !digestRE.MatchString(req.CodeSHA256)) || utf8.RuneCountInString(req.Description) > MaxVersionDescription {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValueException, "publish request is incomplete")
	}
	pin := s.versionPin()
	if pin == "" {
		return nil, historyFault("function versions are not available")
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	rec, err := readServing(ctx, kv, req.Region, req.FunctionName, req.FunctionID, req.Revision)
	if err != nil {
		return nil, err
	}
	if !rec.identifies(accountID, req.Region, req.FunctionName) {
		return nil, historyFault("function record does not match its key")
	}
	if req.CodeSHA256 != "" && req.CodeSHA256 != rec.Code.SHA256 {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterValueException,
			"CodeSHA256 (%s) is different from current CodeSHA256 in $LATEST. Please try again with the CodeSHA256 in $LATEST.", req.CodeSHA256)
	}
	head := rec.Published
	if head != nil && head.ImagePin != pin {
		return nil, historyFault("function version image does not match the published versions")
	}
	if head != nil && unchanged(rec, head, req.EnvEqual) {
		return &PublishVersionResponse{Version: *head, Revision: req.Revision}, nil
	}
	hkv, err := s.history(ctx, accountID)
	if err != nil {
		return nil, err
	}
	next, start := uint64(0), rec.VersionStart
	if head != nil {
		if head.Version == math.MaxUint64 {
			return nil, historyFault("function version number is exhausted")
		}
		if err := archive(ctx, hkv, *head); err != nil {
			return nil, err
		}
		next = head.Version + 1
	} else {
		floor, _, err := s.floor(ctx, hkv, accountID, req.Region, req.FunctionName)
		if err != nil {
			return nil, err
		}
		if floor.Floor == math.MaxUint64 {
			return nil, historyFault("function version number is exhausted")
		}
		next, start = floor.Floor+1, floor.Floor+1
	}
	revisionID, err := newVersionRevision()
	if err != nil {
		return nil, err
	}
	v := Version{
		FormatVersion: VersionFormat, AccountID: accountID, Region: req.Region, FunctionName: rec.FunctionName,
		FunctionID: rec.FunctionID, Version: next, RevisionID: revisionID, Description: req.Description,
		Source: sourceOf(rec), Code: rec.Code, ImagePin: pin, LastModified: rec.LastModified,
	}
	accepted := rec
	accepted.FormatVersion, accepted.Published, accepted.VersionStart = FormatPublished, &v, start
	if !v.belongsTo(accepted) {
		return nil, historyFault("function version is incomplete")
	}
	data, err := json.Marshal(accepted)
	if err != nil {
		return nil, err
	}
	rev, err := kv.Update(ctx, KVFunctionKey(req.Region, req.FunctionName), data, req.Revision)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return nil, revisionConflictf("Function was modified by another request: %s", req.FunctionName)
		}
		return nil, fmt.Errorf("lambda: publish function version: %w", err)
	}
	return &PublishVersionResponse{Version: v, Revision: rev, Created: true}, nil
}

// identifies reports whether rec is the record of this account, Region and name.
func (rec *Record) identifies(accountID, region, name string) bool {
	return rec.AccountID == accountID && rec.Region == region && rec.FunctionName == name
}

// unchanged reports whether $LATEST still holds head's configuration and
// code content. Ciphertexts that differ match only on the caller's EnvEqual.
func unchanged(rec Record, head *Version, envEqual bool) bool {
	src, was := sourceOf(rec), head.Source
	if src.EnvCipher != was.EnvCipher && !envEqual {
		return false
	}
	src.EnvCipher, was.EnvCipher = "", ""
	return src == was && rec.Code.SHA256 == head.Code.SHA256 && rec.Code.Size == head.Code.Size
}

// archive stores v by its exact key. A copy already there, from an earlier
// attempt whose outcome was unknown, must hold the same bytes; anything else refuses.
func archive(ctx context.Context, hkv jetstream.KeyValue, v Version) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	key := KVVersionKey(v.Region, v.FunctionID, v.Version)
	_, err = hkv.Create(ctx, key, data)
	if err == nil {
		return nil
	}
	if !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("lambda: archive function version: %w", err)
	}
	entry, err := hkv.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("lambda: read archived function version: %w", err)
	}
	if !bytes.Equal(entry.Value(), data) {
		return historyFault("archived function version does not match the published version")
	}
	return nil
}

// floor returns the name's version floor and its revision, creating a zero
// floor when none exists.
func (s *MetaService) floor(ctx context.Context, hkv jetstream.KeyValue, accountID, region, name string) (versionFloor, uint64, error) {
	key := KVFloorKey(region, name)
	entry, err := hkv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		zero := versionFloor{FormatVersion: VersionFormat, AccountID: accountID, Region: region, FunctionName: name}
		data, merr := json.Marshal(zero)
		if merr != nil {
			return versionFloor{}, 0, merr
		}
		rev, cerr := hkv.Create(ctx, key, data)
		if cerr == nil {
			return zero, rev, nil
		}
		if !errors.Is(cerr, jetstream.ErrKeyExists) {
			return versionFloor{}, 0, fmt.Errorf("lambda: create function version floor: %w", cerr)
		}
		entry, err = hkv.Get(ctx, key)
	}
	if err != nil {
		return versionFloor{}, 0, fmt.Errorf("lambda: read function version floor: %w", err)
	}
	var f struct {
		versionFloor

		Floor *uint64 `json:"floor"`
	}
	if json.Unmarshal(entry.Value(), &f) != nil || f.Floor == nil || f.FormatVersion != VersionFormat ||
		f.AccountID != accountID || f.Region != region || f.FunctionName != name {
		return versionFloor{}, 0, historyFault("function version floor is unreadable")
	}
	f.versionFloor.Floor = *f.Floor
	return f.versionFloor, entry.Revision(), nil
}

// raiseFloor makes the name's floor at least version by compare-and-swap.
func (s *MetaService) raiseFloor(ctx context.Context, hkv jetstream.KeyValue, accountID, region, name string, version uint64) error {
	for range 3 {
		f, rev, err := s.floor(ctx, hkv, accountID, region, name)
		if err != nil {
			return err
		}
		if f.Floor >= version {
			return nil
		}
		f.Floor = version
		data, err := json.Marshal(f)
		if err != nil {
			return err
		}
		_, err = hkv.Update(ctx, KVFloorKey(region, name), data, rev)
		if err == nil {
			return nil
		}
		if !errors.Is(err, jetstream.ErrKeyExists) {
			return fmt.Errorf("lambda: raise function version floor: %w", err)
		}
	}
	return conflict("Function version floor was modified by another request: %s", name)
}

// retireVersions keeps a versioned function's history before its name is
// unbound: the newest version is archived, and the name's floor reaches it.
func (s *MetaService) retireVersions(ctx context.Context, accountID string, rec Record) error {
	hkv, err := s.history(ctx, accountID)
	if err != nil {
		return err
	}
	if err := archive(ctx, hkv, *rec.Published); err != nil {
		return err
	}
	return s.raiseFloor(ctx, hkv, accountID, rec.Region, rec.FunctionName, rec.Published.Version)
}
