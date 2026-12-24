//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/internal/awsmodel"
	quotasawsapi "github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsdispatch "github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/stretchr/testify/require"
)

func TestServiceQuotasBlockedAccount(t *testing.T) {
	gw := StartGateway(t)
	services := awsdispatch.NewBuilder()
	require.NoError(t, services.Register(quotasawsapi.NewRegistration(quotasawsapi.Deps{
		Limits: func(context.Context, string) (*quotasawsapi.Limits, error) {
			return nil, errors.New(awserrors.ErrorBlocked)
		},
	})))
	gw.Config.Services = services.Build()
	client, err := newRequestSender(gw, awsmodel.ServiceQuotas)
	require.NoError(t, err)
	for _, op := range []string{"GetServiceQuota", "ListServiceQuotas"} {
		input := map[string]any{"ServiceCode": "vpc"}
		if op == "GetServiceQuota" {
			input["QuotaCode"] = "L-F678F1CE"
		}
		result, err := client.send(awsmodel.RequestCase{Operation: op, Input: input})
		require.NoError(t, err)
		require.Equal(t, http.StatusForbidden, result.Status, op)
		require.Equal(t, "Blocked", result.Code, op)
	}
}

// AWS returns different messages for malformed and oversized tokens on all
// three list operations. Exercise the signed gateway so the error envelope
// and message are checked even when the generated request judge abstains.
func TestServiceQuotasAWSValidationErrors(t *testing.T) {
	client, err := newRequestSender(StartGateway(t), awsmodel.ServiceQuotas)
	require.NoError(t, err)
	check := func(t *testing.T, op string, input map[string]any, code, message string) {
		t.Helper()
		result, err := client.send(awsmodel.RequestCase{Operation: op, Input: input})
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, result.Status)
		require.Equal(t, code, result.Code)
		require.Equal(t, message, result.Message)
	}

	const prefix = "1 validation error detected: Value at 'nextToken' failed to satisfy constraint: Member must "
	for _, op := range []string{"ListServices", "ListAWSDefaultServiceQuotas", "ListServiceQuotas"} {
		for _, tc := range []struct{ name, token, constraint string }{
			{"pattern", "!", "satisfy regular expression pattern: ^[a-zA-Z0-9/+]*={0,2}$"},
			{"length", strings.Repeat("A", 2049), "have length less than or equal to 2048"},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				input := map[string]any{"NextToken": tc.token}
				if op != "ListServices" {
					input["ServiceCode"] = "vpc"
				}
				check(t, op, input, "ValidationException", prefix+tc.constraint)
			})
		}
	}
	t.Run("GetServiceQuota/context", func(t *testing.T) {
		check(t, "GetServiceQuota", map[string]any{
			"ServiceCode": "vpc", "QuotaCode": "L-F678F1CE",
			"ContextId": "arn:aws:ec2:ap-southeast-2:123456789012:vpc/vpc-00000000000000000",
		}, "IllegalArgumentException", "The request failed because the context ID you provided is invalid.")
	})
}

// These are the fields returned by the AWS CLI in ap-southeast-2 for the
// two supported quotas. Only the test gateway's account and Region change.
func TestServiceQuotasAWSResponses(t *testing.T) {
	gw := StartGateway(t)
	client, err := newRequestSender(gw, awsmodel.ServiceQuotas)
	require.NoError(t, err)
	read := func(op string, input map[string]any) []byte {
		t.Helper()
		result, body, err := client.exchange(awsmodel.RequestCase{Operation: op, Input: input})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, result.Status, "%s: %s", op, body)
		violations, err := awsmodel.ValidateResponse(awsmodel.ServiceQuotas, op, body)
		require.NoError(t, err)
		require.Empty(t, violations)
		return body
	}
	require.JSONEq(t, `{"Services":[
		{"ServiceCode":"ec2","ServiceName":"Amazon Elastic Compute Cloud (Amazon EC2)"},
		{"ServiceCode":"vpc","ServiceName":"Amazon Virtual Private Cloud (Amazon VPC)"}
	]}`, string(read("ListServices", map[string]any{})))

	for _, tc := range []struct{ service, code, fields string }{
		{"ec2", "L-0263D0A3", `"ServiceName":"Amazon Elastic Compute Cloud (Amazon EC2)",
			"QuotaName":"EC2-VPC Elastic IPs",
			"Description":"The maximum number of Elastic IP addresses that you can allocate for EC2-VPC in this Region."`},
		{"vpc", "L-F678F1CE", `"ServiceName":"Amazon Virtual Private Cloud (Amazon VPC)",
			"QuotaName":"VPCs per Region",
			"UsageMetric":{"MetricNamespace":"AWS/Usage","MetricName":"ResourceCount",
			"MetricDimensions":{"Class":"None","Resource":"VPCsPerRegion","Service":"EC2","Type":"Resource"},
			"MetricStatisticRecommendation":"Maximum"},
			"Period":{"PeriodValue":5,"PeriodUnit":"MINUTE"},
			"Description":"The maximum number of VPCs per Region. This quota is directly tied to the maximum number of internet gateways per Region."`},
	} {
		for _, variant := range []struct{ get, list, account, level string }{
			{"GetAWSDefaultServiceQuota", "ListAWSDefaultServiceQuotas", "", ""},
			{"GetServiceQuota", "ListServiceQuotas", gw.AccountID, `,"QuotaAppliedAtLevel":"ACCOUNT"`},
		} {
			want := fmt.Sprintf(`{"ServiceCode":%q,"QuotaCode":%q,"QuotaArn":"arn:aws:servicequotas:%s:%s:%s/%s",
				"Value":5.0,"Unit":"None","Adjustable":true,"GlobalQuota":false,%s%s}`,
				tc.service, tc.code, testRegion, variant.account, tc.service, tc.code, tc.fields, variant.level)
			get := read(variant.get, map[string]any{"ServiceCode": tc.service, "QuotaCode": tc.code})
			require.JSONEq(t, `{"Quota":`+want+`}`, string(get))
			list := read(variant.list, map[string]any{"ServiceCode": tc.service})
			require.JSONEq(t, `{"Quotas":[`+want+`]}`, string(list))
		}
	}

	var first struct {
		NextToken string `json:"NextToken"`
	}
	body := read("ListServices", map[string]any{"MaxResults": 1})
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotEmpty(t, first.NextToken)
	second := read("ListServices", map[string]any{"NextToken": first.NextToken})
	require.JSONEq(t, `{"Services":[{"ServiceCode":"vpc","ServiceName":"Amazon Virtual Private Cloud (Amazon VPC)"}]}`, string(second))

	for _, tc := range []struct {
		op      string
		input   map[string]any
		message string
	}{
		{"GetServiceQuota", map[string]any{"ServiceCode": "vpc", "QuotaCode": "L-00000000"}, "The request failed because the specified quota and service do not exist."},
		{"ListServiceQuotas", map[string]any{"ServiceCode": "spinifex-unknown"}, "This service is not available in the current Region. Choose a different Region or a different service."},
	} {
		result, err := client.send(awsmodel.RequestCase{Operation: tc.op, Input: tc.input})
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, result.Status)
		require.Equal(t, "NoSuchResourceException", result.Code)
		require.Equal(t, tc.message, result.Message)
	}
}
