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

// bucketHistory is how many NATS revisions the bucket keeps per key, not a
// parameter's version history (see history). Every parameter version is a key
// of its own (versionKey), written once and not updated, so no key ever
// needs an older revision. Keeping one also means a deleted or overwritten
// key leaves no old SecureString ciphertext behind in the stream. KV history
// could not hold the versions anyway: NATS caps it at 64 per key
// (jetstream.KeyValueMaxHistory), below maxParameterVersions.
//
// See https://github.com/nats-io/nats.go/blob/v1.56.0/jetstream/kv.go#L494.
const bucketHistory = 1

// maxParameterVersions is how many versions SSM retains per parameter before
// a new one displaces the oldest. Each is a separate versionKey record.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-versions.html.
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
const createAttempts = 3

// purgeTimeout bounds one background purge of a deleted parameter's versions.
const purgeTimeout = 30 * time.Second

// TypeSecureString is the parameter type whose value is stored encrypted.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html.
const TypeSecureString = "SecureString"

// defaultKeyID is the key a SecureString is encrypted under when PutParameter
// names none: the AWS managed key with the aws/ssm alias. Spinifex has no KMS,
// so every SecureString is sealed under the deployment master key and KeyID
// only records the name AWS reports. That name was checked against real AWS
// in ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/secure --type SecureString --value s
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Name,Values=/test/secure --query 'Parameters[0].KeyId'
//
// printed "alias/aws/ssm".
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/secure-string-parameter-kms-encryption.html.
const defaultKeyID = "alias/aws/ssm"

// TypeRequiredMessage is the message AWS sends with the ValidationException
// for ErrParameterTypeRequired. It was captured from real AWS in
// ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/notype --value v
//
// failed with "ValidationException ... A parameter type is required when you
// create a parameter." and created no parameter.
const TypeRequiredMessage = "A parameter type is required when you create a parameter."

// KeyIDWithoutSecureStringMessage is the message AWS sends with the
// ValidationException for ErrKeyIDWithoutSecureString. It was captured from
// real AWS in ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/plain --type String --value s --key-id alias/aws/ssm
//
// failed with "ValidationException ... KeyId is required for SecureString type
// parameter only." and created no parameter, even though it names the
// default key.
const KeyIDWithoutSecureStringMessage = "KeyId is required for SecureString type parameter only."

// InvalidKeyIDMessage is the message AWS sends with InvalidKeyId for a KeyId
// that names no key. Parameter Store relays the error KMS returned, request
// ID included. It was captured from real AWS in ap-southeast-2 on 2026-12-18
// (account shown here as 111122223333, request ID left out):
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/secure2 --type SecureString --value s --key-id alias/does-not-exist
//
// failed with:
//
//	An error occurred (InvalidKeyId) when calling the PutParameter operation:
//	Alias arn:aws:kms:ap-southeast-2:111122223333:alias/does-not-exist is not
//	found. (Service: AWSKMS; Status Code: 400; Error Code: NotFoundException;
//	Request ID: …; Proxy: null)
//
// and created no parameter. That is the form for an alias, given bare or as
// an ARN. A key ID or key ARN gets KMS's "Key '<key ARN>' does not exist", a
// bare ID expanded to this account and Region's key ARN. That was captured
// on 2026-12-19:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/k --type SecureString --value v --key-id 1234abcd-12ab-34cd-56ef-1234567890ab
//	aws ssm put-parameter --region ap-southeast-2 --name /test/k --type SecureString --value v --key-id arn:aws:kms:ap-southeast-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab
//
// both failed with:
//
//	An error occurred (InvalidKeyId) when calling the PutParameter operation:
//	Key 'arn:aws:kms:ap-southeast-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab'
//	does not exist (Service: AWSKMS; Status Code: 400; Error Code:
//	NotFoundException; Request ID: …; Proxy: null)
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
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
	// maxTagsPerParameter tags. AWS answers it with a different code per
	// action: AddTagsToResource documents TooManyTagsError, and PutParameter
	// answers a ValidationException with TooManyTagsOnPutMessage.
	ErrTooManyTags = errors.New("parameter has too many tags")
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
// ValidationException for ErrTagsWithOverwrite. The AWS reference does not
// document the refusal, so it was tried against real AWS in ap-southeast-2 on
// 2026-12-18. The parameter did not exist before the first call:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/tags --type String --value v1 --overwrite --tags Key=k,Value=v
//	aws ssm put-parameter --region ap-southeast-2 --name /test/tags --type String --value v2 --overwrite --tags Key=k,Value=v
//	aws ssm delete-parameter --region ap-southeast-2 --name /test/tags
//
// Both put-parameter calls failed with:
//
//	An error occurred (ValidationException) when calling the PutParameter
//	operation: Invalid request: tags and overwrite can't be used together. To
//	create a parameter with tags, please remove overwrite flag. To update tags
//	for an existing parameter, please use AddTagsToResource or
//	RemoveTagsFromResource.
//
// and delete-parameter failed with ParameterNotFound, so the first call
// created nothing: AWS refuses the pair whether or not the parameter exists.
const TagsWithOverwriteMessage = "Invalid request: tags and overwrite can't be used together. To create a parameter with tags, please remove overwrite flag. To update tags for an existing parameter, please use AddTagsToResource or RemoveTagsFromResource."

// TooManyTagsOnPutMessage is the message AWS sends with the
// ValidationException for a PutParameter carrying more than
// maxTagsPerParameter tags. The AWS reference states the 50-tag limit only for
// AddTagsToResource, and PutParameter's Tags list allows 1000 entries, so it
// was tried against real AWS in ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/tags51 --type String --value v --tags $(for i in $(seq 1 51); do printf 'Key=k%d,Value=v ' $i; done)
//
// It failed with:
//
//	An error occurred (ValidationException) when calling the PutParameter
//	operation: The parameter includes too many tags. A parameter can have a
//	maximum of 50 tags.
//
// and a delete-parameter afterwards found nothing, so the call created no
// parameter.
const TooManyTagsOnPutMessage = "The parameter includes too many tags. A parameter can have a maximum of 50 tags."

// Parameter is one version of a parameter as stored, with the fields of SSM's
// ParameterHistory. A version record is written once and never changed;
// labels move between versions, so they live in the history and are filled
// in on read.
//
// The ARN, Selector and SourceResult
// of the Parameter shape are derived from the request, not stored.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterHistory.html
// and https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Parameter.html.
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
// field keeps the previous version's value. That was captured from real AWS
// in ap-southeast-2 on 2026-12-19:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/inh --type String --value v1 --description d1 --allowed-pattern '^v.*'
//	aws ssm put-parameter --region ap-southeast-2 --name /test/inh --value v2 --overwrite
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Name,Values=/test/inh
//
// listed version 2 with "Description": "d1" and "AllowedPattern": "^v.*".
// Description and AllowedPattern were the fields tried; DataType, Tier,
// KeyId and Policies are assumed to be kept the same way.
//
// It carries every PutParameter request field. Tags apply only to a parameter
// Put creates; an existing parameter is tagged through AddTags. Put checks the
// tags itself, with CheckTags, so no caller can store one SSM refuses. Account,
// Region and User are not request fields: they come from the authenticated
// caller, never from the request body.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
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
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameter.html.
type Selector struct {
	Version int64
	Label   string
}

// history is a parameter's version history, as the SSM user guide calls it:
// the versions it retains, oldest first, and the labels attached to each. A
// new version past maxParameterVersions displaces the oldest from it. Every
// write to a parameter is a compare-and-swap on its history, so the history
// decides which versions exist.
//
// Latest is a copy of the newest version, so the history is also the
// parameter's current state, as SQS's queue record (q.<account>.<id>) and
// Lambda's function record (fn.<region>.<name>) are. GetParameter for the
// latest version and a path read then take one record per parameter, not two.
// The cost is that the latest value is stored twice: here and in its version
// record, which History and selectors read.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-versions.html.
type history struct {
	// ID is random per create, so a recreated name shares no version record
	// with the parameter deleted before it.
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Latest   Parameter         `json:"latest"`
	Versions []versionRef      `json:"versions"`
	Tags     map[string]string `json:"tags,omitempty"`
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
	versions  *kvstore.Store[Parameter]
	// aead seals SecureString values under the deployment master key. Every
	// Store over the bucket must hold the same key, or a reader gets
	// ErrValueUndecryptable for what another wrote, so Open refuses to run
	// without one, as acm.NewStore does.
	aead cipher.AEAD
	// purge removes every record under a KV key filter, leaving no marker.
	purge func(ctx context.Context, filter string) error
	// purging counts the background purges Delete started.
	purging sync.WaitGroup
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Open opens or creates the bucket, refusing one that could lose records.
// Parameters cannot be reconstructed, so a bucket that goes missing is an
// error rather than one recreated empty. masterKey is the 32-byte deployment
// key SecureString values are sealed under; Open refuses to run without it.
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
		versions:  kvstore.On[Parameter](b),
		purge: func(ctx context.Context, filter string) error {
			return stream.Purge(ctx, jetstream.WithPurgeSubject("$KV."+Bucket+"."+filter))
		},
	}, nil
}

// segmentedName encodes a parameter name in the segmented key layout: one KV
// key token for each level of the name's hierarchy, so /app/prod/db becomes
// YXBw.cHJvZA.ZGI. NATS splits keys into tokens at each dot and filters them
// with * for one token and > for any number at the end, so a path read such
// as GetParametersByPath is a server-side filter (see pathFilter) rather than
// a scan of every parameter.
//
// Each segment is base64url-encoded, because SSM names may hold dots, which
// would otherwise make false levels, and an empty segment, as in /a//b,
// becomes "=", which base64url never produces, because NATS refuses an empty
// token. The leading slash is dropped first, because SSM treats /TestParam1
// and TestParam1 as one parameter; CheckName refuses a name in a hierarchy
// without one, so no two other names meet.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/what-is-a-parameter.html.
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

// historyPrefix returns the key prefix under which an account's histories
// in region live, for List to enumerate. Every key carries the region as well
// as the account, because a parameter name is unique only within an AWS
// Region: the same name in two Regions is two parameters.
//
// Keys put the record type first and the account after it, the order Route 53
// (zone.<account>.<id>, domains/route53/store.go) and SQS
// (q.<account>.<id>, domains/sqs/queue/store.go) already use. The cost is
// that an account's parameters sit under two prefixes, p.<account>. and
// v.<account>., so removing them when the account closes takes two prefix
// deletes rather than one.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html
// and https://docs.aws.amazon.com/systems-manager/latest/userguide/what-is-a-parameter.html.
func historyPrefix(account, region string) string {
	return "p." + account + "." + region + "."
}

func historyKey(account, region, name string) string {
	return historyPrefix(account, region) + segmentedName(name)
}

// versionKey returns the key of one version record. It holds no part of the
// parameter name: the history lists the ID of every version it retains, so
// nothing needs to find a version from its name. Without the name there is no
// hash to collide and the key stays short. The cost is that a record a crash
// leaves behind cannot be traced to its parameter; nothing resolves it either,
// so it is a leak rather than a fault.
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
// version record is written before the history that names it, so a crash
// between them leaves a record nothing resolves rather than a history
// pointing nowhere.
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
		written Parameter
		dropped []versionRef

		parameterID string
	)
	err := s.histories.Upsert(ctx, historyKey(req.Account, req.Region, req.Name), func(h *history) (bool, error) {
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
		// The parameter was deleted or created since the last attempt, so that
		// attempt's record belongs to a parameter ID nothing will name.
		h.ID = cmp.Or(h.ID, newID)
		if key := versionKey(req.Account, req.Region, h.ID, id); key != vk {
			if vk != "" {
				s.discard(ctx, vk)
			}
			vk = key
		}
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
	if err != nil {
		// Only a decided failure removes the record: after an ambiguous one
		// the history may have committed, and would then point at nothing.
		if vk != "" && isAny(err, decidedErrs) {
			s.discard(ctx, vk)
		}
		return Parameter{}, storeErr(err)
	}
	for _, ref := range dropped {
		s.discard(ctx, versionKey(req.Account, req.Region, parameterID, ref.ID))
	}
	return written, nil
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
		if err := checkKeyID(req, next.Type); err != nil {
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
	if err := checkKeyID(req, next.Type); err != nil {
		return Parameter{}, err
	}
	next.Name = h.Name
	next.Version = prev.Version + 1
	next.KeyID = cmp.Or(next.KeyID, prev.KeyID)
	next.Description = cmp.Or(next.Description, prev.Description)
	next.AllowedPattern = cmp.Or(next.AllowedPattern, prev.AllowedPattern)
	return next, matchAllowedPattern(next.AllowedPattern, next.Value)
}

// checkKeyID refuses a KeyId on a parameter of type typ other than
// SecureString, and one naming any key but the aws/ssm default, bare or as
// this account and Region's alias ARN; Spinifex has no other key. See
// KeyIDWithoutSecureStringMessage and InvalidKeyIDMessage for what AWS
// returned when tried.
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

// Get returns the version sel picks, with its labels. The latest version comes
// from the history itself; an older one from its version record. A record
// that vanished after its history was read was deleted or displaced
// concurrently, and is reported as the parameter or the version not existing.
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

// History returns every retained version, oldest first. A version displaced
// while the history is read is left out.
func (s *Store) History(ctx context.Context, account, region, name string) ([]Parameter, error) {
	h, _, err := s.histories.LeaderGet(ctx, historyKey(account, region, name))
	if errors.Is(err, kvstore.ErrNotFound) {
		return nil, ErrParameterNotFound
	}
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]Parameter, 0, len(h.Versions))
	for _, ref := range h.Versions {
		p, _, err := s.versions.LeaderGet(ctx, versionKey(account, region, h.ID, ref.ID))
		if errors.Is(err, kvstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, storeErr(err)
		}
		p.Labels = slices.Clone(ref.Labels)
		out = append(out, *p)
	}
	return out, nil
}

// List returns the latest version of every parameter the account holds in
// region.
func (s *Store) List(ctx context.Context, account, region string) ([]Parameter, error) {
	return s.ListPath(ctx, account, region, "/", true)
}

// ListPath returns the latest version of each parameter under path, as
// GetParametersByPath does: the path's direct children, or with recursive
// every descendant. The segmented key layout lets NATS select the histories,
// so only the parameters under path are read, and each one's latest version
// comes from its history: a path read is one filtered pass over the bucket.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParametersByPath.html.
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

// Delete removes the parameter. Once it returns no read resolves the parameter;
// its version records are purged in the background, so a delete does not wait
// for them. A failed purge is logged, and account termination removes the rest.
//
// A parameter of the same name can be created again at once, starting from
// version 1. The DeleteParameter reference advises waiting at least 30 seconds
// but does not say what happens sooner, so it was tried against real AWS in
// ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/recreate --type String --value v1
//	aws ssm delete-parameter --region ap-southeast-2 --name /test/recreate
//	aws ssm put-parameter --region ap-southeast-2 --name /test/recreate --type String --value v2
//
// Both put-parameter calls returned {"Version": 1, "Tier": "Standard"}.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html.
func (s *Store) Delete(ctx context.Context, account, region, name string) error {
	id, err := s.claim(ctx, account, region, name)
	if err != nil {
		return err
	}
	s.purging.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), purgeTimeout)
		defer cancel()
		s.discard(ctx, versionPrefix(account, region, id)+">")
	})
	return nil
}

// claim removes the history and returns the parameter's ID.
func (s *Store) claim(ctx context.Context, account, region, name string) (string, error) {
	h, notFound, err := s.histories.Claim(ctx, historyKey(account, region, name))
	if err != nil {
		return "", storeErr(err)
	}
	if notFound {
		return "", ErrParameterNotFound
	}
	return h.ID, nil
}

// Label attaches labels to version, or to the latest version when version is
// zero, moving any of them from the version that held it. It returns the
// version labelled. Label names are checked by the caller, which reports the
// ones it refuses as LabelParameterVersion's InvalidLabels.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_LabelParameterVersion.html.
func (s *Store) Label(ctx context.Context, account, region, name string, version int64, labels []string) (int64, error) {
	var labelled int64
	err := s.histories.Mutate(ctx, historyKey(account, region, name), func(h *history) (bool, error) {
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
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_UnlabelParameterVersion.html.
func (s *Store) Unlabel(ctx context.Context, account, region, name string, version int64, labels []string) (removed, invalid []string, err error) {
	err = s.histories.Mutate(ctx, historyKey(account, region, name), func(h *history) (bool, error) {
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
// Region's version records that no parameter names.
type ParameterRef struct {
	Region string
	Name   string
}

// Parameters lists every parameter the account holds, in every Region. The
// Region is the key token after the account; see historyPrefix.
func (r *Reaper) Parameters(ctx context.Context, account string) ([]ParameterRef, error) {
	out, orphans, err := r.inventory(ctx, account)
	if err != nil {
		return nil, err
	}
	for region := range orphans {
		out = append(out, ParameterRef{Region: region})
	}
	return out, nil
}

// inventory lists the account's parameters, and per Region the IDs that own
// version records but no parameter: what a crash or a failed purge left.
func (r *Reaper) inventory(ctx context.Context, account string) ([]ParameterRef, map[string]map[string]bool, error) {
	// Version keys first: a parameter created between the reads is then listed
	// rather than taken for an orphan.
	kv, err := r.store.versions.KV(ctx)
	if err != nil {
		return nil, nil, storeErr(err)
	}
	lister, err := kv.ListKeysFiltered(ctx, "v."+account+".>")
	if err != nil {
		return nil, nil, storeErr(err)
	}
	orphans := map[string]map[string]bool{}
	for key := range lister.Keys() {
		parts := strings.Split(key, ".")
		if len(parts) != 5 {
			return nil, nil, fmt.Errorf("%w: unexpected version key %s", ErrUnavailable, key)
		}
		if orphans[parts[2]] == nil {
			orphans[parts[2]] = map[string]bool{}
		}
		orphans[parts[2]][parts[3]] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, storeErr(err)
	}
	items, _, err := r.store.histories.Snapshot(ctx, "p."+account+".>")
	if err != nil {
		return nil, nil, storeErr(err)
	}
	refs := make([]ParameterRef, 0, len(items))
	for _, item := range items {
		region, _, _ := strings.Cut(strings.TrimPrefix(item.Key, "p."+account+"."), ".")
		refs = append(refs, ParameterRef{Region: region, Name: item.Value.Name})
		delete(orphans[region], item.Value.ID)
	}
	maps.DeleteFunc(orphans, func(_ string, ids map[string]bool) bool { return len(ids) == 0 })
	return refs, orphans, nil
}

// Delete removes what a ParameterRef names and, unlike Store.Delete, waits for
// the version records to go, so a teardown never reports done before they are.
func (r *Reaper) Delete(ctx context.Context, account, region, name string) error {
	if name == "" {
		_, orphans, err := r.inventory(ctx, account)
		if err != nil {
			return err
		}
		for id := range orphans[region] {
			if err := r.store.purge(ctx, versionPrefix(account, region, id)+">"); err != nil {
				return storeErr(err)
			}
		}
		return nil
	}
	id, err := r.store.claim(ctx, account, region, name)
	if err != nil {
		return err
	}
	return storeErrOrNil(r.store.purge(ctx, versionPrefix(account, region, id)+">"))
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
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_AddTagsToResource.html.
func (s *Store) AddTags(ctx context.Context, account, region, name string, tags []Tag) error {
	if err := checkTagWrite(tags); err != nil {
		return err
	}
	err := s.histories.Mutate(ctx, historyKey(account, region, name), func(h *history) (bool, error) {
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
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_RemoveTagsFromResource.html.
func (s *Store) RemoveTags(ctx context.Context, account, region, name string, keys []string) error {
	if err := CheckTagKeys(keys); err != nil {
		return err
	}
	err := s.histories.Mutate(ctx, historyKey(account, region, name), func(h *history) (bool, error) {
		before := len(h.Tags)
		maps.DeleteFunc(h.Tags, func(k, _ string) bool { return slices.Contains(keys, k) })
		return len(h.Tags) != before, nil
	})
	if errors.Is(err, kvstore.ErrNotFound) {
		return ErrParameterNotFound
	}
	return storeErrOrNil(err)
}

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
