//go:build e2e

// Package ssm is the Parameter Store E2E suite. It drives the 13 supported
// actions through the gateway as a tenant account and boots no guest.
package ssm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/ssm"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/tests/e2e/harness"
)

const (
	liveTimeout  = 60 * time.Second
	liveInterval = time.Second
)

// newTenant creates an account the way self-service signup does and deletes it
// when the test ends, which also removes every parameter the test left.
func newTenant(t *testing.T, env *harness.Env, label string) *harness.Profile {
	t.Helper()
	info := harness.SpxAdminAccountCreate(t, fmt.Sprintf("E2E %s %d", label, time.Now().UnixNano()), "")
	t.Cleanup(func() {
		out := harness.SpxRunBestEffort(t, "admin", "account", "delete", info.AccountID, "--name", info.AccountName, "--yes")
		if t.Failed() {
			t.Logf("cleanup: account delete %s: %s", info.AccountID, out)
		}
	})
	return harness.NewAccountCarousel().Add(t, env, label, info)
}

// userWithPolicy creates an IAM user holding only the given statements.
func userWithPolicy(t *testing.T, env *harness.Env, c *iam.IAM, name string, statements ...map[string]any) *ssm.SSM {
	t.Helper()
	user := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	_, err := c.CreateUser(&iam.CreateUserInput{UserName: aws.String(user)})
	require.NoError(t, err)
	doc, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	require.NoError(t, err)
	_, err = c.PutUserPolicy(&iam.PutUserPolicyInput{
		UserName: aws.String(user), PolicyName: aws.String("grant"), PolicyDocument: aws.String(string(doc)),
	})
	require.NoError(t, err)
	key, err := c.CreateAccessKey(&iam.CreateAccessKeyInput{UserName: aws.String(user)})
	require.NoError(t, err)
	id := key.AccessKey.AccessKeyId
	t.Cleanup(func() {
		_, _ = c.DeleteAccessKey(&iam.DeleteAccessKeyInput{UserName: aws.String(user), AccessKeyId: id})
		_, _ = c.DeleteUserPolicy(&iam.DeleteUserPolicyInput{UserName: aws.String(user), PolicyName: aws.String("grant")})
		_, _ = c.DeleteUser(&iam.DeleteUserInput{UserName: aws.String(user)})
	})
	client := harness.NewAWSClientWithCreds(t, env, aws.StringValue(id), aws.StringValue(key.AccessKey.SecretAccessKey)).SSM

	// A denial proves the key authenticates; anything else is a key not yet live.
	harness.EventuallyErr(t, func() error {
		_, err := client.DescribeParameters(&ssm.DescribeParametersInput{})
		if err == nil || harness.ErrorCodeIs(err, "AccessDeniedException") {
			return nil
		}
		return err
	}, liveTimeout, liveInterval)
	return client
}

// onNode is c sent to the gateway at addr, with the same credentials and CA.
func onNode(t *testing.T, env *harness.Env, c *ssm.SSM, addr string) *ssm.SSM {
	t.Helper()
	sess, err := session.NewSession(c.Config.Copy())
	require.NoError(t, err)
	return ssm.New(sess, aws.NewConfig().WithEndpoint("https://"+net.JoinHostPort(addr, strconv.Itoa(env.AWSGWPort))))
}

func putString(t *testing.T, c *ssm.SSM, name, value string) {
	t.Helper()
	_, err := c.PutParameter(&ssm.PutParameterInput{Name: aws.String(name), Value: aws.String(value), Type: aws.String("String")})
	require.NoError(t, err, "put-parameter %s", name)
}

// accountKeys lists every subject the stream holds for an account, including
// the delete markers a key listing hides.
func accountKeys(t *testing.T, env *harness.Env, account string) []string {
	t.Helper()
	js, err := jetstream.New(harness.DialClusterNATS(t, env))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), liveTimeout)
	defer cancel()
	stream, err := js.Stream(ctx, "KV_spinifex-ssm-parameters")
	require.NoError(t, err)
	info, err := stream.Info(ctx, jetstream.WithSubjectFilter("$KV.spinifex-ssm-parameters.*."+account+".>"))
	require.NoError(t, err)
	return slices.Collect(maps.Keys(info.State.Subjects))
}

func names(ps []*ssm.Parameter) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, aws.StringValue(p.Name))
	}
	return out
}
