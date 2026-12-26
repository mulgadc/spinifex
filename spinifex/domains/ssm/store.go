// Package ssm owns SSM Parameter Store parameters: their names, versions and
// labels, and the records that hold them.
package ssm

import (
	"cmp"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mrand "math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Bucket is the control-plane KV bucket holding parameter histories and
// their version records.
const Bucket = "spinifex-ssm-parameters"

// bucketHistory is the NATS revisions kept per key, not a parameter's version
// history. One revision leaves no overwritten SecureString in the stream.
const bucketHistory = 1

// maxParameterVersions is how many versions SSM retains per parameter before
// a new one displaces the oldest. Each is a separate versionKey record.
const maxParameterVersions = 100

// maxLabelsPerVersion is SSM's limit on labels attached to one version.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-labels.html.
const maxLabelsPerVersion = 10

// maxTagsPerParameter is how many tags SSM lets one parameter carry.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_AddTagsToResource.html.
const maxTagsPerParameter = 50

// createAttempts bounds how often a write retries after losing a race.
const createAttempts = 5

// retryPause is the first pause after a lost race; each later one is longer.
const retryPause = 5 * time.Millisecond

// purgeTimeout bounds one cleanup that runs outside a request.
const purgeTimeout = 30 * time.Second

// TypeSecureString is the parameter type whose value is stored encrypted.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html.
const TypeSecureString = "SecureString"

// defaultKeyID is the key a SecureString is encrypted under when PutParameter
// names none. Spinifex has no KMS: every SecureString is sealed under the
// deployment master key, and this is only the name AWS reports.
const defaultKeyID = "alias/aws/ssm"

// TypeRequiredMessage is the message AWS sends with the ValidationException
// for ErrParameterTypeRequired.
const TypeRequiredMessage = "A parameter type is required when you create a parameter."

// KeyIDWithoutSecureStringMessage is the message AWS sends with the
// ValidationException for ErrKeyIDWithoutSecureString.
const KeyIDWithoutSecureStringMessage = "KeyId is required for SecureString type parameter only."

// InvalidKeyIDMessage is the message AWS sends with InvalidKeyId for a KeyId
// that names no key. Parameter Store relays the error KMS returned, request
// ID included.
func InvalidKeyIDMessage(account, region, keyID, requestID string) string {
	var head string
	switch prefix := "arn:aws:kms:" + region + ":" + account + ":"; {
	case strings.HasPrefix(keyID, "alias/"):
		head = "Alias " + prefix + keyID + " is not found."
	case strings.HasPrefix(keyID, "arn:") && strings.Contains(keyID, ":alias/"):
		head = "Alias " + keyID + " is not found."
	case strings.HasPrefix(keyID, "arn:"):
		head = "Key '" + keyID + "' does not exist"
	default:
		head = "Key '" + prefix + "key/" + keyID + "' does not exist"
	}
	return head + " (Service: AWSKMS; Status Code: 400; Error Code: NotFoundException; Request ID: " + requestID + "; Proxy: null)"
}

// Errors the parameter store returns for a resolvable request. The API layer
// maps each onto its SSM wire code.
var (
	ErrParameterNotFound                  = errors.New("parameter not found")
	ErrParameterAlreadyExists             = errors.New("parameter already exists")
	ErrParameterVersionNotFound           = errors.New("parameter version not found")
	ErrParameterMaxVersionLimitExceeded   = errors.New("oldest parameter version has a label")
	ErrParameterVersionLabelLimitExceeded = errors.New("parameter version has too many labels")
	// ErrParameterTypeRequired is a PutParameter creating a parameter with
	// no Type; AWS answers ValidationException with TypeRequiredMessage.
	ErrParameterTypeRequired = errors.New("parameter type is required on create")
	ErrHierarchyTypeMismatch = errors.New("parameter type cannot be changed")
	ErrInvalidAllowedPattern = errors.New("allowed pattern does not compile")
	ErrPatternMismatch       = errors.New("value does not match the allowed pattern")
	// ErrKeyIDWithoutSecureString is a PutParameter naming a KeyId for a
	// type other than SecureString; AWS answers ValidationException with
	// KeyIDWithoutSecureStringMessage.
	ErrKeyIDWithoutSecureString = errors.New("key id is only for secure string parameters")
	// ErrInvalidKeyID is a KeyId naming a key that does not exist. Spinifex
	// has no KMS, so that is every key but the aws/ssm default; AWS answers
	// InvalidKeyId with InvalidKeyIDMessage.
	ErrInvalidKeyID = errors.New("key id names no key")
	// ErrTooManyTags is a parameter that would carry more than
	// maxTagsPerParameter tags; the tag actions and PutParameter each answer
	// it with their own code.
	ErrTooManyTags = errors.New("parameter has too many tags")
	// ErrSecureValueTooLong is a SecureString value above 4096 bytes, the most
	// that AWS encrypts in the Standard tier.
	ErrSecureValueTooLong = errors.New("SecureString value is longer than 4096 bytes")

	// ErrTagsWithOverwrite is a PutParameter carrying both Tags and
	// Overwrite, which AWS refuses with a ValidationException and
	// TagsWithOverwriteMessage, whether or not the parameter exists.
	ErrTagsWithOverwrite = errors.New("tags and overwrite cannot be used together")
	// ErrSystemTag is a tag key in the aws: namespace, which no caller writes.
	ErrSystemTag = errors.New("system tags cannot be written")
	// ErrTooManyUpdates means every attempt lost its race to a concurrent
	// writer; nothing was written.
	ErrTooManyUpdates = errors.New("too many concurrent updates")
	// ErrUnavailable means the outcome could not be decided; the request may
	// be retried.
	ErrUnavailable = errors.New("parameter store unavailable")
	// ErrValueUndecryptable is a SecureString value that does not open under the
	// master key and the parameter's ARN: a different deployment key, or a value
	// moved from another parameter's record.
	ErrValueUndecryptable = errors.New("parameter value cannot be decrypted")
)

// PatternMismatchError is a value refused by the parameter's allowed pattern,
// which on an overwrite may be the one it was created with.
type PatternMismatchError struct{ Pattern string }

func (e *PatternMismatchError) Error() string {
	return "Parameter value, cannot be validated against allowedPattern: " + e.Pattern
}

func (e *PatternMismatchError) Unwrap() error { return ErrPatternMismatch }

// decidedErrs are the Put failures known to have committed nothing, after
// which the version record written for the attempt can safely be removed.
var decidedErrs = []error{
	ErrParameterAlreadyExists,
	ErrParameterMaxVersionLimitExceeded,
	ErrParameterTypeRequired,
	ErrHierarchyTypeMismatch,
	ErrInvalidAllowedPattern,
	ErrPatternMismatch,
	ErrKeyIDWithoutSecureString,
	ErrInvalidKeyID,
	ErrSecureValueTooLong,
	ErrTooManyUpdates,
}

// domainErrs are the errors storeErr passes through unwrapped.
var domainErrs = append([]error{
	ErrParameterNotFound,
	ErrParameterVersionNotFound,
	ErrParameterVersionLabelLimitExceeded,
	ErrTooManyTags,
	ErrTagsWithOverwrite,
	ErrUnavailable,
}, decidedErrs...)

// TagsWithOverwriteMessage is the message AWS sends with the
// ValidationException for ErrTagsWithOverwrite.
const TagsWithOverwriteMessage = "Invalid request: tags and overwrite can't be used together. To create a parameter with tags, please remove overwrite flag. To update tags for an existing parameter, please use AddTagsToResource or RemoveTagsFromResource."

// TooManyTagsOnPutMessage is the message AWS sends with the
// ValidationException for a PutParameter carrying more than
// maxTagsPerParameter tags.
const TooManyTagsOnPutMessage = "The parameter includes too many tags. A parameter can have a maximum of 50 tags."

// Parameter is one version of a parameter as stored, with the fields of SSM's
// ParameterHistory.
type Parameter struct {
	Name             string    `json:"name"`
	Version          int64     `json:"version"`
	Type             string    `json:"type"`
	DataType         string    `json:"dataType"`
	Tier             string    `json:"tier"`
	KeyID            string    `json:"keyId,omitempty"`
	Description      string    `json:"description,omitempty"`
	AllowedPattern   string    `json:"allowedPattern,omitempty"`
	Value            string    `json:"value"`
	LastModifiedDate time.Time `json:"lastModifiedDate"`
	LastModifiedUser string    `json:"lastModifiedUser"`
	Labels           []string  `json:"-"`
}

// PutRequest is a validated-on-entry PutParameter. On an overwrite, an empty
// field keeps the previous version's value.
type PutRequest struct {
	Account        string
	Region         string
	Name           string
	Type           string
	KeyID          string
	Description    string
	AllowedPattern string
	Value          string
	// User is the caller's ARN, recorded as the version's LastModifiedUser.
	User      string
	Overwrite bool
	Tags      []Tag
}

// Selector picks a version by number or by label, as the name:version and
// name:label forms of a GetParameter name do. The zero value selects the
// latest version. Parsing the name into a Selector is the caller's.
type Selector struct {
	Version int64
	Label   string
}

// history is a parameter's version history, as the SSM user guide calls it:
// the versions it retains, oldest first, and the labels attached to each. A
// new version past maxParameterVersions displaces the oldest from it.
type history struct {
	ParameterTags

	// ID is random per create, so a recreated name shares no version record
	// with the parameter deleted before it.
	ID       string       `json:"id"`
	Latest   Parameter    `json:"latest"`
	Versions []versionRef `json:"versions"`
}

// ParameterTags lets GetResources read the name and tags from the same history
// that Parameter Store writes. After the last tag is removed, omitzero keeps
// the empty map as {} and omits only a nil map.
type ParameterTags struct {
	Name string            `json:"name"`
	Tags map[string]string `json:"tags,omitzero"`
}

// latest returns the newest version with its labels.
func (h *history) latest() Parameter {
	p := h.Latest
	p.Labels = slices.Clone(h.Versions[len(h.Versions)-1].Labels)
	return p
}

// versionRef points a version number at its record. The ID is unique per Put
// call rather than the version number, so a record left by a crashed or
// losing writer never collides with the next writer's.
type versionRef struct {
	Version int64    `json:"version"`
	ID      string   `json:"id"`
	Labels  []string `json:"labels,omitempty"`
}

// index returns the position of version in h, or -1.
func (h *history) index(version int64) int {
	return slices.IndexFunc(h.Versions, func(r versionRef) bool { return r.Version == version })
}

// find resolves sel against h, reporting false when no version matches.
func (h *history) find(sel Selector) (versionRef, bool) {
	i := len(h.Versions) - 1
	switch {
	case sel.Version != 0:
		i = h.index(sel.Version)
	case sel.Label != "":
		i = slices.IndexFunc(h.Versions, func(r versionRef) bool { return slices.Contains(r.Labels, sel.Label) })
	}
	if i < 0 {
		return versionRef{}, false
	}
	return h.Versions[i], true
}

// Store is the parameter owner. Reads that answer a client go to the stream
// leader, and every write commits by compare-and-swap on the parameter's
// history, so a stale read or a lost race grants nothing.
type Store struct {
	histories *kvstore.Store[history]
	tags      *kvstore.Store[ParameterTags]
	versions  *kvstore.Store[Parameter]
	// aead seals SecureString values under the deployment master key. Every
	// Store over the bucket must hold the same one to read the others' values.
	aead cipher.AEAD
	// purge removes every record under a KV key filter, leaving no marker.
	purge func(ctx context.Context, filter string) error
	// unmark removes the delete marker at key, unless a newer write replaced it.
	unmark func(ctx context.Context, key string) error
	// purging counts the cleanups running outside a request.
	purging sync.WaitGroup
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Open opens or creates the bucket, refusing one that could lose records.
func Open(ctx context.Context, js jetstream.JetStream, masterKey []byte) (*Store, error) {
	if len(masterKey) == 0 {
		return nil, errors.New("ssm store requires a master key to encrypt SecureString values at rest; none provided")
	}
	aead, err := masterkey.NewAEAD(masterKey)
	if err != nil {
		return nil, err
	}
	s, err := openBucket(ctx, js)
	if err != nil {
		return nil, err
	}
	s.aead = aead
	return s, nil
}

// openBucket opens or creates the bucket and returns a Store over it without
// a key, which only Reaper uses, because Reaper never touches a value.
func openBucket(ctx context.Context, js jetstream.JetStream) (*Store, error) {
	const description = "SSM parameters and their versions"
	kv, err := kvstore.GetOrCreateBucketWithOptions(ctx, js, kvstore.BucketOptions{
		Name:        Bucket,
		Description: description,
		History:     bucketHistory,
	})
	if err != nil {
		return nil, err
	}
	if kv, err = kvstore.VerifyDurable(ctx, kv, Bucket); err != nil {
		return nil, err
	}
	b := kvstore.NewOpenBucket(js, kv, kvstore.Config{
		Name:        Bucket,
		History:     bucketHistory,
		Description: description,
		Attempts:    createAttempts,
		Exhausted:   func(string, int) error { return ErrTooManyUpdates },
	})
	stream, err := js.Stream(ctx, "KV_"+Bucket)
	if err != nil {
		return nil, fmt.Errorf("open the stream of %s: %w", Bucket, err)
	}
	return &Store{
		histories: kvstore.On[history](b),
		tags:      kvstore.On[ParameterTags](b),
		versions:  kvstore.On[Parameter](b),
		purge: func(ctx context.Context, filter string) error {
			return stream.Purge(ctx, jetstream.WithPurgeSubject("$KV."+Bucket+"."+filter))
		},
		unmark: func(ctx context.Context, key string) error {
			subject := "$KV." + Bucket + "." + key
			msg, err := stream.GetLastMsgForSubject(ctx, subject)
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				return nil
			}
			if err != nil || msg.Header.Get("KV-Operation") == "" {
				return err
			}
			return stream.Purge(ctx, jetstream.WithPurgeSubject(subject), jetstream.WithPurgeSequence(msg.Sequence+1))
		},
	}, nil
}

// segmentedName encodes a parameter name in the segmented key layout: one KV
// key token for each level of the name's hierarchy, so /app/prod/db becomes
// YXBw.cHJvZA.ZGI.
func segmentedName(name string) string {
	segments := strings.Split(strings.TrimPrefix(name, "/"), "/")
	for i, s := range segments {
		segments[i] = cmp.Or(base64.RawURLEncoding.EncodeToString([]byte(s)), "=")
	}
	return strings.Join(segments, ".")
}

// pathFilter returns the NATS filter matching the histories under path: its
// direct children, or with recursive every descendant. A path of / selects
// the root.
func pathFilter(account, region, path string, recursive bool) string {
	prefix := historyPrefix(account, region)
	if path = strings.Trim(path, "/"); path != "" {
		prefix += segmentedName(path) + "."
	}
	if recursive {
		return prefix + ">"
	}
	return prefix + "*"
}

// historyPrefix returns the key prefix under which an account's histories in
// region live, for List to enumerate.
func historyPrefix(account, region string) string {
	return "p." + account + "." + region + "."
}

func historyKey(account, region, name string) string {
	return historyPrefix(account, region) + segmentedName(name)
}

// versionKey returns the key of one version record, found through the ID its
// history lists.
func versionKey(account, region, parameterID, id string) string {
	return versionPrefix(account, region, parameterID) + id
}

// versionPrefix is what every version record of one parameter begins with.
func versionPrefix(account, region, parameterID string) string {
	return "v." + account + "." + region + "." + parameterID + "."
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Put creates the parameter, or with Overwrite adds a version to it. The
// version is written before the history that names it, so a crash between them
// leaves a record nothing resolves rather than a history pointing nowhere.
func (s *Store) Put(ctx context.Context, req PutRequest) (Parameter, error) {
	if err := checkTagWrite(req.Tags); err != nil {
		return Parameter{}, err
	}
	if len(req.Tags) > 0 && req.Overwrite {
		return Parameter{}, ErrTagsWithOverwrite
	}
	if len(req.Tags) > maxTagsPerParameter {
		return Parameter{}, ErrTooManyTags
	}
	id, newID := rand.Text(), rand.Text()
	var (
		vk      string
		tried   []string
		written Parameter
		dropped []versionRef

		parameterID string
	)
	err := s.mutate(ctx, historyKey(req.Account, req.Region, req.Name), true, func(h *history) (bool, error) {
		dropped = nil
		// A replay after a lost reply finds this call's own version committed.
		if n := len(h.Versions); n > 0 && h.Versions[n-1].ID == id {
			written = h.Latest
			return false, nil
		}
		next, err := s.nextVersion(req, h)
		if err != nil {
			return false, err
		}
		if err := s.seal(req.Account, req.Region, &next); err != nil {
			return false, err
		}
		if len(h.Versions) >= maxParameterVersions {
			if len(h.Versions[0].Labels) > 0 {
				return false, ErrParameterMaxVersionLimitExceeded
			}
			dropped = []versionRef{h.Versions[0]}
			h.Versions = h.Versions[1:]
		}
		// A parameter deleted or created since the last attempt has another ID,
		// so that attempt's record is left to the cleanup below.
		h.ID = cmp.Or(h.ID, newID)
		vk = versionKey(req.Account, req.Region, h.ID, id)
		tried = append(tried, vk)
		if err := s.versions.Set(ctx, vk, &next); err != nil {
			return false, err
		}
		if len(h.Versions) == 0 {
			h.Tags = tagMap(nil, req.Tags)
		}
		h.Name = cmp.Or(h.Name, req.Name)
		h.Latest = next
		h.Versions = append(h.Versions, versionRef{Version: next.Version, ID: id})
		written, parameterID = next, h.ID
		return true, nil
	})
	// Only a decided failure removes the last record: after an ambiguous one
	// the history may have committed, and would then point at nothing.
	for _, key := range slices.Compact(slices.Sorted(slices.Values(tried))) {
		if key != vk || (err != nil && isAny(err, decidedErrs)) {
			s.later(ctx, func(ctx context.Context) { s.discard(ctx, key) })
		}
	}
	if err != nil {
		return Parameter{}, storeErr(err)
	}
	for _, ref := range dropped {
		s.later(ctx, func(ctx context.Context) {
			s.discard(ctx, versionKey(req.Account, req.Region, parameterID, ref.ID))
		})
	}
	return written, nil
}

// mutate applies fn to the history at key and commits it by compare-and-swap,
// starting from an empty one when create is set. It reads from the stream
// leader, because fn may refuse the request before any write tests the read.
func (s *Store) mutate(ctx context.Context, key string, create bool, fn func(*history) (bool, error)) error {
	return s.retry(ctx, func() error {
		h, rev, err := s.histories.LeaderGet(ctx, key)
		if create && errors.Is(err, kvstore.ErrNotFound) {
			h, rev, err = &history{}, 0, nil
		}
		if err != nil {
			return err
		}
		changed, err := fn(h)
		if err != nil || !changed {
			return err
		}
		if rev == 0 {
			_, err = s.histories.Create(ctx, key, h)
		} else {
			_, err = s.histories.CompareAndSet(ctx, key, h, rev)
		}
		return err
	})
}

// retry runs attempt again, after a jittered pause, while it loses a race.
func (s *Store) retry(ctx context.Context, attempt func() error) error {
	for i := range createAttempts {
		err := attempt()
		if !errors.Is(err, kvstore.ErrExists) && !errors.Is(err, kvstore.ErrConflict) && !kvstore.IsRevisionConflict(err) {
			return err
		}
		pause := time.Duration(i+1) * retryPause
		select {
		case <-time.After(pause/2 + mrand.N(pause)): //nolint:gosec // jitter, not cryptographic
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ErrTooManyUpdates
}

// later runs cleanup outside the request that made it necessary.
func (s *Store) later(ctx context.Context, cleanup func(context.Context)) {
	s.purging.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), purgeTimeout)
		defer cancel()
		cleanup(ctx)
	})
}

// nextVersion builds the version req adds to h, inheriting from the latest
// version on an overwrite and checking the value against the allowed pattern
// that results.
func (s *Store) nextVersion(req PutRequest, h *history) (Parameter, error) {
	next := Parameter{
		Name:             req.Name,
		Version:          1,
		Type:             req.Type,
		DataType:         "text",
		Tier:             "Standard",
		KeyID:            req.KeyID,
		Description:      req.Description,
		AllowedPattern:   req.AllowedPattern,
		Value:            req.Value,
		LastModifiedDate: s.now(),
		LastModifiedUser: req.User,
	}
	if len(h.Versions) == 0 {
		if next.Type == "" {
			return Parameter{}, ErrParameterTypeRequired
		}
		if err := checkSecure(req, next.Type); err != nil {
			return Parameter{}, err
		}
		if next.Type == TypeSecureString {
			next.KeyID = cmp.Or(next.KeyID, defaultKeyID)
		}
		return next, matchAllowedPattern(next.AllowedPattern, next.Value)
	}
	if !req.Overwrite {
		return Parameter{}, ErrParameterAlreadyExists
	}
	prev := h.Latest
	next.Type = cmp.Or(next.Type, prev.Type)
	if next.Type != prev.Type && (next.Type == TypeSecureString || prev.Type == TypeSecureString) {
		return Parameter{}, ErrHierarchyTypeMismatch
	}
	if err := checkSecure(req, next.Type); err != nil {
		return Parameter{}, err
	}
	next.Name = h.Name
	next.Version = prev.Version + 1
	next.KeyID = cmp.Or(next.KeyID, prev.KeyID)
	next.Description = cmp.Or(next.Description, prev.Description)
	next.AllowedPattern = cmp.Or(next.AllowedPattern, prev.AllowedPattern)
	return next, matchAllowedPattern(next.AllowedPattern, next.Value)
}

// maxSecureValueBytes counts bytes, where the limit on every type counts
// characters.
const maxSecureValueBytes = 4096

// checkSecure checks what depends on the type the version ends up with, which
// an overwrite may inherit.
func checkSecure(req PutRequest, typ string) error {
	if typ == TypeSecureString && len(req.Value) > maxSecureValueBytes {
		return ErrSecureValueTooLong
	}
	return checkKeyID(req, typ)
}

// checkKeyID refuses a KeyId on a parameter of type typ other than
// SecureString, and one naming any key but the aws/ssm default, bare or as
// this account and Region's alias ARN; Spinifex has no other key.
func checkKeyID(req PutRequest, typ string) error {
	switch {
	case req.KeyID == "":
		return nil
	case typ != TypeSecureString:
		return ErrKeyIDWithoutSecureString
	case req.KeyID == defaultKeyID, req.KeyID == "arn:aws:kms:"+req.Region+":"+req.Account+":"+defaultKeyID:
		return nil
	}
	return ErrInvalidKeyID
}

// matchAllowedPattern checks value against pattern. The pattern is compiled
// as RE2, which accepts most but not all of the Java patterns AWS does.
func matchAllowedPattern(pattern, value string) error {
	if pattern == "" {
		return nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidAllowedPattern, err)
	}
	if !re.MatchString(value) {
		return &PatternMismatchError{Pattern: pattern}
	}
	return nil
}

// Get returns the version sel picks, with its labels. The latest version
// comes from the history itself; an older one from its version record.
func (s *Store) Get(ctx context.Context, account, region, name string, sel Selector) (Parameter, error) {
	h, _, err := s.histories.LeaderGet(ctx, historyKey(account, region, name))
	if errors.Is(err, kvstore.ErrNotFound) {
		return Parameter{}, ErrParameterNotFound
	}
	if err != nil {
		return Parameter{}, storeErr(err)
	}
	ref, ok := h.find(sel)
	if !ok {
		return Parameter{}, ErrParameterVersionNotFound
	}
	if ref.Version == h.Latest.Version {
		return h.latest(), nil
	}
	p, _, err := s.versions.LeaderGet(ctx, versionKey(account, region, h.ID, ref.ID))
	if errors.Is(err, kvstore.ErrNotFound) {
		if sel == (Selector{}) {
			return Parameter{}, ErrParameterNotFound
		}
		return Parameter{}, ErrParameterVersionNotFound
	}
	if err != nil {
		return Parameter{}, storeErr(err)
	}
	p.Labels = slices.Clone(ref.Labels)
	return *p, nil
}

// History returns up to limit retained versions from version from on, oldest
// first, and the version the next page starts at, or zero. A version displaced
// while the history is read is left out.
func (s *Store) History(ctx context.Context, account, region, name string, from int64, limit int) ([]Parameter, int64, error) {
	h, _, err := s.histories.LeaderGet(ctx, historyKey(account, region, name))
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, 0, ErrParameterNotFound
	}
	if err != nil {
		return nil, 0, storeErr(err)
	}
	refs := slices.DeleteFunc(h.Versions, func(r versionRef) bool { return r.Version < from })
	var next int64
	if len(refs) > limit {
		next, refs = refs[limit].Version, refs[:limit]
	}
	out := make([]Parameter, 0, len(refs))
	for _, ref := range refs {
		p, _, err := s.versions.LeaderGet(ctx, versionKey(account, region, h.ID, ref.ID))
		if errors.Is(err, kvstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, 0, storeErr(err)
		}
		p.Labels = slices.Clone(ref.Labels)
		out = append(out, *p)
	}
	return out, next, nil
}

// List returns the latest version of every parameter the account holds in
// region.
func (s *Store) List(ctx context.Context, account, region string) ([]Parameter, error) {
	return s.ListPath(ctx, account, region, "/", true)
}

// ListPath returns the latest version of each parameter under path, as
// GetParametersByPath does: the path's direct children, or with recursive
// every descendant.
func (s *Store) ListPath(ctx context.Context, account, region, path string, recursive bool) ([]Parameter, error) {
	items, _, err := s.histories.Snapshot(ctx, pathFilter(account, region, path, recursive))
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]Parameter, 0, len(items))
	for _, item := range items {
		if len(item.Value.Versions) > 0 {
			out = append(out, item.Value.latest())
		}
	}
	return out, nil
}

// Delete removes the parameter. Once it returns no read resolves the
// parameter; its version records are purged in the background, so a delete
// does not wait for them.
func (s *Store) Delete(ctx context.Context, account, region, name string) error {
	id, err := s.claim(ctx, account, region, name)
	if err != nil {
		return err
	}
	s.later(ctx, func(ctx context.Context) {
		s.discard(ctx, versionPrefix(account, region, id)+">")
		if err := s.unmark(ctx, historyKey(account, region, name)); err != nil {
			slog.WarnContext(ctx, "ssm: delete marker left behind", "account", account, "err", err)
		}
	})
	return nil
}

// claim removes the history and returns the parameter's ID.
func (s *Store) claim(ctx context.Context, account, region, name string) (string, error) {
	var id string
	key := historyKey(account, region, name)
	err := s.retry(ctx, func() error {
		h, rev, err := s.histories.LeaderGet(ctx, key)
		if err != nil {
			return err
		}
		id = h.ID
		return s.histories.CompareAndDelete(ctx, key, rev)
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", ErrParameterNotFound
	}
	return id, storeErrOrNil(err)
}

// Label attaches labels to version, or to the latest version when version is
// zero, moving any of them from the version that held it. It returns the
// version labelled.
func (s *Store) Label(ctx context.Context, account, region, name string, version int64, labels []string) (int64, error) {
	var labelled int64
	err := s.mutate(ctx, historyKey(account, region, name), false, func(h *history) (bool, error) {
		i := len(h.Versions) - 1
		if version != 0 {
			i = h.index(version)
		}
		if i < 0 {
			return false, ErrParameterVersionNotFound
		}
		for j := range h.Versions {
			if j != i {
				h.Versions[j].Labels = slices.DeleteFunc(h.Versions[j].Labels, func(l string) bool {
					return slices.Contains(labels, l)
				})
			}
		}
		target := &h.Versions[i]
		for _, l := range labels {
			if !slices.Contains(target.Labels, l) {
				target.Labels = append(target.Labels, l)
			}
		}
		if len(target.Labels) > maxLabelsPerVersion {
			return false, ErrParameterVersionLabelLimitExceeded
		}
		labelled = target.Version
		return true, nil
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return 0, ErrParameterNotFound
	}
	if err != nil {
		return 0, storeErr(err)
	}
	return labelled, nil
}

// Unlabel detaches labels from version. It returns the labels it removed and
// those version did not carry, as UnlabelParameterVersion reports them.
func (s *Store) Unlabel(ctx context.Context, account, region, name string, version int64, labels []string) (removed, invalid []string, err error) {
	err = s.mutate(ctx, historyKey(account, region, name), false, func(h *history) (bool, error) {
		removed, invalid = nil, nil
		i := h.index(version)
		if i < 0 {
			return false, ErrParameterVersionNotFound
		}
		ref := &h.Versions[i]
		for _, l := range labels {
			switch {
			case slices.Contains(removed, l), slices.Contains(invalid, l):
			case slices.Contains(ref.Labels, l):
				removed = append(removed, l)
			default:
				invalid = append(invalid, l)
			}
		}
		ref.Labels = slices.DeleteFunc(ref.Labels, func(l string) bool { return slices.Contains(removed, l) })
		return len(removed) > 0, nil
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, nil, ErrParameterNotFound
	}
	if err != nil {
		return nil, nil, storeErr(err)
	}
	return removed, invalid, nil
}

// Reaper removes an account's parameters, in every Region, when the account
// closes. It holds no master key, because removing a parameter never reads
// its value.
type Reaper struct {
	store *Store
}

// OpenReaper opens the parameter bucket for account teardown.
func OpenReaper(ctx context.Context, js jetstream.JetStream) (*Reaper, error) {
	s, err := openBucket(ctx, js)
	if err != nil {
		return nil, err
	}
	return &Reaper{store: s}, nil
}

// ParameterRef names one parameter of an account. An empty Name stands for the
// Region's leftovers.
type ParameterRef struct {
	Region string
	Name   string
}

// Parameters lists every parameter the account holds, in every Region. The
// Region is the key token after the account; see historyPrefix.
func (r *Reaper) Parameters(ctx context.Context, account string) ([]ParameterRef, error) {
	out, left, err := r.inventory(ctx, account)
	if err != nil {
		return nil, err
	}
	for region := range left {
		out = append(out, ParameterRef{Region: region})
	}
	return out, nil
}

// leftovers is what a crash or a failed cleanup left in one Region: the IDs
// that own version records but no parameter, and the keys of delete markers,
// which spell the names of deleted parameters.
type leftovers struct {
	ids     map[string]bool
	markers []string
}

// inventory lists the account's parameters and, per Region, its leftovers.
func (r *Reaper) inventory(ctx context.Context, account string) ([]ParameterRef, map[string]*leftovers, error) {
	kv, err := r.store.histories.KV(ctx)
	if err != nil {
		return nil, nil, storeErr(err)
	}
	// Before the histories, so that a parameter created between the two reads
	// is listed rather than taken for a leftover.
	watcher, err := kv.WatchFiltered(ctx, []string{"v." + account + ".>", "p." + account + ".>"}, jetstream.MetaOnly())
	if err != nil {
		return nil, nil, storeErr(err)
	}
	defer func() { _ = watcher.Stop() }()
	left := map[string]*leftovers{}
	in := func(region string) *leftovers {
		if left[region] == nil {
			left[region] = &leftovers{ids: map[string]bool{}}
		}
		return left[region]
	}
	complete := false
	for entry := range watcher.Updates() {
		if entry == nil {
			complete = true
			break
		}
		parts := strings.SplitN(entry.Key(), ".", 5)
		switch {
		case entry.Operation() != jetstream.KeyValuePut:
			in(parts[2]).markers = append(in(parts[2]).markers, entry.Key())
		case parts[0] == "v":
			in(parts[2]).ids[parts[3]] = true
		}
	}
	if !complete {
		return nil, nil, fmt.Errorf("%w: the listing ended early", ErrUnavailable)
	}
	items, _, err := r.store.histories.Snapshot(ctx, "p."+account+".>")
	if err != nil {
		return nil, nil, storeErr(err)
	}
	refs := make([]ParameterRef, 0, len(items))
	for _, item := range items {
		region, _, _ := strings.Cut(strings.TrimPrefix(item.Key, "p."+account+"."), ".")
		refs = append(refs, ParameterRef{Region: region, Name: item.Value.Name})
		delete(in(region).ids, item.Value.ID)
	}
	maps.DeleteFunc(left, func(_ string, l *leftovers) bool { return len(l.ids)+len(l.markers) == 0 })
	return refs, left, nil
}

// Delete removes what a ParameterRef names and, unlike Store.Delete, waits for
// every record to go, so a teardown never reports done before they are.
func (r *Reaper) Delete(ctx context.Context, account, region, name string) error {
	if name == "" {
		return r.deleteLeftovers(ctx, account, region)
	}
	id, err := r.store.claim(ctx, account, region, name)
	if err != nil {
		return err
	}
	if err := r.store.purge(ctx, versionPrefix(account, region, id)+">"); err != nil {
		return storeErr(err)
	}
	return storeErrOrNil(r.store.unmark(ctx, historyKey(account, region, name)))
}

func (r *Reaper) deleteLeftovers(ctx context.Context, account, region string) error {
	_, left, err := r.inventory(ctx, account)
	if err != nil {
		return err
	}
	l := left[region]
	if l == nil {
		return nil
	}
	for id := range l.ids {
		if err := r.store.purge(ctx, versionPrefix(account, region, id)+">"); err != nil {
			return storeErr(err)
		}
	}
	for _, key := range l.markers {
		if err := r.store.unmark(ctx, key); err != nil {
			return storeErr(err)
		}
	}
	return nil
}

// ListTaggedParameters reads current and previously tagged parameters without
// decoding their values or fetching individual versions.
func (s *Store) ListTaggedParameters(ctx context.Context, account, region string) ([]ParameterTags, error) {
	items, _, err := s.tags.Snapshot(ctx, historyPrefix(account, region)+">")
	if err != nil {
		return nil, storeErr(err)
	}
	var out []ParameterTags
	for _, item := range items {
		// Older histories used omitempty, so a parameter that lost its last
		// tag before the upgrade looks the same as one that never had tags.
		if item.Value.Tags != nil {
			out = append(out, item.Value)
		}
	}
	return out, nil
}

// ListTags returns the parameter's tags.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ListTagsForResource.html.
func (s *Store) ListTags(ctx context.Context, account, region, name string) (map[string]string, error) {
	h, _, err := s.histories.LeaderGet(ctx, historyKey(account, region, name))
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, ErrParameterNotFound
	}
	if err != nil {
		return nil, storeErr(err)
	}
	return maps.Clone(h.Tags), nil
}

// AddTags adds tags to the parameter, replacing the value of any key it
// already carries. It refuses with CheckTags's *ValidationError a tag SSM
// rejects and with ErrTooManyTags a result past maxTagsPerParameter.
func (s *Store) AddTags(ctx context.Context, account, region, name string, tags []Tag) error {
	if err := checkTagWrite(tags); err != nil {
		return err
	}
	err := s.mutate(ctx, historyKey(account, region, name), false, func(h *history) (bool, error) {
		merged := tagMap(h.Tags, tags)
		if len(merged) > maxTagsPerParameter {
			return false, ErrTooManyTags
		}
		if maps.Equal(merged, h.Tags) {
			return false, nil
		}
		h.Tags = merged
		return true, nil
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return ErrParameterNotFound
	}
	return storeErrOrNil(err)
}

// RemoveTags removes the tags with the given keys. A key the parameter does
// not carry is not an error; a key SSM rejects is CheckTagKeys's
// *ValidationError.
func (s *Store) RemoveTags(ctx context.Context, account, region, name string, keys []string) error {
	if err := CheckTagKeys(keys); err != nil {
		return err
	}
	err := s.mutate(ctx, historyKey(account, region, name), false, func(h *history) (bool, error) {
		before := len(h.Tags)
		maps.DeleteFunc(h.Tags, func(k, _ string) bool { return slices.Contains(keys, k) })
		return len(h.Tags) != before, nil
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return ErrParameterNotFound
	}
	return storeErrOrNil(err)
}

// seal encrypts a SecureString's value in place. The parameter's ARN is the
// additional data, so a value opens only for the parameter it was written for.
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

// discard removes version records no history names any longer. A failure only
// leaks them, so it is logged rather than returned: the write it follows has
// already succeeded.
func (s *Store) discard(ctx context.Context, key string) {
	if err := s.purge(ctx, key); err != nil {
		slog.WarnContext(ctx, "ssm: version record left behind", "key", key, "err", err)
	}
}

func isAny(err error, targets []error) bool {
	return slices.ContainsFunc(targets, func(t error) bool { return errors.Is(err, t) })
}

// storeErr passes the store's own errors through and marks any other as
// ErrUnavailable, so the API layer never answers a JetStream failure as a
// client error.
func storeErr(err error) error {
	if isAny(err, domainErrs) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// tagMap returns a copy of held with tags applied in order, a later tag
// replacing an earlier one of the same key; nil if the result is empty.
func tagMap(held map[string]string, tags []Tag) map[string]string {
	if len(held)+len(tags) == 0 {
		return nil
	}
	m := maps.Clone(held)
	if m == nil {
		m = make(map[string]string, len(tags))
	}
	for _, t := range tags {
		m[t.Key] = t.Value
	}
	return m
}

// storeErrOrNil is storeErr for a call that may have succeeded.
func storeErrOrNil(err error) error {
	if err == nil {
		return nil
	}
	return storeErr(err)
}
