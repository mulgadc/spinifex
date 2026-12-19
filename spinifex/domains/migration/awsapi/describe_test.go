package awsapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedJobs serves describe calls and counts the reads that they make.
type pagedJobs struct {
	awsapi.Jobs

	gets, fullReads, pages int
}

// GetMapPage reads the resource map, which polling must not do.
func (j *pagedJobs) GetMapPage(context.Context, string, string, int) (*run.MapPage, error) {
	j.fullReads++
	return nil, run.ErrNotFound
}

func (j *pagedJobs) GetAssessmentStatus(_ context.Context, _, id string) (*run.AssessmentStatus, error) {
	j.gets++
	return &run.AssessmentStatus{Assessment: run.Assessment{AssessmentID: id, Status: run.StatusSucceeded}}, nil
}

func (j *pagedJobs) PageAssessments(_ context.Context, _, after string, limit int) ([]run.AssessmentStatus, string, error) {
	j.pages++
	if after == "" {
		return []run.AssessmentStatus{{Assessment: run.Assessment{AssessmentID: "asmt-1"}}}, "asmt-1", nil
	}
	return []run.AssessmentStatus{{Assessment: run.Assessment{AssessmentID: "asmt-2"}}}, "", nil
}

func describe(t *testing.T, j awsapi.Jobs, body string) (map[string]any, error) {
	t.Helper()
	return call(t, j, "DescribeAssessments", body)
}

func call(t *testing.T, j awsapi.Jobs, action, body string) (map[string]any, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
	w := httptest.NewRecorder()
	err := awsapi.NewRegistration(awsapi.Deps{Connections: &fakeConnections{}, Jobs: j, Ready: readyNow}).Dispatch(w, dispatch.Invocation{
		Request: r, AccountID: "000000000001", Service: awsapi.ServiceName, Region: "ap-southeast-2",
		Authorize: func(string, string, []string, iampolicy.ConditionKeys) error { return nil },
	})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out, nil
}

// A describe of named IDs reads only those records.
func TestDescribeAssessmentsByIDReadsOnlyThoseRecords(t *testing.T) {
	j := &pagedJobs{}
	out, err := describe(t, j, `{"AssessmentIds":["asmt-9"]}`)
	require.NoError(t, err)
	assert.Equal(t, 1, j.gets)
	assert.Equal(t, 0, j.fullReads, "polling reads the status record, not the resource map")
	assert.Equal(t, 0, j.pages, "no list of the account's records")
	assert.Len(t, out["Assessments"], 1)
	assert.NotContains(t, out, "NextToken")
}

func TestDescribeAssessmentsPages(t *testing.T) {
	j := &pagedJobs{}
	out, err := describe(t, j, `{}`)
	require.NoError(t, err)
	assert.Equal(t, "asmt-1", out["NextToken"])
	out, err = describe(t, j, `{"NextToken":"asmt-1"}`)
	require.NoError(t, err)
	assert.NotContains(t, out, "NextToken")
	assert.Equal(t, 2, j.pages)

	_, err = describe(t, j, `{"MaxResults":101}`)
	assert.ErrorContains(t, err, "MaxResults")
}

// pagedResults serves the pages of a three-page map and counts the reads.
type pagedResults struct {
	awsapi.Jobs

	read []int
}

func (p *pagedResults) GetAssessmentStatus(_ context.Context, _, id string) (*run.AssessmentStatus, error) {
	return &run.AssessmentStatus{Assessment: run.Assessment{AssessmentID: id, Region: "ap-southeast-2", MapPages: 3}}, nil
}

func (p *pagedResults) GetMapPage(_ context.Context, _, _ string, n int) (*run.MapPage, error) {
	p.read = append(p.read, n)
	return &run.MapPage{Pages: 3, Resources: []discover.Resource{
		{AwsID: fmt.Sprintf("i-%d", n), Kind: discover.KindInstance, Status: discover.StatusSupported},
		{AwsID: fmt.Sprintf("i-x%d", n), Kind: discover.KindInstance, Status: discover.StatusNotSupported},
	}}, nil
}

// Each results request reads one page object, and the pages chain through NextToken.
func TestGetAssessmentResultsReadsOnePagePerRequest(t *testing.T) {
	p := &pagedResults{}
	var ids []any
	token := ""
	for {
		body := `{"AssessmentId":"asmt-1","Filter":"supported"}`
		if token != "" {
			body = `{"AssessmentId":"asmt-1","Filter":"supported","NextToken":"` + token + `"}`
		}
		out, err := call(t, p, "GetAssessmentResults", body)
		require.NoError(t, err)
		for _, r := range out["Resources"].([]any) {
			ids = append(ids, r.(map[string]any)["AwsId"])
		}
		next, _ := out["NextToken"].(string)
		if next == "" {
			break
		}
		token = next
	}
	assert.Equal(t, []int{0, 1, 2}, p.read, "one page object for each request")
	assert.Equal(t, []any{"i-0", "i-1", "i-2"}, ids)

	_, err := call(t, p, "GetAssessmentResults", `{"AssessmentId":"asmt-1","NextToken":"3"}`)
	assert.ErrorContains(t, err, "NextToken")
}

// partedFile serves a file in two parts.
type partedFile struct {
	awsapi.Jobs

	names, tokens []string
}

func (f *partedFile) ReadProjectFile(_ context.Context, _, _, name, token string) (*run.FilePart, error) {
	f.names, f.tokens = append(f.names, name), append(f.tokens, token)
	if name == "missing.tf" {
		return nil, fmt.Errorf("%w: no file", run.ErrNotFound)
	}
	if token == "" {
		return &run.FilePart{Body: []byte("first"), Size: 11, Next: "5:etag"}, nil
	}
	return &run.FilePart{Body: []byte(" part"), Size: 11}, nil
}

// A download of project.zip reads the stored archive in parts.
func TestGetMigrationFileServesTheStoredArchiveInParts(t *testing.T) {
	f := &partedFile{}
	out, err := call(t, f, "GetMigrationFile", `{"MigrationId":"mig-1","FileName":"project.zip"}`)
	require.NoError(t, err)
	assert.Equal(t, "spinifex-migration-mig-1.zip", out["FileName"])
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("first")), out["Body"])
	assert.InDelta(t, 11, out["ContentLength"], 0)
	assert.Equal(t, "5:etag", out["NextToken"])

	out, err = call(t, f, "GetMigrationFile", `{"MigrationId":"mig-1","FileName":"project.zip","NextToken":"5:etag"}`)
	require.NoError(t, err)
	assert.NotContains(t, out, "NextToken")
	assert.Equal(t, []string{"project.zip", "project.zip"}, f.names)
	assert.Equal(t, []string{"", "5:etag"}, f.tokens)

	_, err = call(t, f, "GetMigrationFile", `{"MigrationId":"mig-1","FileName":"missing.tf"}`)
	assert.ErrorContains(t, err, "no file missing.tf")
}

// resultsJobs serves one results page for each token.
type resultsJobs struct {
	awsapi.Jobs

	tokens []string
}

func (j *resultsJobs) GetResultsPage(_ context.Context, _, _, token string) (*run.ResultsPage, error) {
	j.tokens = append(j.tokens, token)
	if token == "" {
		return &run.ResultsPage{Pages: 2, Revision: 4, Volumes: []run.VolumeCopy{{Name: "root", Status: run.StatusSucceeded}}, Next: "4.1"}, nil
	}
	return &run.ResultsPage{Pages: 2, Revision: 4, Applied: []run.AppliedResource{{Address: "aws_vpc.main", Kind: "vpc"}}}, nil
}

// GetMigrationResults passes the token through and returns one page in its wire form.
func TestGetMigrationResultsServesOnePagePerRequest(t *testing.T) {
	j := &resultsJobs{}
	out, err := call(t, j, "GetMigrationResults", `{"MigrationId":"mig-1"}`)
	require.NoError(t, err)
	assert.Equal(t, "4.1", out["NextToken"])
	assert.Len(t, out["Volumes"], 1)
	assert.Empty(t, out["Applied"])
	assert.Equal(t, []any{}, out["Log"])

	out, err = call(t, j, "GetMigrationResults", `{"MigrationId":"mig-1","NextToken":"4.1"}`)
	require.NoError(t, err)
	assert.NotContains(t, out, "NextToken")
	assert.Equal(t, "aws_vpc.main", out["Applied"].([]any)[0].(map[string]any)["Address"])
	assert.Equal(t, []string{"", "4.1"}, j.tokens)

	_, err = call(t, j, "GetMigrationResults", `{}`)
	require.Error(t, err)
}
