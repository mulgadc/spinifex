package awsgw_test

import (
	"encoding/xml"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/private/protocol/xml/xmlutil"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	"github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first case replays the DBInstances entry returned by the AWS CLI in
// ap-southeast-2. Decode the signed Query response with the SDK's XML reader.
func TestRDSDescribeAccountAttributes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		limits quota.Limits
		rows   string
		used   int64
		max    *int64
	}{
		{"AWS capture", quota.Limits{}, `[]`, 0, aws.Int64(40)},
		{"configured", quota.Limits{Enabled: true, RDSInstances: 7}, `[{},{}]`, 2, aws.Int64(7)},
		{"zero cap", quota.Limits{Enabled: true}, `[{}]`, 1, aws.Int64(0)},
		{"unlimited", quota.Limits{Enabled: true, RDSInstances: quota.Unlimited}, `[{}]`, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gw, app := rdsPipelineApp(t, scopedTaggingDocs("Allow", "rds:DescribeAccountAttributes", "*"))
			withRDS(withQuota(gw, quota.New(tc.limits, nil)))
			t.Cleanup(func() { quotaByGateway.Delete(gw) })
			respondRDS(t, gwfix.DepsOf(gw).NATS, rdsinstance.SubjectDescribeDBInstances, `{"DBInstances":`+tc.rows+`}`)
			resp := doRequest(app, signRDSRequest(t, "Action=DescribeAccountAttributes&Version=2014-10-31"))
			body := readBody(t, resp)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var out rds.DescribeAccountAttributesOutput
			require.NoError(t, xmlutil.UnmarshalXML(&out, xml.NewDecoder(strings.NewReader(body)), "DescribeAccountAttributesResult"))
			require.Contains(t, out.AccountQuotas, &rds.AccountQuota{
				AccountQuotaName: aws.String("DBInstances"), Used: aws.Int64(tc.used), Max: tc.max,
			})
		})
	}
}

func TestRDSDescribeAccountAttributesQuotaReadFailure(t *testing.T) {
	t.Parallel()
	gw, app := rdsPipelineApp(t, allowAllTaggingDocs())
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: quota.KVBucketAccountQuota})
	require.NoError(t, err)
	svc := quota.New(quota.Limits{Enabled: true, RDSInstances: 2}, nil)
	svc.SetOverrides(kv)
	withRDS(withQuota(gw, svc))
	t.Cleanup(func() { quotaByGateway.Delete(gw) })
	calls := respondRDS(t, gwfix.DepsOf(gw).NATS, rdsinstance.SubjectDescribeDBInstances, `{}`)
	for _, tc := range []struct {
		stored string
		status int
		code   string
	}{
		{`{"state":"sealed"}`, http.StatusForbidden, "Blocked"},
		{`not json`, http.StatusInternalServerError, "InternalError"},
	} {
		_, err := kv.Put(t.Context(), authzAccountID, []byte(tc.stored))
		require.NoError(t, err)
		resp := doRequest(app, signRDSRequest(t, "Action=DescribeAccountAttributes"))
		body := readBody(t, resp)
		require.Equal(t, tc.status, resp.StatusCode, body)
		assert.Contains(t, body, "<Code>"+tc.code+"</Code>")
		assert.NotContains(t, body, authzAccountID)
	}
	assert.Zero(t, *calls)
}

func TestRDSDescribeAccountAttributesDeniedBeforeCounting(t *testing.T) {
	t.Parallel()
	gw, app := rdsPipelineApp(t, scopedTaggingDocs("Allow", "rds:DescribeDBInstances", "*"))
	calls := respondRDS(t, gwfix.DepsOf(gw).NATS, rdsinstance.SubjectDescribeDBInstances, `{}`)
	resp := doRequest(app, signRDSRequest(t, "Action=DescribeAccountAttributes"))
	body := readBody(t, resp)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, body)
	assert.Contains(t, body, "<Code>AccessDenied</Code>")
	assert.Zero(t, *calls)
}
