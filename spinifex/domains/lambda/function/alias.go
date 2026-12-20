package function

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
)

// AliasFormat is the layout of an alias set.
const AliasFormat = 1

// MaxAliases is the most aliases one function ID keeps.
const MaxAliases = 100

// MaxAliasDescription is the longest alias description, in characters.
const MaxAliasDescription = 256

const kvAliasKeyPrefix = "alias."

// LatestVersion names the unpublished configuration of a function.
const LatestVersion = "$LATEST"

var (
	aliasNameRE    = regexp.MustCompile(`^[a-zA-Z0-9-_]{1,128}$`)
	aliasDigitsRE  = regexp.MustCompile(`^[0-9]+$`)
	aliasVersionRE = regexp.MustCompile(`^(\$LATEST(\.PUBLISHED)?|[0-9]+)$`)
)

// KVAliasKey returns the history key of one function ID's alias set.
func KVAliasKey(region, functionID string) string {
	return kvAliasKeyPrefix + region + "." + functionID
}

// ValidAliasName reports whether name is an alias name: 1 to 128 of
// [a-zA-Z0-9-_], and not digits only.
func ValidAliasName(name string) bool {
	return aliasNameRE.MatchString(name) && !aliasDigitsRE.MatchString(name)
}

// ValidAliasVersion reports whether v has the syntax of an alias target.
func ValidAliasVersion(v string) bool {
	return len(v) <= 1024 && aliasVersionRE.MatchString(v)
}

// Alias is one named reference to a published version. Target is the
// version number in decimal; RevisionID is the alias's response revision.
type Alias struct {
	Name        string `json:"name"`
	Target      string `json:"target"`
	Description string `json:"description,omitempty"`
	RevisionID  string `json:"revisionId"`
}

// aliasSet holds every alias of one function ID, sorted by name.
type aliasSet struct {
	FormatVersion int     `json:"formatVersion"`
	AccountID     string  `json:"accountId"`
	Region        string  `json:"region"`
	FunctionName  string  `json:"functionName"`
	FunctionID    string  `json:"functionId"`
	Aliases       []Alias `json:"aliases"`
}

func (a *aliasSet) find(name string) (int, bool) {
	return slices.BinarySearchFunc(a.Aliases, name, func(x Alias, n string) int { return strings.Compare(x.Name, n) })
}

// CreateAliasRequest names a new alias of the function bound to FunctionName.
type CreateAliasRequest struct {
	Region          string `json:"region"`
	FunctionName    string `json:"functionName"`
	Name            string `json:"name"`
	FunctionVersion string `json:"functionVersion"`
	Description     string `json:"description,omitempty"`
}

// GetAliasRequest reads one alias.
type GetAliasRequest struct {
	Region       string `json:"region"`
	FunctionName string `json:"functionName"`
	Name         string `json:"name"`
}

// UpdateAliasRequest changes one alias. A nil member keeps its value; a
// non-empty RevisionID must equal the alias's current one.
type UpdateAliasRequest struct {
	Region          string  `json:"region"`
	FunctionName    string  `json:"functionName"`
	Name            string  `json:"name"`
	FunctionVersion *string `json:"functionVersion,omitempty"`
	Description     *string `json:"description,omitempty"`
	RevisionID      string  `json:"revisionId,omitempty"`
}

// DeleteAliasRequest removes one alias.
type DeleteAliasRequest struct {
	Region       string `json:"region"`
	FunctionName string `json:"functionName"`
	Name         string `json:"name"`
}

func functionARN(accountID, region, name string) string {
	return arn.FormatLambdaFunction(region, accountID, name)
}

func aliasARN(accountID, region, name, alias string) string {
	return functionARN(accountID, region, name) + ":" + alias
}

func functionNotFound(accountID, region, name string) error {
	return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "Function not found: %s", functionARN(accountID, region, name))
}

func incompleteAlias() error {
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValueException, "alias request is incomplete")
}

// newAliasRevision returns a random revision in UUID form.
func newAliasRevision() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// aliasStores returns the function and history buckets once the owner is
// enabled for versions; aliases share that gate.
func (s *MetaService) aliasStores(ctx context.Context, accountID string) (jetstream.KeyValue, jetstream.KeyValue, error) {
	if s.versionPin() == "" {
		return nil, nil, historyFault("function aliases are not available")
	}
	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	hkv, err := s.history(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	return kv, hkv, nil
}

// boundRecord reads the record name binds, or ErrNotFound.
func boundRecord(ctx context.Context, kv jetstream.KeyValue, accountID, region, name string) (Record, error) {
	entry, err := kv.Get(ctx, KVFunctionKey(region, name))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, fmt.Errorf("lambda: get function record: %w", err)
	}
	rec, err := decode(entry.Value())
	if err != nil {
		return Record{}, err
	}
	if !rec.identifies(accountID, region, name) || !idRE.MatchString(rec.FunctionID) {
		return Record{}, historyFault("function record does not match its key")
	}
	if rec.Published != nil && !rec.Published.belongsTo(rec) {
		return Record{}, historyFault("function version is incomplete")
	}
	return rec, nil
}

// readAliases returns rec's alias set and its revision; an absent set is
// empty at revision 0. An unreadable set is a service fault, never absence.
func readAliases(ctx context.Context, hkv jetstream.KeyValue, rec Record) (aliasSet, uint64, error) {
	empty := aliasSet{FormatVersion: AliasFormat, AccountID: rec.AccountID, Region: rec.Region,
		FunctionName: rec.FunctionName, FunctionID: rec.FunctionID}
	entry, err := hkv.Get(ctx, KVAliasKey(rec.Region, rec.FunctionID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return empty, 0, nil
	}
	if err != nil {
		return aliasSet{}, 0, fmt.Errorf("lambda: read function aliases: %w", err)
	}
	var set aliasSet
	if json.Unmarshal(entry.Value(), &set) != nil || set.FormatVersion != AliasFormat ||
		set.AccountID != rec.AccountID || set.Region != rec.Region ||
		set.FunctionName != rec.FunctionName || set.FunctionID != rec.FunctionID {
		return aliasSet{}, 0, historyFault("function alias set is unreadable")
	}
	for i, a := range set.Aliases {
		if !ValidAliasName(a.Name) || !storedTarget(a.Target) || a.RevisionID == "" ||
			utf8.RuneCountInString(a.Description) > MaxAliasDescription ||
			(i > 0 && set.Aliases[i-1].Name >= a.Name) {
			return aliasSet{}, 0, historyFault("function alias set is unreadable")
		}
	}
	return set, entry.Revision(), nil
}

func storedTarget(t string) bool {
	if t == LatestVersion {
		return true
	}
	n, err := strconv.ParseUint(t, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == t
}

// writeAliases stores set by one create at revision 0, else one
// compare-and-swap at rev. casConflict marks a definite conflict.
func writeAliases(ctx context.Context, hkv jetstream.KeyValue, set aliasSet, rev uint64) error {
	data, err := json.Marshal(set)
	if err != nil {
		return err
	}
	key := KVAliasKey(set.Region, set.FunctionID)
	if rev == 0 {
		_, err = hkv.Create(ctx, key, data)
	} else {
		_, err = hkv.Update(ctx, key, data, rev)
	}
	return err
}

// casConflict reports a create or compare-and-swap the server refused: the
// write did not apply.
func casConflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch)
}

// resolveTarget checks that v is $LATEST or names a published version of
// rec, and returns it with a version in decimal. A version below the head
// must have a readable archive.
func resolveTarget(ctx context.Context, hkv jetstream.KeyValue, rec Record, accountID, v string) (string, error) {
	if !ValidAliasVersion(v) {
		return "", incompleteAlias()
	}
	if v == LatestVersion {
		return LatestVersion, nil
	}
	if strings.HasPrefix(v, LatestVersion) {
		return "", awserrors.Errorf(awserrors.ErrorInvalidParameterValueException,
			"An alias must name $LATEST or a published version; %s is not supported", v)
	}
	missing := awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "Function not found: %s:%s",
		functionARN(accountID, rec.Region, rec.FunctionName), v)
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || rec.Published == nil || n < rec.VersionStart || n > rec.Published.Version {
		return "", missing
	}
	if n < rec.Published.Version {
		if _, err := readArchived(ctx, hkv, rec, n); err != nil {
			return "", err
		}
	}
	return strconv.FormatUint(n, 10), nil
}

// aliasChange is one alias mutation. check runs against the bound record
// before the alias set is read; apply changes the set and reports whether
// it must be written.
type aliasChange struct {
	absent func() error
	check  func(rec Record, hkv jetstream.KeyValue) error
	apply  func(set *aliasSet) (Alias, bool, error)
	rebind bool
}

// mutateAliases applies c by one write on the alias set of the function ID
// read first. One definite conflict rereads and retries; the retry stops
// with that conflict when name binds another function ID.
func (s *MetaService) mutateAliases(ctx context.Context, accountID, region, name string, c aliasChange) (Alias, error) {
	kv, hkv, err := s.aliasStores(ctx, accountID)
	if err != nil {
		return Alias{}, err
	}
	var functionID string
	var first error
	for attempt := 0; ; attempt++ {
		rec, err := boundRecord(ctx, kv, accountID, region, name)
		if errors.Is(err, ErrNotFound) {
			if first != nil {
				return Alias{}, first
			}
			return Alias{}, c.absent()
		}
		if err != nil {
			return Alias{}, err
		}
		if attempt == 0 {
			functionID = rec.FunctionID
		} else if rec.FunctionID != functionID {
			return Alias{}, first
		}
		if c.check != nil {
			if err := c.check(rec, hkv); err != nil {
				return Alias{}, err
			}
		}
		set, rev, err := readAliases(ctx, hkv, rec)
		if err != nil {
			return Alias{}, err
		}
		out, write, err := c.apply(&set)
		if err != nil || !write {
			return out, err
		}
		err = writeAliases(ctx, hkv, set, rev)
		if casConflict(err) {
			if attempt > 0 {
				return Alias{}, conflict("Alias was modified by another request: %s", name)
			}
			first = conflict("Alias was modified by another request: %s", name)
			continue
		}
		if err != nil {
			return Alias{}, fmt.Errorf("lambda: write function aliases: %w", err)
		}
		if c.rebind {
			now, err := boundRecord(ctx, kv, accountID, region, name)
			if errors.Is(err, ErrNotFound) || (err == nil && now.FunctionID != functionID) {
				return Alias{}, functionNotFound(accountID, region, name)
			}
			if err != nil {
				return Alias{}, err
			}
		}
		return out, nil
	}
}

func validAliasTarget(region, functionName, name, accountID string) error {
	if !regionRE.MatchString(region) {
		return badRegion()
	}
	if !ValidName(functionName) || !ValidAliasName(name) || accountID == "" {
		return incompleteAlias()
	}
	return nil
}

// CreateAlias adds an alias to $LATEST or a published version of the
// function that FunctionName binds.
func (s *MetaService) CreateAlias(ctx context.Context, req *CreateAliasRequest, accountID string) (*Alias, error) {
	if err := validAliasTarget(req.Region, req.FunctionName, req.Name, accountID); err != nil {
		return nil, err
	}
	if !ValidAliasVersion(req.FunctionVersion) || utf8.RuneCountInString(req.Description) > MaxAliasDescription {
		return nil, incompleteAlias()
	}
	var target string
	out, err := s.mutateAliases(ctx, accountID, req.Region, req.FunctionName, aliasChange{
		absent: func() error {
			return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "Function not found: %s:%s",
				functionARN(accountID, req.Region, req.FunctionName), req.FunctionVersion)
		},
		check: func(rec Record, hkv jetstream.KeyValue) (err error) {
			target, err = resolveTarget(ctx, hkv, rec, accountID, req.FunctionVersion)
			return err
		},
		apply: func(set *aliasSet) (Alias, bool, error) {
			i, found := set.find(req.Name)
			if found {
				return Alias{}, false, awserrors.Errorf(awserrors.ErrorResourceConflictException, "Alias already exists: %s",
					aliasARN(accountID, req.Region, req.FunctionName, req.Name))
			}
			if len(set.Aliases) >= MaxAliases {
				return Alias{}, false, awserrors.Errorf(awserrors.ErrorAliasLimitExceededException,
					"The function %s has the maximum of %d aliases", req.FunctionName, MaxAliases)
			}
			revisionID, err := newAliasRevision()
			if err != nil {
				return Alias{}, false, err
			}
			a := Alias{Name: req.Name, Target: target, Description: req.Description, RevisionID: revisionID}
			set.Aliases = slices.Insert(set.Aliases, i, a)
			return a, true, nil
		},
		rebind: true,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func aliasRevisionMismatch() error {
	return awserrors.Errorf(awserrors.ErrorPreconditionFailedException,
		"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id")
}

// UpdateAlias changes the target or description of one alias and gives it
// a new revision, also when no member changes.
func (s *MetaService) UpdateAlias(ctx context.Context, req *UpdateAliasRequest, accountID string) (*Alias, error) {
	if err := validAliasTarget(req.Region, req.FunctionName, req.Name, accountID); err != nil {
		return nil, err
	}
	if (req.FunctionVersion != nil && !ValidAliasVersion(*req.FunctionVersion)) ||
		(req.Description != nil && utf8.RuneCountInString(*req.Description) > MaxAliasDescription) {
		return nil, incompleteAlias()
	}
	var target string
	out, err := s.mutateAliases(ctx, accountID, req.Region, req.FunctionName, aliasChange{
		absent: func() error { return functionNotFound(accountID, req.Region, req.FunctionName) },
		check: func(rec Record, hkv jetstream.KeyValue) (err error) {
			if req.FunctionVersion != nil {
				target, err = resolveTarget(ctx, hkv, rec, accountID, *req.FunctionVersion)
			}
			return err
		},
		apply: func(set *aliasSet) (Alias, bool, error) {
			i, found := set.find(req.Name)
			if !found {
				return Alias{}, false, awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "Alias not found: %s",
					aliasARN(accountID, req.Region, req.FunctionName, req.Name))
			}
			a := set.Aliases[i]
			if req.RevisionID != "" && req.RevisionID != a.RevisionID {
				return Alias{}, false, aliasRevisionMismatch()
			}
			if req.FunctionVersion != nil {
				a.Target = target
			}
			if req.Description != nil {
				a.Description = *req.Description
			}
			revisionID, err := newAliasRevision()
			if err != nil {
				return Alias{}, false, err
			}
			a.RevisionID = revisionID
			set.Aliases[i] = a
			return a, true, nil
		},
		rebind: true,
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteAlias removes one alias. An absent alias, alias set or function is
// success.
func (s *MetaService) DeleteAlias(ctx context.Context, req *DeleteAliasRequest, accountID string) error {
	if err := validAliasTarget(req.Region, req.FunctionName, req.Name, accountID); err != nil {
		return err
	}
	_, err := s.mutateAliases(ctx, accountID, req.Region, req.FunctionName, aliasChange{
		absent: func() error { return nil },
		apply: func(set *aliasSet) (Alias, bool, error) {
			i, found := set.find(req.Name)
			if !found {
				return Alias{}, false, nil
			}
			set.Aliases = slices.Delete(set.Aliases, i, i+1)
			return Alias{}, true, nil
		},
	})
	return err
}

// GetAlias reads one alias of the function that FunctionName binds.
func (s *MetaService) GetAlias(ctx context.Context, req *GetAliasRequest, accountID string) (*Alias, error) {
	if err := validAliasTarget(req.Region, req.FunctionName, req.Name, accountID); err != nil {
		return nil, err
	}
	kv, hkv, err := s.aliasStores(ctx, accountID)
	if err != nil {
		return nil, err
	}
	missing := awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "Cannot find alias arn: %s",
		aliasARN(accountID, req.Region, req.FunctionName, req.Name))
	rec, err := boundRecord(ctx, kv, accountID, req.Region, req.FunctionName)
	if errors.Is(err, ErrNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	set, _, err := readAliases(ctx, hkv, rec)
	if err != nil {
		return nil, err
	}
	i, found := set.find(req.Name)
	if !found {
		return nil, missing
	}
	a := set.Aliases[i]
	return &a, nil
}
