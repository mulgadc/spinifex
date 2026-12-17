package elbv2

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func geneveGroupInput(name string) *elbv2.CreateTargetGroupInput {
	return &elbv2.CreateTargetGroupInput{Name: aws.String(name), Protocol: aws.String("GENEVE"), Port: aws.Int64(6081)}
}

func createGENEVEGroup(t *testing.T, svc *ELBv2ServiceImpl, in *elbv2.CreateTargetGroupInput) *elbv2.TargetGroup {
	t.Helper()
	out, err := svc.CreateTargetGroup(context.Background(), in, testAccountID)
	require.NoError(t, err)
	return out.TargetGroups[0]
}

// Below the feature level GENEVE gets the answer it got before.
func TestCreateTargetGroup_GENEVEBelowLevel(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	_, err := svc.CreateTargetGroup(context.Background(), geneveGroupInput("g"), testAccountID)
	requireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "")
	svc.SetGatewayActivation(admitGateway(false, nil))
	_, err = svc.CreateTargetGroup(context.Background(), geneveGroupInput("g"), testAccountID)
	requireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "")
}

// The defaults AWS gave a GENEVE group: TCP probes to port 80 every 10 seconds.
func TestCreateTargetGroup_GENEVEDefaults(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))
	tg := createGENEVEGroup(t, svc, geneveGroupInput("g"))
	assert.Equal(t, "GENEVE", aws.StringValue(tg.Protocol))
	assert.Equal(t, int64(6081), aws.Int64Value(tg.Port))
	assert.Equal(t, "TCP", aws.StringValue(tg.HealthCheckProtocol))
	assert.Equal(t, "80", aws.StringValue(tg.HealthCheckPort))
	assert.Equal(t, int64(10), aws.Int64Value(tg.HealthCheckIntervalSeconds))
	assert.Equal(t, int64(5), aws.Int64Value(tg.HealthCheckTimeoutSeconds))
	assert.Equal(t, int64(5), aws.Int64Value(tg.HealthyThresholdCount))
	assert.Equal(t, int64(2), aws.Int64Value(tg.UnhealthyThresholdCount))
	assert.Nil(t, tg.HealthCheckPath)
	assert.Nil(t, tg.Matcher)
	assert.Equal(t, "instance", aws.StringValue(tg.TargetType))
}

// The group refusals AWS gave in the capture.
func TestCreateTargetGroup_GENEVERefusals(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))

	wrongPort := geneveGroupInput("g")
	wrongPort.Port = aws.Int64(6080)
	noPort := geneveGroupInput("g")
	noPort.Port = nil
	hcGENEVE := geneveGroupInput("g")
	hcGENEVE.HealthCheckProtocol = aws.String("GENEVE")
	albTarget := geneveGroupInput("g")
	albTarget.TargetType = aws.String("alb")

	for _, tc := range []struct {
		in  *elbv2.CreateTargetGroupInput
		msg string
	}{
		{wrongPort, "Port must be 6081 for GENEVE target groups."},
		{noPort, "A port must be specified"},
		{hcGENEVE, "Health check protocol 'GENEVE' must be one of 'TCP, HTTP, HTTPS'"},
		{albTarget, "Target type 'alb' is not valid"},
	} {
		_, err := svc.CreateTargetGroup(context.Background(), tc.in, testAccountID)
		requireAWSError(t, err, awserrors.ErrorValidationError, tc.msg)
	}
}

// A target port other than 6081 and a public IP target get the AWS refusals.
func TestRegisterTargets_GENEVERefusals(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))
	inst := createGENEVEGroup(t, svc, geneveGroupInput("inst"))
	ipIn := geneveGroupInput("ip")
	ipIn.TargetType = aws.String("ip")
	ip := createGENEVEGroup(t, svc, ipIn)

	_, err := svc.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: inst.TargetGroupArn,
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("i-aaa111"), Port: aws.Int64(6082)}},
	}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError, "Port must be 6081 for targets on a GENEVE target group.")

	_, err = svc.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: ip.TargetGroupArn,
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("8.8.8.8")}},
	}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError,
		"The IP address '8.8.8.8' is not allowed, as it must be an address from a VPC subnet, RFC1918, or RFC6598")

	for _, addr := range []string{"10.1.2.3", "172.16.0.9", "192.168.1.1", "100.64.0.1"} {
		_, err = svc.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
			TargetGroupArn: ip.TargetGroupArn,
			Targets:        []*elbv2.TargetDescription{{Id: aws.String(addr)}},
		}, testAccountID)
		require.NoError(t, err, addr)
	}
}

// The attribute set AWS reports for a GENEVE group, and its value checks.
func TestTargetGroupAttributes_GENEVE(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))
	tg := createGENEVEGroup(t, svc, geneveGroupInput("g"))

	got, err := svc.DescribeTargetGroupAttributes(context.Background(), &elbv2.DescribeTargetGroupAttributesInput{TargetGroupArn: tg.TargetGroupArn}, testAccountID)
	require.NoError(t, err)
	attrs := map[string]string{}
	for _, a := range got.Attributes {
		attrs[aws.StringValue(a.Key)] = aws.StringValue(a.Value)
	}
	assert.Equal(t, map[string]string{
		"send_tcp_reset.on_unhealthy.enabled":      "false",
		"stickiness.enabled":                       "false",
		"deregistration_delay.timeout_seconds":     "300",
		"target_failover.on_unhealthy":             "no_rebalance",
		"send_tcp_reset.on_deregistration.enabled": "false",
		"stickiness.type":                          "source_ip_dest_ip_proto",
		"target_failover.on_deregistration":        "no_rebalance",
	}, attrs)

	modify := func(kv ...string) error {
		var in []*elbv2.TargetGroupAttribute
		for i := 0; i < len(kv); i += 2 {
			in = append(in, &elbv2.TargetGroupAttribute{Key: aws.String(kv[i]), Value: aws.String(kv[i+1])})
		}
		_, err := svc.ModifyTargetGroupAttributes(context.Background(), &elbv2.ModifyTargetGroupAttributesInput{TargetGroupArn: tg.TargetGroupArn, Attributes: in}, testAccountID)
		return err
	}
	requireAWSError(t, modify("target_failover.on_deregistration", "rebalance"), awserrors.ErrorValidationError,
		"Target group attribute keys 'target_failover.on_unhealthy' and 'target_failover.on_deregistration' must both be set to the same value for this target group")
	requireAWSError(t, modify("stickiness.type", "source_ip_dest_ip_proto_source_port_dest_port"), awserrors.ErrorValidationError,
		"'source_ip_dest_ip_proto_source_port_dest_port' must be one of [source_ip_dest_ip_proto, source_ip_dest_ip]")
	requireAWSError(t, modify("slow_start.duration_seconds", "30"), awserrors.ErrorValidationError,
		"Target group attribute key 'slow_start.duration_seconds' is not recognized")
	requireAWSError(t, modify("send_tcp_reset.on_unhealthy.enabled", "true"), awserrors.ErrorELBv2InvalidConfigurationRequest, "")

	require.NoError(t, modify("target_failover.on_deregistration", "rebalance", "target_failover.on_unhealthy", "rebalance",
		"stickiness.enabled", "true", "stickiness.type", "source_ip_dest_ip"))
}

// A health-check change keeps the GENEVE protocol rule.
func TestModifyTargetGroup_GENEVEHealthCheckProtocol(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))
	tg := createGENEVEGroup(t, svc, geneveGroupInput("g"))
	_, err := svc.ModifyTargetGroup(context.Background(), &elbv2.ModifyTargetGroupInput{TargetGroupArn: tg.TargetGroupArn, HealthCheckProtocol: aws.String("UDP")}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError, "Health check protocol 'UDP' must be one of 'TCP, HTTP, HTTPS'")
	out, err := svc.ModifyTargetGroup(context.Background(), &elbv2.ModifyTargetGroupInput{TargetGroupArn: tg.TargetGroupArn, HealthCheckProtocol: aws.String("HTTP")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "HTTP", aws.StringValue(out.TargetGroups[0].HealthCheckProtocol))
}
