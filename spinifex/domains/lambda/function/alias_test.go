//test:in-package — reads and corrupts alias sets in the owner's history bucket by exact key.
package function

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var helloFunctionARN = functionARN(testAccount, testRegion, "hello")

func createAlias(svc *MetaService, t *testing.T, name, version, description string) (*Alias, error) {
	return svc.CreateAlias(t.Context(), &CreateAliasRequest{Region: testRegion, FunctionName: "hello",
		Name: name, FunctionVersion: version, Description: description}, testAccount)
}

func mustAlias(t *testing.T, svc *MetaService, name, version string) *Alias {
	t.Helper()
	a, err := createAlias(svc, t, name, version, "")
	require.NoError(t, err)
	return a
}

func getAlias(svc *MetaService, t *testing.T, name string) (*Alias, error) {
	return svc.GetAlias(t.Context(), &GetAliasRequest{Region: testRegion, FunctionName: "hello", Name: name}, testAccount)
}

func updateAlias(svc *MetaService, t *testing.T, name string, version, description *string, revisionID string) (*Alias, error) {
	return svc.UpdateAlias(t.Context(), &UpdateAliasRequest{Region: testRegion, FunctionName: "hello", Name: name,
		FunctionVersion: version, Description: description, RevisionID: revisionID}, testAccount)
}

func deleteAlias(svc *MetaService, t *testing.T, function, name string) error {
	return svc.DeleteAlias(t.Context(), &DeleteAliasRequest{Region: testRegion, FunctionName: function, Name: name}, testAccount)
}

func listAliases(svc *MetaService, t *testing.T, req ListAliasesRequest) (*ListAliasesResponse, error) {
	req.Region, req.FunctionName = testRegion, "hello"
	if req.MaxItems == 0 {
		req.MaxItems = 50
	}
	return svc.ListAliases(t.Context(), &req, testAccount)
}

func aliasNames(as []Alias) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.Name)
	}
	return out
}

// storedAliases reads functionID's alias set and its revision directly.
func storedAliases(t *testing.T, svc *MetaService, functionID string) (aliasSet, uint64, bool) {
	t.Helper()
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	entry, err := hkv.Get(t.Context(), KVAliasKey(testRegion, functionID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return aliasSet{}, 0, false
	}
	require.NoError(t, err)
	var set aliasSet
	require.NoError(t, json.Unmarshal(entry.Value(), &set))
	return set, entry.Revision(), true
}

func messageOf(err error) string {
	_, m, _ := awserrors.ResolveErrorDetail(err)
	return m
}

func ptr(s string) *string { return &s }

func TestAlias_CreateBindsToTheFunctionID(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	before := mustGet(t, svc, "hello")

	live, err := createAlias(svc, t, "live", "1", "stable")
	require.NoError(t, err)
	assert.Equal(t, Alias{Name: "live", Target: "1", Description: "stable", RevisionID: live.RevisionID}, *live)
	assert.Regexp(t, uuidRE, live.RevisionID)
	beta := mustAlias(t, svc, "beta", "02")
	assert.Equal(t, "2", beta.Target, "a target is stored in decimal")

	set, _, ok := storedAliases(t, svc, "f1")
	require.True(t, ok)
	assert.Equal(t, AliasFormat, set.FormatVersion)
	assert.Equal(t, []string{testAccount, testRegion, "hello", "f1"}, []string{set.AccountID, set.Region, set.FunctionName, set.FunctionID})
	assert.Equal(t, []string{"beta", "live"}, aliasNames(set.Aliases))
	assert.Equal(t, before.Revision, mustGet(t, svc, "hello").Revision, "an alias write leaves the function record unchanged")

	got, err := getAlias(svc, t, "live")
	require.NoError(t, err)
	assert.Equal(t, *live, *got)
	_, err = getAlias(svc, t, "absent")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Cannot find alias arn: "+helloFunctionARN+":absent", messageOf(err))

	_, err = createAlias(svc, t, "live", "2", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	assert.Equal(t, "Alias already exists: "+helloFunctionARN+":live", messageOf(err))
}

func TestAlias_RecreatedNameListsNoAliases(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 1)
	mustAlias(t, svc, "live", "1")
	_, err := svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
	require.NoError(t, err)

	_, err = getAlias(svc, t, "live")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Cannot find alias arn: "+helloFunctionARN+":live", messageOf(err), "an absent function reads as an absent alias")
	_, err = listAliases(svc, t, ListAliasesRequest{})
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Function not found: "+helloFunctionARN, messageOf(err))
	kept, _, ok := storedAliases(t, svc, "f1")
	require.True(t, ok, "deletion leaves the alias set under the deleted function ID")
	assert.Equal(t, []string{"live"}, aliasNames(kept.Aliases))

	serveAs(t, svc, "hello", "f2")
	page, err := listAliases(svc, t, ListAliasesRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Aliases, "a recreated name does not inherit the deleted function's aliases")
	_, err = getAlias(svc, t, "live")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
}

func TestAlias_TargetMustBeAPublishedVersionOfTheFunctionID(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	_, err := createAlias(svc, t, "live", "1", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Function not found: "+helloFunctionARN+":1", messageOf(err), "an absent function names the requested version")

	publishN(t, svc, 1)
	_, err = svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
	require.NoError(t, err)
	got := serveAs(t, svc, "hello", "f2")
	_, err = createAlias(svc, t, "live", "2", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	mustPublish(t, svc, publishReq(got))
	got = reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.Timeout = 30 })
	mustPublish(t, svc, publishReq(got))
	require.Equal(t, uint64(2), mustGet(t, svc, "hello").Record.VersionStart)

	for _, v := range []string{"0", "1", "4", "99999999999999999999999"} {
		_, err := createAlias(svc, t, "live", v, "")
		testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
		assert.Equal(t, "Function not found: "+helloFunctionARN+":"+v, messageOf(err))
	}
	_, err = createAlias(svc, t, "live", "$LATEST.PUBLISHED", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	_, _, ok := storedAliases(t, svc, "f2")
	assert.False(t, ok, "a refused target writes nothing")

	assert.Equal(t, "2", mustAlias(t, svc, "older", "2").Target)
	assert.Equal(t, "3", mustAlias(t, svc, "head", "3").Target)
	_, err = updateAlias(svc, t, "head", ptr("1"), nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	_, err = updateAlias(svc, t, "head", ptr("$LATEST.PUBLISHED"), nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
}

// An alias can target $LATEST with or without published versions, and a
// function with no published version keeps it. $LATEST.PUBLISHED stays
// refused.
func TestAlias_LatestTargetNeedsNoPublishedVersion(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	got := mustServe(t, svc)
	require.Nil(t, got.Record.Published)
	edge := mustAlias(t, svc, "edge", LatestVersion)
	assert.Equal(t, LatestVersion, edge.Target)
	reconfigure(t, svc, got, func(c *Configuration) { c.Timeout = 30 })
	kept, err := getAlias(svc, t, "edge")
	require.NoError(t, err)
	assert.Equal(t, *edge, *kept, "a $LATEST change keeps the alias")
	set, _, _ := storedAliases(t, svc, "f1")
	assert.Equal(t, []Alias{*edge}, set.Aliases)

	_, err = updateAlias(svc, t, "edge", ptr("1"), nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	moved, err := updateAlias(svc, t, "edge", ptr(LatestVersion), ptr("still latest"), "")
	require.NoError(t, err)
	assert.Equal(t, LatestVersion, moved.Target)

	mustPublish(t, svc, publishReq(mustGet(t, svc, "hello")))
	live := mustAlias(t, svc, "live", "1")
	toLatest, err := updateAlias(svc, t, "live", ptr(LatestVersion), nil, "")
	require.NoError(t, err)
	assert.Equal(t, LatestVersion, toLatest.Target)
	back, err := updateAlias(svc, t, "live", ptr("1"), nil, "")
	require.NoError(t, err)
	assert.Equal(t, "1", back.Target)
	assert.NotEqual(t, live.RevisionID, back.RevisionID)
	second := mustAlias(t, svc, "second", LatestVersion)
	assert.Equal(t, LatestVersion, second.Target, "a function with published versions also accepts $LATEST")

	page, err := listAliases(svc, t, ListAliasesRequest{FunctionVersion: LatestVersion})
	require.NoError(t, err)
	assert.Equal(t, []string{"edge", "second"}, aliasNames(page.Aliases))

	before, _, _ := storedAliases(t, svc, "f1")
	_, err = createAlias(svc, t, "next", "$LATEST.PUBLISHED", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	assert.Equal(t, "An alias must name $LATEST or a published version; $LATEST.PUBLISHED is not supported", messageOf(err))
	_, err = updateAlias(svc, t, "edge", ptr("$LATEST.PUBLISHED"), nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	after, _, _ := storedAliases(t, svc, "f1")
	assert.Equal(t, before, after, "a refused target writes nothing")
}

func TestAlias_InRangeTargetNeedsItsArchive(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, svc *MetaService, key string){
		"missing": func(t *testing.T, svc *MetaService, key string) {
			hkv, err := svc.history(t.Context(), testAccount)
			require.NoError(t, err)
			require.NoError(t, hkv.Purge(t.Context(), key))
		},
		"unreadable": func(t *testing.T, svc *MetaService, key string) {
			putHistory(t, svc, key, "{")
		},
		"another number": func(t *testing.T, svc *MetaService, key string) {
			v, ok := archived(t, svc, "f1", 1)
			require.True(t, ok)
			v.Version = 2
			putHistory(t, svc, key, v)
		},
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 3)
			corrupt(t, svc, KVVersionKey(testRegion, "f1", 1))
			_, err := createAlias(svc, t, "live", "1", "")
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			head := mustAlias(t, svc, "head", "3")
			_, err = updateAlias(svc, t, "head", ptr("1"), nil, "")
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			got, err := getAlias(svc, t, "head")
			require.NoError(t, err)
			assert.Equal(t, *head, *got, "a refused target changes nothing")
		})
	}
}

func TestAlias_ConcurrentCreatesOfOneNameAcceptOne(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() { _, errs[i] = createAlias(svc, t, "live", strconv.Itoa(1+i%2), "") })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
	}
	assert.Equal(t, 1, won)
	set, _, ok := storedAliases(t, svc, "f1")
	require.True(t, ok)
	assert.Equal(t, []string{"live"}, aliasNames(set.Aliases))
}

func TestAlias_ConcurrentUpdates(t *testing.T) {
	t.Parallel()
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprintf("pinned=%v", pinned), func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 1)
			first := mustAlias(t, svc, "live", "1")
			revision := ""
			if pinned {
				revision = first.RevisionID
			}
			const n = 8
			var wg sync.WaitGroup
			out := make([]*Alias, n)
			errs := make([]error, n)
			for i := range n {
				wg.Go(func() { out[i], errs[i] = updateAlias(svc, t, "live", nil, ptr(fmt.Sprint("d", i)), revision) })
			}
			wg.Wait()
			seen := map[string]bool{}
			for i, err := range errs {
				if err != nil {
					code, _ := awserrors.ResolveErrorCode(err)
					assert.Contains(t, []string{awserrors.ErrorResourceConflictException, awserrors.ErrorPreconditionFailedException}, code)
					continue
				}
				assert.False(t, seen[out[i].RevisionID], "each update returns its own revision")
				seen[out[i].RevisionID] = true
			}
			if pinned {
				assert.Len(t, seen, 1, "one update wins the pinned revision")
			} else {
				assert.NotEmpty(t, seen)
			}
			final, err := getAlias(svc, t, "live")
			require.NoError(t, err)
			assert.True(t, seen[final.RevisionID], "the stored alias is one an update returned")
		})
	}
}

func TestAlias_UpdateKeepsOmittedMembersAndRevisesEachTime(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	a, err := createAlias(svc, t, "live", "1", "stable")
	require.NoError(t, err)

	same, err := updateAlias(svc, t, "live", nil, nil, "")
	require.NoError(t, err)
	assert.NotEqual(t, a.RevisionID, same.RevisionID, "an update with no change still revises")
	assert.Regexp(t, uuidRE, same.RevisionID)
	assert.Equal(t, "1", same.Target)
	assert.Equal(t, "stable", same.Description)

	moved, err := updateAlias(svc, t, "live", ptr("2"), nil, same.RevisionID)
	require.NoError(t, err)
	assert.Equal(t, "2", moved.Target)
	assert.Equal(t, "stable", moved.Description, "an omitted description is kept")
	described, err := updateAlias(svc, t, "live", nil, ptr(""), "")
	require.NoError(t, err)
	assert.Equal(t, "2", described.Target, "an omitted target is kept")
	assert.Empty(t, described.Description)

	_, err = updateAlias(svc, t, "live", ptr("1"), nil, a.RevisionID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorPreconditionFailedException)
	assert.Equal(t, "The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id", messageOf(err))
	_, err = updateAlias(svc, t, "absent", nil, nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	assert.Equal(t, "Alias not found: "+helloFunctionARN+":absent", messageOf(err))
	_, err = svc.UpdateAlias(t.Context(), &UpdateAliasRequest{Region: testRegion, FunctionName: "gone", Name: "live"}, testAccount)
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
	got, err := getAlias(svc, t, "live")
	require.NoError(t, err)
	assert.Equal(t, *described, *got)
}

func TestAlias_DeleteOfAbsentAliasSetOrFunctionSucceeds(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	require.NoError(t, deleteAlias(svc, t, "gone", "live"), "an absent function")
	publishN(t, svc, 1)
	require.NoError(t, deleteAlias(svc, t, "hello", "live"), "an absent alias set")
	_, _, ok := storedAliases(t, svc, "f1")
	assert.False(t, ok, "deleting from an absent set writes nothing")

	mustAlias(t, svc, "live", "1")
	mustAlias(t, svc, "beta", "1")
	_, rev, _ := storedAliases(t, svc, "f1")
	require.NoError(t, deleteAlias(svc, t, "hello", "absent"), "an absent alias")
	_, after, _ := storedAliases(t, svc, "f1")
	assert.Equal(t, rev, after, "deleting an absent alias writes nothing")
	require.NoError(t, deleteAlias(svc, t, "hello", "live"))
	require.NoError(t, deleteAlias(svc, t, "hello", "live"), "a second delete succeeds")
	set, _, _ := storedAliases(t, svc, "f1")
	assert.Equal(t, []string{"beta"}, aliasNames(set.Aliases))
}

// A create that commits after the function is deleted, or deleted and
// recreated, reports not found and leaves the alias under the old ID.
func TestAlias_CreateRacingAFunctionDeleteIsNotFound(t *testing.T) {
	t.Parallel()
	for _, recreate := range []bool{false, true} {
		t.Run(fmt.Sprintf("recreate=%v", recreate), func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 1)
			_, history := faults(t, svc)
			history.beforeCreate = func(key string) {
				require.Equal(t, KVAliasKey(testRegion, "f1"), key)
				_, err := svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
				require.NoError(t, err)
				if recreate {
					serveAs(t, svc, "hello", "f2")
				}
			}
			_, err := createAlias(svc, t, "live", "1", "")
			testutil.RequireAWSCode(t, err, awserrors.ErrorResourceNotFoundException)
			assert.Equal(t, "Function not found: "+helloFunctionARN, messageOf(err))
			set, _, ok := storedAliases(t, svc, "f1")
			require.True(t, ok)
			assert.Equal(t, []string{"live"}, aliasNames(set.Aliases))
			_, _, ok = storedAliases(t, svc, "f2")
			assert.False(t, ok, "the recreated function has no aliases")
		})
	}
}

func TestAlias_LimitRefusesTheHundredAndFirst(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 1)
	for i := range MaxAliases {
		mustAlias(t, svc, fmt.Sprintf("a%03d", i), "1")
	}
	_, err := createAlias(svc, t, "over", "1", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorAliasLimitExceededException)
	set, _, _ := storedAliases(t, svc, "f1")
	assert.Len(t, set.Aliases, MaxAliases)
	require.NoError(t, deleteAlias(svc, t, "hello", "a000"))
	mustAlias(t, svc, "over", "1")
}

func TestAlias_UnreadableSetIsAServiceFault(t *testing.T) {
	t.Parallel()
	valid := func() aliasSet {
		return aliasSet{FormatVersion: AliasFormat, AccountID: testAccount, Region: testRegion, FunctionName: "hello",
			FunctionID: "f1", Aliases: []Alias{{Name: "beta", Target: "1", RevisionID: "r1"}, {Name: "live", Target: "1", RevisionID: "r2"}}}
	}
	cases := map[string]any{
		"not JSON": "{",
		"format":   func() aliasSet { s := valid(); s.FormatVersion = 2; return s }(),
		"function": func() aliasSet { s := valid(); s.FunctionID = "f9"; return s }(),
		"name":     func() aliasSet { s := valid(); s.FunctionName = "other"; return s }(),
		"account":  func() aliasSet { s := valid(); s.AccountID = "000000000009"; return s }(),
		"unsorted": func() aliasSet { s := valid(); s.Aliases[0], s.Aliases[1] = s.Aliases[1], s.Aliases[0]; return s }(),
		"duplicate": func() aliasSet {
			s := valid()
			s.Aliases[1].Name = "beta"
			return s
		}(),
		"target":   func() aliasSet { s := valid(); s.Aliases[0].Target = "01"; return s }(),
		"revision": func() aliasSet { s := valid(); s.Aliases[0].RevisionID = ""; return s }(),
		"alias":    func() aliasSet { s := valid(); s.Aliases[0].Name = "123"; return s }(),
	}
	for name, stored := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 1)
			putHistory(t, svc, KVAliasKey(testRegion, "f1"), stored)
			_, err := getAlias(svc, t, "beta")
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			_, err = listAliases(svc, t, ListAliasesRequest{})
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			_, err = createAlias(svc, t, "new", "1", "")
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
			testutil.RequireAWSCode(t, deleteAlias(svc, t, "hello", "beta"), awserrors.ErrorServiceException)
		})
	}
}

func TestAlias_LostWriteReplyIsAnError(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 1)
	_, history := faults(t, svc)
	history.loseNext(KVAliasKey(testRegion, "f1"))
	_, err := createAlias(svc, t, "live", "1", "")
	require.ErrorIs(t, err, errLostReply)
	_, coded := awserrors.ResolveErrorCode(err)
	assert.False(t, coded, "a lost reply is not a client error")
	_, err = getAlias(svc, t, "live")
	require.NoError(t, err, "the committed alias is visible")
	_, err = createAlias(svc, t, "live", "1", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
}

func TestAlias_DisabledOwnerRefuses(t *testing.T) {
	t.Parallel()
	svc, _ := newTestService(t)
	mustServe(t, svc)
	_, err := createAlias(svc, t, "live", "1", "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	_, err = getAlias(svc, t, "live")
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	_, err = updateAlias(svc, t, "live", nil, nil, "")
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
	testutil.RequireAWSCode(t, deleteAlias(svc, t, "hello", "live"), awserrors.ErrorServiceException)
	_, err = listAliases(svc, t, ListAliasesRequest{})
	testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
}

// One conflict on the same function ID is retried. The retry rereads the
// alias set, so a concurrent change to another alias is kept.
func TestAlias_RetriesOneConflictOnTheSameFunction(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 1)
	mustAlias(t, svc, "live", "1")
	_, history := faults(t, svc)
	history.beforeUpdate = func(string) { mustAlias(t, svc, "other", "1") }
	_, err := updateAlias(svc, t, "live", nil, ptr("moved"), "")
	require.NoError(t, err)
	set, _, _ := storedAliases(t, svc, "f1")
	assert.Equal(t, []string{"live", "other"}, aliasNames(set.Aliases))
	assert.Equal(t, "moved", set.Aliases[0].Description)
}

// mismatchKV refuses the next mismatches updates with the error a replicated
// bucket returns for a compare-and-swap conflict.
type mismatchKV struct {
	jetstream.KeyValue

	mu         sync.Mutex
	mismatches int
	updates    int
}

func (f *mismatchKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	f.mu.Lock()
	f.updates++
	refuse := f.mismatches > 0
	if refuse {
		f.mismatches--
	}
	f.mu.Unlock()
	if refuse {
		return 0, fmt.Errorf("nats: wrong last sequence: %w", jetstream.ErrKeyRevisionMismatch)
	}
	return f.KeyValue.Update(ctx, key, value, last)
}

// A revision mismatch is a conflict like a wrong last sequence: one is
// retried and a second gives ResourceConflictException.
func TestAlias_RevisionMismatchIsAConflict(t *testing.T) {
	t.Parallel()
	require.NotErrorIs(t, jetstream.ErrKeyRevisionMismatch, jetstream.ErrKeyExists)
	for _, tc := range []struct {
		mismatches int
		conflict   bool
	}{{1, false}, {2, true}} {
		t.Run(strconv.Itoa(tc.mismatches), func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 1)
			mustAlias(t, svc, "live", "1")
			_, history := faults(t, svc)
			kv := &mismatchKV{KeyValue: history, mismatches: tc.mismatches}
			svc.mu.Lock()
			svc.histories[testAccount] = kv
			svc.mu.Unlock()
			_, err := updateAlias(svc, t, "live", nil, ptr("moved"), "")
			assert.Equal(t, 2, kv.updates)
			set, _, _ := storedAliases(t, svc, "f1")
			if tc.conflict {
				testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
				assert.Empty(t, set.Aliases[0].Description)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "moved", set.Aliases[0].Description)
		})
	}
}

// A retry never crosses a recreation: when the name binds a new function ID,
// the mutation stops with its first conflict and leaves the new alias as is.
func TestAlias_RetryStopsWhenTheNameBindsAnotherFunction(t *testing.T) {
	t.Parallel()
	mutations := map[string]func(svc *MetaService, t *testing.T) error{
		"delete": func(svc *MetaService, t *testing.T) error { return deleteAlias(svc, t, "hello", "live") },
		"update": func(svc *MetaService, t *testing.T) error {
			_, err := updateAlias(svc, t, "live", nil, ptr("changed"), "")
			return err
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 1)
			mustAlias(t, svc, "live", "1")
			_, history := faults(t, svc)
			var replacement *Alias
			history.beforeUpdate = func(key string) {
				require.Equal(t, KVAliasKey(testRegion, "f1"), key)
				mustAlias(t, svc, "other", "1")
				_, err := svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
				require.NoError(t, err)
				mustPublish(t, svc, publishReq(serveAs(t, svc, "hello", "f2")))
				replacement = mustAlias(t, svc, "live", "2")
			}
			err := mutate(svc, t)
			testutil.RequireAWSCode(t, err, awserrors.ErrorResourceConflictException)
			got, err := getAlias(svc, t, "live")
			require.NoError(t, err)
			assert.Equal(t, *replacement, *got, "the new function's alias is unchanged")
			old, _, _ := storedAliases(t, svc, "f1")
			assert.Equal(t, []string{"live", "other"}, aliasNames(old.Aliases), "the old set is not written")
		})
	}
}

func TestAlias_ListPagesInNameOrderAndFiltersByVersion(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	for _, a := range [][2]string{{"c", "1"}, {"a", "2"}, {"b", "1"}, {"d", "2"}} {
		mustAlias(t, svc, a[0], a[1])
	}
	page, err := listAliases(svc, t, ListAliasesRequest{MaxItems: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, aliasNames(page.Aliases))
	assert.Equal(t, "b", page.NextMarker)
	page, err = listAliases(svc, t, ListAliasesRequest{MaxItems: 2, Marker: page.NextMarker})
	require.NoError(t, err)
	assert.Equal(t, []string{"c", "d"}, aliasNames(page.Aliases))
	assert.Empty(t, page.NextMarker, "a full last page has no marker")

	page, err = listAliases(svc, t, ListAliasesRequest{FunctionVersion: "01", MaxItems: 1})
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, aliasNames(page.Aliases))
	assert.Equal(t, "b", page.NextMarker)
	page, err = listAliases(svc, t, ListAliasesRequest{FunctionVersion: "1", MaxItems: 1, Marker: "b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"c"}, aliasNames(page.Aliases))
	assert.Empty(t, page.NextMarker)

	for _, req := range []ListAliasesRequest{{MaxItems: -1}, {MaxItems: MaxAliasPage + 1}, {FunctionVersion: "x"}} {
		_, err := listAliases(svc, t, req)
		testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValueException)
	}
}
