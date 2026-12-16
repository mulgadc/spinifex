//test:in-package — reads and corrupts the owner's history bucket by exact key.
package function

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func versionPage(t *testing.T, svc *MetaService, name, marker string, maxItems int) *ListVersionsResponse {
	t.Helper()
	resp, err := svc.ListVersions(t.Context(), &ListVersionsRequest{Region: testRegion, FunctionName: name,
		Marker: marker, MaxItems: maxItems}, testAccount)
	require.NoError(t, err)
	return resp
}

func listErr(svc *MetaService, t *testing.T, name, marker string) error {
	_, err := svc.ListVersions(t.Context(), &ListVersionsRequest{Region: testRegion, FunctionName: name,
		Marker: marker, MaxItems: 10}, testAccount)
	return err
}

// publishN publishes n versions of hello, changing the timeout before each
// after the first.
func publishN(t *testing.T, svc *MetaService, n int) {
	t.Helper()
	got := mustServe(t, svc)
	for i := range n {
		if i > 0 {
			got = reconfigure(t, svc, got, func(c *Configuration) { c.Timeout = int64(10 + i) })
		}
		mustPublish(t, svc, publishReq(got))
		got = mustGet(t, svc, "hello")
	}
}

func numbers(vs []Version) []uint64 {
	out := make([]uint64, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Version)
	}
	return out
}

func TestListVersions_FirstPageCountsLatest(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	unpublished := mustServe(t, svc)
	page := versionPage(t, svc, "hello", "", 1)
	assert.True(t, page.Latest)
	assert.Empty(t, page.Versions)
	assert.Empty(t, page.NextMarker, "a function with no versions lists only $LATEST")
	assert.Equal(t, unpublished.Revision, page.Revision)

	mustPublish(t, svc, publishReq(unpublished))
	page = versionPage(t, svc, "hello", "", 1)
	assert.True(t, page.Latest)
	assert.Empty(t, page.Versions, "$LATEST fills a one-item page")
	require.NotEmpty(t, page.NextMarker)

	next := versionPage(t, svc, "hello", page.NextMarker, 1)
	assert.False(t, next.Latest)
	assert.Equal(t, []uint64{1}, numbers(next.Versions))
	assert.Empty(t, next.NextMarker)
}

func TestListVersions_PageIsBoundedByFifty(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, MaxVersionPage+1)

	page := versionPage(t, svc, "hello", "", 10000)
	assert.True(t, page.Latest)
	require.Len(t, page.Versions, MaxVersionPage-1)
	assert.Equal(t, uint64(1), page.Versions[0].Version)
	require.NotEmpty(t, page.NextMarker)
	rest := versionPage(t, svc, "hello", page.NextMarker, 10000)
	assert.Equal(t, []uint64{50, 51}, numbers(rest.Versions))
	assert.Empty(t, rest.NextMarker)
}

func TestListVersions_WalkKeepsTheCapturedRangeAcrossAHeadAdvance(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	head2 := *mustGet(t, svc, "hello").Record.Published

	first := versionPage(t, svc, "hello", "", 2)
	assert.Equal(t, []uint64{1}, numbers(first.Versions))
	changed := reconfigure(t, svc, mustGet(t, svc, "hello"), func(c *Configuration) { c.MemorySize = 256 })
	mustPublish(t, svc, publishReq(changed))

	second := versionPage(t, svc, "hello", first.NextMarker, 2)
	assert.Equal(t, []uint64{2}, numbers(second.Versions))
	assert.Equal(t, head2, second.Versions[0], "the captured head is read back from its archive")
	assert.Empty(t, second.NextMarker, "a version published after the first page is outside the walk")
}

func TestListVersions_MarkerIsBoundToTheFunctionAndRange(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 3)
	other := serveAs(t, svc, "other", "o1")
	mustPublish(t, svc, publishReq(other))
	other2 := reconfigure(t, svc, mustGet(t, svc, "other"), func(c *Configuration) { c.Timeout = 30 })
	mustPublish(t, svc, publishReq(other2))

	marker := versionPage(t, svc, "hello", "", 1).NextMarker
	require.NotEmpty(t, marker)
	require.ErrorIs(t, listErr(svc, t, "other", marker), ErrInvalidMarker, "another name's function ID")

	forge := func(change func(m *versionMarker)) string {
		m := versionMarker{FormatVersion: VersionFormat, Action: versionListAction, AccountID: testAccount,
			Region: testRegion, FunctionID: "f1", Upper: 3, Next: 2}
		change(&m)
		s, err := m.encode()
		require.NoError(t, err)
		return s
	}
	require.NoError(t, listErr(svc, t, "hello", forge(func(*versionMarker) {})), "the control marker is accepted")
	bad := map[string]string{
		"garbage":        "not-a-marker",
		"another ID":     forge(func(m *versionMarker) { m.FunctionID = "o1"; m.Upper, m.Next = 2, 1 }),
		"another action": forge(func(m *versionMarker) { m.Action = "ListAliases" }),
		"another format": forge(func(m *versionMarker) { m.FormatVersion = 2 }),
		"another acct":   forge(func(m *versionMarker) { m.AccountID = "000000000009" }),
		"another region": forge(func(m *versionMarker) { m.Region = "us-west-2" }),
		"above the head": forge(func(m *versionMarker) { m.Upper = 4 }),
		"below range":    forge(func(m *versionMarker) { m.Next = 0 }),
		"past the upper": forge(func(m *versionMarker) { m.Next = 4; m.Upper = 3 }),
		"extra field":    base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"o":"ListVersionsByFunction","a":"` + testAccount + `","r":"` + testRegion + `","f":"f1","u":3,"n":2,"x":1}`)),
	}
	for name, m := range bad {
		require.ErrorIs(t, listErr(svc, t, "hello", m), ErrInvalidMarker, name)
	}

	_, err := svc.Delete(t.Context(), deleteReq(mustGet(t, svc, "hello")), testAccount)
	require.NoError(t, err)
	recreated := serveAs(t, svc, "hello", "f2")
	mustPublish(t, svc, publishReq(recreated))
	require.ErrorIs(t, listErr(svc, t, "hello", marker), ErrInvalidMarker, "a marker of the deleted incarnation")
	assert.Equal(t, []uint64{4}, numbers(versionPage(t, svc, "hello", "", 10).Versions))
}

func TestListVersions_MissingOrInvalidArchiveIsAServiceFault(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, svc *MetaService, key string){
		"missing": func(t *testing.T, svc *MetaService, key string) {
			hkv, err := svc.history(t.Context(), testAccount)
			require.NoError(t, err)
			require.NoError(t, hkv.Purge(t.Context(), key))
		},
		"another number": func(t *testing.T, svc *MetaService, key string) {
			v, ok := archived(t, svc, "f1", 1)
			require.True(t, ok)
			v.Version = 2
			putHistory(t, svc, key, v)
		},
		"another function": func(t *testing.T, svc *MetaService, key string) {
			v, ok := archived(t, svc, "f1", 1)
			require.True(t, ok)
			v.FunctionID = "f9"
			putHistory(t, svc, key, v)
		},
		"unreadable": func(t *testing.T, svc *MetaService, key string) {
			hkv, err := svc.history(t.Context(), testAccount)
			require.NoError(t, err)
			_, err = hkv.Put(t.Context(), key, []byte("{"))
			require.NoError(t, err)
		},
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newVersionService(t)
			publishN(t, svc, 2)
			corrupt(t, svc, KVVersionKey(testRegion, "f1", 1))
			_, err := svc.ListVersions(t.Context(), &ListVersionsRequest{Region: testRegion, FunctionName: "hello", MaxItems: 10}, testAccount)
			testutil.RequireAWSCode(t, err, awserrors.ErrorServiceException)
		})
	}
}

func TestListVersions_RefusesAnUnboundOrForeignRecord(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	require.ErrorIs(t, listErr(svc, t, "absent", ""), ErrNotFound)

	got := mustServe(t, svc)
	foreign := got.Record
	foreign.AccountID = "000000000009"
	putRaw(t, svc, "hello", foreign)
	testutil.RequireAWSCode(t, listErr(svc, t, "hello", ""), awserrors.ErrorServiceException)
}

func putHistory(t *testing.T, svc *MetaService, key string, v any) {
	t.Helper()
	hkv, err := svc.history(t.Context(), testAccount)
	require.NoError(t, err)
	data, err := json.Marshal(v)
	require.NoError(t, err)
	_, err = hkv.Put(t.Context(), key, data)
	require.NoError(t, err)
}

// A walk that reaches the largest version number ends without a marker
// instead of wrapping to version 0.
func TestListVersions_EndsAtTheLargestVersionNumber(t *testing.T) {
	t.Parallel()
	svc, _ := newVersionService(t)
	publishN(t, svc, 2)
	rec := mustGet(t, svc, "hello").Record
	older, ok := archived(t, svc, "f1", 1)
	require.True(t, ok)
	older.Version = math.MaxUint64 - 1
	putHistory(t, svc, KVVersionKey(testRegion, "f1", math.MaxUint64-1), older)
	rec.VersionStart, rec.Published.Version = math.MaxUint64-1, math.MaxUint64
	putRaw(t, svc, "hello", rec)

	page := versionPage(t, svc, "hello", "", 10)
	assert.Equal(t, []uint64{math.MaxUint64 - 1, math.MaxUint64}, numbers(page.Versions))
	assert.Empty(t, page.NextMarker)

	var walked []uint64
	page = versionPage(t, svc, "hello", "", 1)
	for steps := 0; page.NextMarker != ""; steps++ {
		require.Less(t, steps, 3, "the walk does not end")
		page = versionPage(t, svc, "hello", page.NextMarker, 1)
		walked = append(walked, numbers(page.Versions)...)
	}
	assert.Equal(t, []uint64{math.MaxUint64 - 1, math.MaxUint64}, walked)
}
