package elbv2

import (
	"context"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCertArn = "arn:aws:acm:ap-southeast-2:000000000001:certificate/aaaaaaaa-1111"
const testCertArn2 = "arn:aws:acm:ap-southeast-2:000000000001:certificate/bbbbbbbb-2222"

// fixedResponseAction is a valid default action that needs no target group.
func fixedResponseAction() []*elbv2.Action {
	return []*elbv2.Action{{
		Type: aws.String(ActionTypeFixedResponse),
		FixedResponseConfig: &elbv2.FixedResponseActionConfig{
			StatusCode: aws.String("200"),
		},
	}}
}

func createHTTPSListener(t *testing.T, svc *ELBv2ServiceImpl) string {
	t.Helper()
	lbArn := createLBArn(t, svc, "https-lb")
	out, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTPS),
		Port:            aws.Int64(443),
		Certificates:    []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.NoError(t, err)
	return *out.Listeners[0].ListenerArn
}

func TestCreateListener_HTTPSRequiresCert(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "https-nocert")

	_, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTPS),
		Port:            aws.Int64(443),
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	assert.EqualError(t, err, "A certificate must be specified for HTTPS listeners: ValidationError")
}

func TestCreateListener_HTTPSDefaultsSslPolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "https-default-policy")

	out, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTPS),
		Port:            aws.Int64(443),
		Certificates:    []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.NoError(t, err)

	l := out.Listeners[0]
	assert.Equal(t, DefaultSslPolicy, aws.StringValue(l.SslPolicy))
	require.Len(t, l.Certificates, 1)
	assert.Equal(t, testCertArn, aws.StringValue(l.Certificates[0].CertificateArn))
	assert.True(t, aws.BoolValue(l.Certificates[0].IsDefault), "the sole cert must be marked default")

	// DescribeListeners round-trips certificates and SslPolicy.
	desc, err := svc.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{
		ListenerArns: []*string{l.ListenerArn},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Listeners, 1)
	assert.Equal(t, DefaultSslPolicy, aws.StringValue(desc.Listeners[0].SslPolicy))
	require.Len(t, desc.Listeners[0].Certificates, 1)
}

func TestCreateListener_HTTPRejectsCert(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "http-withcert")

	_, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTP),
		Port:            aws.Int64(80),
		Certificates:    []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
}

func TestCreateListener_UnknownSslPolicy(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "https-badpolicy")

	_, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTPS),
		Port:            aws.Int64(443),
		Certificates:    []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
		SslPolicy:       aws.String("ELBSecurityPolicy-Does-Not-Exist"),
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2SSLPolicyNotFound)
}

func TestDescribeSSLPolicies_FiltersOnLoadBalancerType(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)

	for _, lbType := range []string{LoadBalancerTypeApplication, LoadBalancerTypeNetwork} {
		out, err := svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{
			LoadBalancerType: aws.String(lbType),
		}, testAccountID)
		require.NoError(t, err)
		require.Len(t, out.SslPolicies, len(sslPolicyOrder), lbType)
		for _, p := range out.SslPolicies {
			assert.Contains(t, aws.StringValueSlice(p.SupportedLoadBalancerTypes), lbType)
		}
	}

	out, err := svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{
		Names:            []*string{aws.String(DefaultSslPolicy)},
		LoadBalancerType: aws.String("gateway"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.SslPolicies)
}

func TestModifyListener_SwitchToHTTPSRequiresCert(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "switch-lb")
	lst, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTP),
		Port:            aws.Int64(80),
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.NoError(t, err)
	arn := lst.Listeners[0].ListenerArn

	// HTTP -> HTTPS without a cert is rejected.
	_, err = svc.ModifyListener(context.Background(), &elbv2.ModifyListenerInput{
		ListenerArn: arn,
		Protocol:    aws.String(ProtocolHTTPS),
	}, testAccountID)
	assert.EqualError(t, err, "A certificate must be specified for HTTPS listeners: ValidationError")

	// HTTP -> HTTPS with a cert succeeds and defaults the policy.
	out, err := svc.ModifyListener(context.Background(), &elbv2.ModifyListenerInput{
		ListenerArn:  arn,
		Protocol:     aws.String(ProtocolHTTPS),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, DefaultSslPolicy, aws.StringValue(out.Listeners[0].SslPolicy))
	require.Len(t, out.Listeners[0].Certificates, 1)
}

func TestModifyListener_SwitchAwayClearsCerts(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createHTTPSListener(t, svc)

	out, err := svc.ModifyListener(context.Background(), &elbv2.ModifyListenerInput{
		ListenerArn: aws.String(arn),
		Protocol:    aws.String(ProtocolHTTP),
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Listeners[0].Certificates, "certs cleared when leaving a secure protocol")
	assert.Nil(t, out.Listeners[0].SslPolicy)
}

func TestListenerCertificates_AddRemoveDescribe(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createHTTPSListener(t, svc)

	// Add an SNI cert.
	addOut, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, addOut.Certificates, 1, "AWS returns only the requested certificate")
	assert.Equal(t, testCertArn2, aws.StringValue(addOut.Certificates[0].CertificateArn))
	assert.False(t, aws.BoolValue(addOut.Certificates[0].IsDefault))

	// Re-adding is idempotent.
	addOut, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, addOut.Certificates, 1)

	// Describe shows both.
	desc, err := svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Certificates, 2)

	// Removing the default cert is rejected.
	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
	}, testAccountID)
	assert.EqualError(t, err, "Default certificate cannot be removed: OperationNotPermitted")

	// Removing the SNI cert succeeds.
	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	desc, err = svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Certificates, 1)
	assert.Equal(t, testCertArn, aws.StringValue(desc.Certificates[0].CertificateArn))
}

func TestAddListenerCertificates_MoreThanOneRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createHTTPSListener(t, svc)

	_, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn: aws.String(arn),
		Certificates: []*elbv2.Certificate{
			{CertificateArn: aws.String(testCertArn2)},
			{CertificateArn: aws.String(testCertArn)},
		},
	}, testAccountID)
	assert.EqualError(t, err, "Up to '1' certificate ARNs can be specified, but '2' were specified: "+awserrors.ErrorValidationError)

	desc, err := svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, desc.Certificates, 1, "a refused call attaches nothing")
}

func TestAddListenerCertificates_HTTPRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbArn := createLBArn(t, svc, "http-addcert")
	lst, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbArn),
		Protocol:        aws.String(ProtocolHTTP),
		Port:            aws.Int64(80),
		DefaultActions:  fixedResponseAction(),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  lst.Listeners[0].ListenerArn,
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
	}, testAccountID)
	assert.EqualError(t, err, "A certificate cannot be specified for HTTP listeners: ValidationError")
}

func TestListenerCertificates_ValidationAndNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createHTTPSListener(t, svc)
	const otherAccount = "999999999999"
	badArn := "arn:aws:elasticloadbalancing:us-east-1:000000000001:listener/app/x/y/z"

	// Add: missing arn, empty certs, nil cert entry, cross-account not-found.
	_, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{}},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)

	_, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, otherAccount)
	assert.EqualError(t, err, awserrors.ErrorELBv2ListenerNotFound)

	// Remove: missing arn, empty certs, nil cert entry, cross-account not-found.
	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{}},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)

	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn:  aws.String(badArn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn)}},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorELBv2ListenerNotFound)

	// Describe: missing arn, cross-account not-found.
	_, err = svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{
		ListenerArn: aws.String(arn),
	}, otherAccount)
	assert.EqualError(t, err, awserrors.ErrorELBv2ListenerNotFound)
}

func TestDescribeSSLPolicies_EmptyName(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	_, err := svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{
		Names: []*string{aws.String("")},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestDescribeSSLPolicies_Pages(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	ctx := context.Background()

	// A repeated name is listed once, or the marker would name it forever.
	names := aws.StringSlice(append(slices.Clone(sslPolicyOrder), sslPolicyOrder...))
	input := &elbv2.DescribeSSLPoliciesInput{Names: names, PageSize: aws.Int64(1)}
	var seen []string
	for range len(sslPolicyOrder) {
		out, err := svc.DescribeSSLPolicies(ctx, input, testAccountID)
		require.NoError(t, err)
		require.Len(t, out.SslPolicies, 1)
		seen = append(seen, aws.StringValue(out.SslPolicies[0].Name))
		if out.NextMarker == nil {
			break
		}
		input.Marker = out.NextMarker
	}
	assert.Equal(t, sslPolicyOrder, seen)

	for input, msg := range map[*elbv2.DescribeSSLPoliciesInput]string{
		{PageSize: aws.Int64(0)}:   "1 validation error detected: Value '0' at 'pageSize' failed to satisfy constraint: Member must have value greater than or equal to 1",
		{PageSize: aws.Int64(401)}: "1 validation error detected: Value '401' at 'pageSize' failed to satisfy constraint: Member must have value less than or equal to 400",
		{Marker: aws.String("1")}:  "Invalid Marker Id: 1",
	} {
		_, err := svc.DescribeSSLPolicies(ctx, input, testAccountID)
		assertELBv2Error(t, err, awserrors.ErrorValidationError, msg)
	}
}

func TestDescribeSSLPolicies(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)

	// No filter → full catalog.
	all, err := svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, all.SslPolicies, len(sslPolicyOrder))
	assert.Equal(t, DefaultSslPolicy, aws.StringValue(all.SslPolicies[0].Name))
	require.NotEmpty(t, all.SslPolicies[0].Ciphers)
	require.NotEmpty(t, all.SslPolicies[0].SslProtocols)

	// Name filter → subset.
	one, err := svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{
		Names: []*string{aws.String(DefaultSslPolicy)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, one.SslPolicies, 1)

	// Unknown name → error.
	_, err = svc.DescribeSSLPolicies(context.Background(), &elbv2.DescribeSSLPoliciesInput{
		Names: []*string{aws.String("nope")},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorELBv2SSLPolicyNotFound)
}

// attachedCertListener puts an active LB and an HTTPS listener on it, returning
// the LB's short ID and the listener ARN. An active LB is required:
// updateStoredConfig no-ops while InstanceID is empty, which would make a
// missing re-render indistinguishable from a suppressed one.
func attachedCertListener(t *testing.T, svc *ELBv2ServiceImpl, id, name string) (string, string) {
	t.Helper()
	lb := activeLB(t, svc, id, name)
	out, err := svc.CreateListener(context.Background(), httpsListenerInput(lb.LoadBalancerArn, testCertArn, 443), testAccountID)
	require.NoError(t, err)
	return lb.LoadBalancerID, *out.Listeners[0].ListenerArn
}

func TestAddListenerCertificates_RerendersConfig(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbID, listenerArn := attachedCertListener(t, svc, "lb-rerender1", "rerender-lb1")

	before, err := svc.store.GetLoadBalancer(context.Background(), lbID)
	require.NoError(t, err)
	require.NotEmpty(t, before.ConfigHash)
	require.Len(t, before.CertFiles, 1, "only the default cert is staged before the SNI cert is added")

	_, err = svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(listenerArn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	after, err := svc.store.GetLoadBalancer(context.Background(), lbID)
	require.NoError(t, err)
	assert.NotEqual(t, before.ConfigHash, after.ConfigHash, "attaching an SNI cert must re-render the config")
	assert.Len(t, after.CertFiles, 2, "the added cert must be staged for delivery to the agent")

	listener, err := svc.store.GetListenerByArn(context.Background(), listenerArn)
	require.NoError(t, err)
	sniPath := sniCertPath(lbagent.CertDir, after, listener, testCertArn2)
	assert.Contains(t, after.CertFiles, sniPath, "the added cert needs its own PEM path")
	assert.Contains(t, after.ConfigText, "crt "+sniPath, "HAProxy must be told to load the added cert")
}

func TestRemoveListenerCertificates_RerendersConfig(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbID, listenerArn := attachedCertListener(t, svc, "lb-rerender2", "rerender-lb2")

	_, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(listenerArn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	added, err := svc.store.GetLoadBalancer(context.Background(), lbID)
	require.NoError(t, err)
	listener, err := svc.store.GetListenerByArn(context.Background(), listenerArn)
	require.NoError(t, err)
	sniPath := sniCertPath(lbagent.CertDir, added, listener, testCertArn2)
	require.Contains(t, added.CertFiles, sniPath)

	_, err = svc.RemoveListenerCertificates(context.Background(), &elbv2.RemoveListenerCertificatesInput{
		ListenerArn:  aws.String(listenerArn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	after, err := svc.store.GetLoadBalancer(context.Background(), lbID)
	require.NoError(t, err)
	assert.NotEqual(t, added.ConfigHash, after.ConfigHash, "detaching an SNI cert must re-render the config")
	assert.NotContains(t, after.CertFiles, sniPath, "the detached cert must stop being staged")
	assert.NotContains(t, after.ConfigText, "crt "+sniPath, "HAProxy must stop being told to load it")
	assert.Len(t, after.CertFiles, 1, "the default cert stays")
}

// The default certificate keeps frontendCertPath's name so an upgrade does not
// move an existing deployment's PEM, and it must render first so a client that
// sends no SNI still gets it.
func TestListenerCerts_DefaultCertRendersFirstAndKeepsItsPath(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lbID, listenerArn := attachedCertListener(t, svc, "lb-rerender3", "rerender-lb3")

	_, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(listenerArn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	lb, err := svc.store.GetLoadBalancer(context.Background(), lbID)
	require.NoError(t, err)
	listener, err := svc.store.GetListenerByArn(context.Background(), listenerArn)
	require.NoError(t, err)

	defaultPath := frontendCertPath(lbagent.CertDir, lb, listener)
	assert.Contains(t, lb.CertFiles, defaultPath)
	assert.Contains(t, lb.ConfigText, "ssl crt "+defaultPath,
		"the default cert must be the first crt on the bind line")
}

func TestDescribeListenerCertificates_PageSize(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	arn := createHTTPSListener(t, svc)
	_, err := svc.AddListenerCertificates(context.Background(), &elbv2.AddListenerCertificatesInput{
		ListenerArn:  aws.String(arn),
		Certificates: []*elbv2.Certificate{{CertificateArn: aws.String(testCertArn2)}},
	}, testAccountID)
	require.NoError(t, err)

	first, err := svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{ListenerArn: aws.String(arn), PageSize: aws.Int64(1)}, testAccountID)
	require.NoError(t, err)
	require.Len(t, first.Certificates, 1)
	assert.Equal(t, testCertArn, *first.Certificates[0].CertificateArn)
	require.NotNil(t, first.NextMarker)

	second, err := svc.DescribeListenerCertificates(context.Background(), &elbv2.DescribeListenerCertificatesInput{ListenerArn: aws.String(arn), PageSize: aws.Int64(1), Marker: first.NextMarker}, testAccountID)
	require.NoError(t, err)
	require.Len(t, second.Certificates, 1)
	assert.Equal(t, testCertArn2, *second.Certificates[0].CertificateArn)
	assert.Nil(t, second.NextMarker)
}
