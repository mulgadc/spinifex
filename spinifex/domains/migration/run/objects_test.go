package run

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// readCounter records the objects that reads return and their sizes.
type readCounter struct {
	*objectstore.MemoryObjectStore

	keys  []string
	sizes []int
}

func (r *readCounter) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := r.MemoryObjectStore.GetObject(ctx, in)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, err
	}
	r.keys, r.sizes = append(r.keys, aws.StringValue(in.Key)), append(r.sizes, len(body))
	out.Body = io.NopCloser(bytes.NewReader(body))
	return out, nil
}

func (r *readCounter) reset() { r.keys, r.sizes = nil, nil }

func countedStore(t *testing.T) (*Store, *readCounter) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	objs := &readCounter{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	return &Store{KV: kv, Objects: objs, Bucket: "spinifex-platform"}, objs
}

// bigMap is larger than one KV value: resources fill the first pages, and
// the links and findings follow.
func bigMap() *discover.Map {
	m := &discover.Map{Source: discover.Source{Region: "ap-southeast-2", AwsAccountID: "111122223333"}}
	for i := range 3000 {
		m.Resources = append(m.Resources, discover.Resource{AwsID: fmt.Sprintf("i-%08d", i), Kind: discover.KindInstance,
			Name: strings.Repeat("n", 200), Status: discover.StatusSupported, Differences: []string{strings.Repeat("d", 200)}})
	}
	for i := range 500 {
		m.Links = append(m.Links, discover.Link{From: fmt.Sprintf("i-%08d", i), To: "vpc-1", Type: "in"})
	}
	m.Findings = []discover.Finding{{Call: "ec2:DescribeInstances", Error: "throttled"}}
	return m
}

func TestAssessmentMapLargerThanAKVValueIsStoredInPages(t *testing.T) {
	t.Parallel()
	st, objs := countedStore(t)
	ctx := t.Context()
	m := bigMap()
	a := &Assessment{AssessmentID: "asmt-big", AccountID: testAccount, Region: "ap-southeast-2", Status: StatusSucceeded,
		Stage: StageComplete, Map: m, Summary: &discover.Summary{Verdict: discover.VerdictReady}}

	require.NoError(t, st.PutAssessment(ctx, a))

	rec, err := st.KV.Get(ctx, assessmentKey(testAccount, "asmt-big"))
	require.NoError(t, err)
	assert.Less(t, len(rec.Value()), 4<<10, "the KV record holds no map")
	status, err := st.GetAssessmentStatus(ctx, testAccount, "asmt-big")
	require.NoError(t, err)
	require.Greater(t, status.MapPages, 4, "the map is above 1 MiB")

	got, err := st.GetAssessment(ctx, testAccount, "asmt-big")
	require.NoError(t, err)
	assert.Equal(t, m, got.Map)

	objs.reset()
	var sawLinks, sawFindings bool
	for n := range status.MapPages {
		p, err := st.GetMapPage(ctx, testAccount, "asmt-big", n)
		require.NoError(t, err)
		assert.Equal(t, status.MapPages, p.Pages)
		assert.Equal(t, n == 0, p.Source != nil, "only page 0 holds the source")
		if n == 0 {
			assert.Empty(t, p.Links, "page 0 is full of resources")
		}
		sawLinks, sawFindings = sawLinks || len(p.Links) > 0, sawFindings || len(p.Findings) > 0
	}
	assert.True(t, sawLinks)
	assert.True(t, sawFindings)
	require.Len(t, objs.sizes, status.MapPages, "one object read for each page")
	for _, size := range objs.sizes {
		assert.LessOrEqual(t, size, maxMapPage)
	}
}

func TestAssessmentEntryAboveTheLimitFails(t *testing.T) {
	t.Parallel()
	st, _ := countedStore(t)
	m := &discover.Map{Resources: []discover.Resource{{AwsID: "i-huge", Kind: discover.KindInstance, Evidence: []string{strings.Repeat("x", maxMapEntry)}}}}

	err := st.PutAssessment(t.Context(), &Assessment{AssessmentID: "asmt-1", AccountID: testAccount, Map: m, Summary: &discover.Summary{}})

	require.ErrorContains(t, err, "resource i-huge")
	_, err = st.GetAssessmentStatus(t.Context(), testAccount, "asmt-1")
	require.ErrorIs(t, err, ErrNotFound, "no record says the assessment is complete")
}

// A 5 MiB archive is read in parts of at most 1 MiB, and the joined parts
// equal the archive.
func TestProjectFileIsReadInRangedParts(t *testing.T) {
	t.Parallel()
	st, objs := countedStore(t)
	ctx := t.Context()
	big := make([]byte, 5<<20)
	_, err := rand.Read(big)
	require.NoError(t, err)
	require.NoError(t, st.PutProject(ctx, testAccount, "mig-1", map[string][]byte{"main.tf": big, "user-data/web.sh": []byte("#!/bin/sh")}))

	objs.reset()
	small, err := st.ReadProjectFile(ctx, testAccount, "mig-1", "user-data/web.sh", "")
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh", string(small.Body))
	assert.Empty(t, small.Next)
	assert.Equal(t, []string{projectFileKey(testAccount, "mig-1", "user-data/web.sh")}, objs.keys, "one file reads one object")

	objs.reset()
	var joined []byte
	token, parts := "", 0
	for {
		part, err := st.ReadProjectFile(ctx, testAccount, "mig-1", "main.tf", token)
		require.NoError(t, err)
		assert.Equal(t, int64(len(big)), part.Size)
		joined, parts = append(joined, part.Body...), parts+1
		if part.Next == "" {
			break
		}
		token = part.Next
	}
	assert.Equal(t, big, joined)
	assert.Equal(t, 5, parts)
	for _, size := range objs.sizes {
		assert.LessOrEqual(t, size, maxFilePart, "each request reads at most 1 MiB")
	}

	_, err = st.ReadProjectFile(ctx, testAccount, "mig-1", "main.tf", fmt.Sprintf("%d:%s", len(big), strings.Split(token, ":")[1]))
	require.ErrorIs(t, err, ErrRefused, "a token past the end")

	require.NoError(t, st.PutProject(ctx, testAccount, "mig-1", map[string][]byte{"main.tf": []byte("new")}))
	_, err = st.ReadProjectFile(ctx, testAccount, "mig-1", "main.tf", token)
	require.ErrorIs(t, err, ErrRefused, "a token of an earlier version of the file")
}
