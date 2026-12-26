package awsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExemptAccountReportsDefaultsAsAppliedQuotas(t *testing.T) {
	t.Parallel()
	deps := awsapi.Deps{Limits: func(context.Context, string) (*awsapi.Limits, error) {
		return nil, nil
	}}
	for _, tc := range []struct{ service, code string }{
		{"vpc", "L-F678F1CE"},
		{"ec2", "L-0263D0A3"},
	} {
		t.Run(tc.service, func(t *testing.T) {
			t.Parallel()
			input := `{"ServiceCode":"` + tc.service + `","QuotaCode":"` + tc.code + `"}`
			body, err := invoke(t, deps, "GetServiceQuota", input, nil)
			require.NoError(t, err)
			var result struct {
				Quota struct {
					Value int    `json:"Value"`
					ARN   string `json:"QuotaArn"`
					Level string `json:"QuotaAppliedAtLevel"`
				} `json:"Quota"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &result))
			assert.Equal(t, 5, result.Quota.Value)
			assert.Equal(t, "ACCOUNT", result.Quota.Level)
			assert.Equal(t, "arn:aws:servicequotas:"+region+":"+account+":"+tc.service+"/"+tc.code, result.Quota.ARN)
		})
	}
}

func TestAppliedQuotasUseCallerLimits(t *testing.T) {
	t.Parallel()
	deps := awsapi.Deps{Limits: func(_ context.Context, id string) (*awsapi.Limits, error) {
		require.Equal(t, account, id)
		return &awsapi.Limits{VPCs: 0, ElasticIPs: 19}, nil
	}}
	body, err := invoke(t, deps, "GetServiceQuota", vpcRequest, nil)
	require.NoError(t, err)
	assert.Contains(t, body, `"Value":0`)
	body, err = invoke(t, deps, "ListServiceQuotas", `{"ServiceCode":"ec2","QuotaAppliedAtLevel":"ACCOUNT"}`, nil)
	require.NoError(t, err)
	assert.Contains(t, body, `"Value":19`)
	for _, input := range []string{`{"ServiceCode":"vpc","QuotaAppliedAtLevel":"RESOURCE"}`, `{"ServiceCode":"vpc","QuotaCode":"L-00000000"}`} {
		body, err = invoke(t, deps, "ListServiceQuotas", input, nil)
		require.NoError(t, err)
		assert.JSONEq(t, `{"Quotas":[]}`, body)
	}
}

func TestUnlimitedAndUnavailableLimits(t *testing.T) {
	t.Parallel()
	deps := awsapi.Deps{Limits: func(context.Context, string) (*awsapi.Limits, error) {
		return &awsapi.Limits{VPCs: -1}, nil
	}}
	body, err := invoke(t, deps, "ListServiceQuotas", `{"ServiceCode":"vpc"}`, nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"Quotas":[]}`, body)
	_, err = invoke(t, deps, "GetServiceQuota", vpcRequest, nil)
	require.EqualError(t, err, "NoSuchResourceException")
	deps.Limits = func(context.Context, string) (*awsapi.Limits, error) { return nil, errors.New("unavailable") }
	_, err = invoke(t, deps, "GetServiceQuota", vpcRequest, nil)
	require.EqualError(t, err, "ServiceException")
	body, err = invoke(t, deps, "GetAWSDefaultServiceQuota", vpcRequest, nil)
	require.NoError(t, err)
	assert.Contains(t, body, `"Value":5`)
}

func TestQuotaReadFailureLogsAccountAndCause(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	failure := errors.New(awserrors.ErrorBlocked)
	deps := awsapi.Deps{Limits: func(context.Context, string) (*awsapi.Limits, error) {
		return nil, failure
	}}
	_, err := invoke(t, deps, "GetServiceQuota", vpcRequest, nil)
	assert.ErrorIs(t, err, failure)
	assert.Empty(t, logs.String())

	failure = errors.New("decode quota override: malformed record")
	body, err := invoke(t, deps, "ListServiceQuotas", `{"ServiceCode":"ec2"}`, nil)
	require.EqualError(t, err, awserrors.ErrorServiceException)
	assert.Empty(t, body)
	assert.Contains(t, logs.String(), "accountID="+account)
	assert.Contains(t, logs.String(), failure.Error())
}
