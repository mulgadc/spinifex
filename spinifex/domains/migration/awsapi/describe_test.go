package awsapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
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

// GetAssessment reads the whole resource map, which polling must not do.
func (j *pagedJobs) GetAssessment(context.Context, string, string) (*run.Assessment, error) {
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
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "SpinifexMigration.DescribeAssessments")
	w := httptest.NewRecorder()
	err := awsapi.NewRegistration(awsapi.Deps{Connections: &fakeConnections{}, Jobs: j}).Dispatch(w, dispatch.Invocation{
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
