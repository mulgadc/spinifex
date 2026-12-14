package ecrregistry

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ecr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errMetaRead = errors.New("meta backend unavailable")

// readFailingStore fails the reads that resolve a manifest or a repository,
// so a backend outage can be told apart from an absent key.
type readFailingStore struct{ ecr.MetaStore }

func (readFailingStore) GetTag(context.Context, string, string, string) (string, error) {
	return "", errMetaRead
}

func (readFailingStore) GetManifestMeta(context.Context, string, string, string) (ecr.ManifestMeta, error) {
	return ecr.ManifestMeta{}, errMetaRead
}

func (readFailingStore) GetRepo(context.Context, string, string) (ecr.RepoMeta, error) {
	return ecr.RepoMeta{}, errMetaRead
}

// TestManifestAndTagReads_AbsentVsFailedRead checks that only an absent key
// answers the OCI not-found codes and that a failed read answers 500.
func TestManifestAndTagReads_AbsentVsFailedRead(t *testing.T) {
	t.Parallel()
	const repo = "team/app"
	dg := digestOf([]byte("absent"))
	cases := []struct {
		method, path, notFoundCode string
	}{
		{http.MethodHead, "/v2/" + repo + "/manifests/v1", ""},
		{http.MethodGet, "/v2/" + repo + "/manifests/v1", "MANIFEST_UNKNOWN"},
		{http.MethodGet, "/v2/" + repo + "/manifests/v1*x", "MANIFEST_UNKNOWN"},
		{http.MethodGet, "/v2/" + repo + "/manifests/" + dg, "MANIFEST_UNKNOWN"},
		{http.MethodGet, "/v2/" + repo + "/tags/list", "NAME_UNKNOWN"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			absent := newTestRegistry(t)
			w := do(absent, tc.method, tc.path, nil, nil)
			assert.Equal(t, http.StatusNotFound, w.Code, "absent key")
			if tc.notFoundCode != "" {
				assertCode(t, w, tc.notFoundCode)
			}

			failing := newTestRegistry(t)
			failing.Meta = readFailingStore{MetaStore: failing.Meta}
			w = do(failing, tc.method, tc.path, nil, nil)
			assert.Equal(t, http.StatusInternalServerError, w.Code, "failed read")
			if tc.method == http.MethodGet {
				assertCode(t, w, "UNKNOWN")
			}
		})
	}
}

// TestGetManifest_FailedTagReadIsNotImageNotFound guards the BatchGetImage
// path: a failed tag read must surface as an error, not as ImageNotFound.
func TestGetManifest_FailedTagReadIsNotImageNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := newTestRegistry(t)
	_, _, _, err := reg.GetManifest(ctx, testAccount, "team/app", "v1", nil)
	require.ErrorIs(t, err, ErrImageNotFound)

	reg.Meta = readFailingStore{MetaStore: reg.Meta}
	_, _, _, err = reg.GetManifest(ctx, testAccount, "team/app", "v1", nil)
	require.ErrorIs(t, err, errMetaRead)
	assert.NotErrorIs(t, err, ErrImageNotFound)
}
