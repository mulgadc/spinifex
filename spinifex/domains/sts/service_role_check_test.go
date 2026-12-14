package sts_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

const (
	checkAccount = "000000000001"
	checkService = "lambda.amazonaws.com"
	trustsLambda = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// roleStore is a JetStream-backed IAM service holding checkAccount, and the
// attach-only reader the activation check uses on the same server.
func roleStore(t *testing.T) (*iamdomain.IAMServiceImpl, *iamdomain.RoleReader, jetstream.JetStream) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	key, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, key)
	require.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: checkAccount, AccountName: "tenant", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), checkAccount, acct)
	require.NoError(t, err)
	return svc, iamdomain.NewRoleReader(js), js
}

func createRole(t *testing.T, svc *iamdomain.IAMServiceImpl, name, path, trust string) string {
	t.Helper()
	in := &iam.CreateRoleInput{RoleName: aws.String(name), AssumeRolePolicyDocument: aws.String(trust)}
	if path != "" {
		in.Path = aws.String(path)
	}
	out, err := svc.CreateRole(checkAccount, in)
	require.NoError(t, err)
	return aws.StringValue(out.Role.Arn)
}

// conditionTrust is a Lambda trust policy whose one statement carries condition.
func conditionTrust(condition string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},` +
		`"Action":"sts:AssumeRole","Condition":` + condition + `}]}`
}

// countingReader records each lookup and answers from fn.
type countingReader struct {
	calls int
	fn    func(ctx context.Context) (*iamdomain.Role, error)
}

func (r *countingReader) Role(ctx context.Context, _, _ string) (*iamdomain.Role, error) {
	r.calls++
	return r.fn(ctx)
}

func TestCheckServiceRole_StoredRoles(t *testing.T) {
	t.Parallel()
	svc, reader, js := roleStore(t)
	trusted := createRole(t, svc, "trusted", "", trustsLambda)
	pathed := createRole(t, svc, "pathed", "/team/", trustsLambda)
	deleted := createRole(t, svc, "deleted", "", trustsLambda)
	_, err := svc.DeleteRole(checkAccount, &iam.DeleteRoleInput{RoleName: aws.String("deleted")})
	require.NoError(t, err)
	ec2Only := createRole(t, svc, "ec2only", "", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)
	denied := createRole(t, svc, "denied", "", `{"Version":"2012-10-17","Statement":[`+
		`{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"},`+
		`{"Effect":"Deny","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)
	nullDoc := `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":null}}]}`
	nullCondition := createRole(t, svc, "nullcond", "", nullDoc)
	require.NoError(t, stsdomain.ServiceTrusts(nullDoc, checkService, checkAccount),
		"the shared evaluator alone would trust a null condition operator")
	emptyOperatorDoc := conditionTrust(`{"StringEquals":{}}`)
	emptyOperator := createRole(t, svc, "emptyop", "", emptyOperatorDoc)
	require.NoError(t, stsdomain.ServiceTrusts(emptyOperatorDoc, checkService, checkAccount),
		"the shared evaluator alone would trust an operator with no keys")
	emptyBlock := createRole(t, svc, "emptyblock", "", conditionTrust(`{}`))
	nullBlock := createRole(t, svc, "nullblock", "", conditionTrust(`null`))
	keyed := createRole(t, svc, "keyed", "", conditionTrust(`{"StringEquals":{"aws:SourceAccount":"`+checkAccount+`"}}`))

	roles, err := js.KeyValue(t.Context(), iamdomain.KVBucketRoles)
	require.NoError(t, err)
	_, err = roles.Put(t.Context(), checkAccount+".garbled", []byte("{not json"))
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		arn  string
		want stsdomain.RoleAnswer
	}{
		{"trusted role", trusted, stsdomain.RoleTrusted},
		{"pathed role by its stored ARN", pathed, stsdomain.RoleTrusted},
		{"pathed role without its path", "arn:aws:iam::" + checkAccount + ":role/pathed", stsdomain.RoleRefused},
		{"invented path", "arn:aws:iam::" + checkAccount + ":role/other/trusted", stsdomain.RoleRefused},
		{"deleted role", deleted, stsdomain.RoleRefused},
		{"trust removed", ec2Only, stsdomain.RoleRefused},
		{"explicit deny", denied, stsdomain.RoleRefused},
		{"keyed condition", keyed, stsdomain.RoleTrusted},
		{"null condition operator", nullCondition, stsdomain.RoleUnknown},
		{"empty condition operator", emptyOperator, stsdomain.RoleUnknown},
		{"empty condition block", emptyBlock, stsdomain.RoleUnknown},
		{"null condition block", nullBlock, stsdomain.RoleUnknown},
		{"undecodable record", "arn:aws:iam::" + checkAccount + ":role/garbled", stsdomain.RoleUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := stsdomain.CheckServiceRole(t.Context(), reader, checkService, checkAccount, tc.arn)
			assert.Equal(t, tc.want, got)
			if tc.want == stsdomain.RoleTrusted {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err, "a refusal or unknown answer carries its cause for the log")
			}
		})
	}
}

// Before IAM has created its role bucket, the attach-only reader cannot read
// and the check is undecided rather than a refusal.
func TestCheckServiceRole_MissingRoleBucketIsUnknown(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	got, err := stsdomain.CheckServiceRole(t.Context(), iamdomain.NewRoleReader(js), checkService, checkAccount,
		"arn:aws:iam::"+checkAccount+":role/r")
	assert.Equal(t, stsdomain.RoleUnknown, got)
	require.Error(t, err)
	_, err = js.KeyValue(t.Context(), iamdomain.KVBucketRoles)
	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound, "the reader never creates the bucket")
}

func TestCheckServiceRole_RefusesBadARNWithoutARead(t *testing.T) {
	t.Parallel()
	for _, arn := range []string{
		"arn:aws:iam::123456789012:role/r",
		"arn:aws:iam::" + checkAccount + ":user/r",
		"not-an-arn",
		"",
	} {
		r := &countingReader{fn: func(context.Context) (*iamdomain.Role, error) { return nil, errors.New("unexpected read") }}
		got, err := stsdomain.CheckServiceRole(t.Context(), r, checkService, checkAccount, arn)
		assert.Equal(t, stsdomain.RoleRefused, got, arn)
		assert.Error(t, err, arn)
		assert.Zero(t, r.calls, "%q is refused before any role lookup", arn)
	}
}

func TestCheckServiceRole_UndecidedReads(t *testing.T) {
	t.Parallel()
	arn := "arn:aws:iam::" + checkAccount + ":role/r"
	for _, tc := range []struct {
		name string
		fn   func(ctx context.Context) (*iamdomain.Role, error)
	}{
		{"outage", func(context.Context) (*iamdomain.Role, error) { return nil, errors.New("nats: timeout") }},
		{"no role and no error", func(context.Context) (*iamdomain.Role, error) { return nil, nil }},
		{"role without ARN", func(context.Context) (*iamdomain.Role, error) {
			return &iamdomain.Role{RoleID: "AROAEXAMPLE", AssumeRolePolicyDocument: trustsLambda}, nil
		}},
		{"role without ID", func(context.Context) (*iamdomain.Role, error) {
			return &iamdomain.Role{ARN: arn, AssumeRolePolicyDocument: trustsLambda}, nil
		}},
		{"role without trust", func(context.Context) (*iamdomain.Role, error) {
			return &iamdomain.Role{ARN: arn, RoleID: "AROAEXAMPLE"}, nil
		}},
		{"cancelled", func(ctx context.Context) (*iamdomain.Role, error) { <-ctx.Done(); return nil, ctx.Err() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tc.name == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			got, err := stsdomain.CheckServiceRole(ctx, &countingReader{fn: tc.fn}, checkService, checkAccount, arn)
			assert.Equal(t, stsdomain.RoleUnknown, got)
			assert.Error(t, err)
		})
	}
}

// A read that completes after its context ended is not trusted as an answer,
// whether it found the role or reported it missing.
func TestCheckServiceRole_ReadAfterCancellationIsUnknown(t *testing.T) {
	t.Parallel()
	arn := "arn:aws:iam::" + checkAccount + ":role/r"
	for _, tc := range []struct {
		name string
		fn   func(ctx context.Context) (*iamdomain.Role, error)
	}{
		{"role found", func(ctx context.Context) (*iamdomain.Role, error) {
			<-ctx.Done()
			return &iamdomain.Role{ARN: arn, RoleID: "AROAEXAMPLE", AssumeRolePolicyDocument: trustsLambda}, nil
		}},
		{"role missing", func(ctx context.Context) (*iamdomain.Role, error) {
			<-ctx.Done()
			return nil, errors.New(awserrors.ErrorIAMNoSuchEntity)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			got, err := stsdomain.CheckServiceRole(ctx, &countingReader{fn: tc.fn}, checkService, checkAccount, arn)
			assert.Equal(t, stsdomain.RoleUnknown, got)
			assert.ErrorIs(t, err, context.Canceled)
		})
	}
}

// A lookup the reader does not answer is bounded by the check's own deadline.
func TestCheckServiceRole_LookupHasADeadline(t *testing.T) {
	t.Parallel()
	r := &countingReader{fn: func(ctx context.Context) (*iamdomain.Role, error) {
		_, ok := ctx.Deadline()
		if !ok {
			return nil, errors.New("no deadline")
		}
		return &iamdomain.Role{ARN: "arn:aws:iam::" + checkAccount + ":role/r", RoleID: "AROAEXAMPLE", AssumeRolePolicyDocument: trustsLambda}, nil
	}}
	got, err := stsdomain.CheckServiceRole(t.Context(), r, checkService, checkAccount, "arn:aws:iam::"+checkAccount+":role/r")
	require.NoError(t, err)
	assert.Equal(t, stsdomain.RoleTrusted, got)
}
