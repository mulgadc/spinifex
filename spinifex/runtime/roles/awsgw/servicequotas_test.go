package awsgw

import (
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	quotasawsapi "github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/stretchr/testify/require"
)

func TestServiceQuotaLimitsFollowAdmissionOverrides(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	ctx := t.Context()
	bucket, err := openAccountQuotaBucket(ctx, js)
	require.NoError(t, err)
	svc := quota.New(quota.Limits{Enabled: true, VPCs: 9, EIPs: 7}, nil)
	svc.SetOverrides(bucket)
	read := serviceQuotaLimits(svc)
	const tenant = "111122223333"
	zero := 0
	require.NoError(t, svc.PutAccountQuota(ctx, tenant, quota.Overrides{VPCs: &zero}, "operator"))
	got, err := read(ctx, tenant)
	require.NoError(t, err)
	require.Equal(t, &quotasawsapi.Limits{VPCs: 0, ElasticIPs: 7}, got)
	got, err = read(ctx, "444455556666")
	require.NoError(t, err)
	require.Equal(t, &quotasawsapi.Limits{VPCs: 9, ElasticIPs: 7}, got)
	got, err = read(ctx, identifiers.GlobalAccountID)
	require.NoError(t, err)
	require.Nil(t, got)
	svc.SetAccountTerminationChecker(&stubChecker{terminating: map[string]bool{tenant: true}})
	_, err = svc.SealAccountOverrides(ctx, tenant)
	require.NoError(t, err)
	_, err = read(ctx, tenant)
	require.EqualError(t, err, "Blocked")
	const corrupt = "777788889999"
	_, err = bucket.Put(ctx, corrupt, []byte("{"))
	require.NoError(t, err)
	_, err = read(ctx, corrupt)
	require.ErrorContains(t, err, "decode quota override")
}
