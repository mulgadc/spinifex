//go:build e2e

package ssm

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ssm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/tests/e2e/harness"
)

// Each supported action works through the AWS SDK, as a tenant sees it.
func TestParameterStore(t *testing.T) {
	env := harness.LoadEnv(t)
	tenant := newTenant(t, env, "ssm")
	c := tenant.Client.SSM

	t.Run("VersionsAndHistory", func(t *testing.T) {
		const name = "/versions/db/host"
		put, err := c.PutParameter(&ssm.PutParameterInput{
			Name: aws.String(name), Value: aws.String("one"), Type: aws.String("String"), Description: aws.String("primary"),
		})
		require.NoError(t, err)
		assert.EqualValues(t, 1, aws.Int64Value(put.Version))
		assert.Equal(t, "Standard", aws.StringValue(put.Tier))

		harness.ExpectError(t, "ParameterAlreadyExists", func() error {
			_, err := c.PutParameter(&ssm.PutParameterInput{Name: aws.String(name), Value: aws.String("x"), Type: aws.String("String")})
			return err
		})
		put, err = c.PutParameter(&ssm.PutParameterInput{Name: aws.String(name), Value: aws.String("two"), Overwrite: aws.Bool(true)})
		require.NoError(t, err)
		assert.EqualValues(t, 2, aws.Int64Value(put.Version))

		for ref, want := range map[string]string{
			name: "two", name + ":1": "one", name + ":2": "two",
			fmt.Sprintf("arn:aws:ssm:%s:%s:parameter%s", aws.StringValue(c.Config.Region), tenant.AccountID, name): "two",
		} {
			got, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(ref)})
			require.NoError(t, err, ref)
			assert.Equal(t, want, aws.StringValue(got.Parameter.Value), ref)
			assert.Equal(t, name, aws.StringValue(got.Parameter.Name), ref)
		}

		history, err := c.GetParameterHistory(&ssm.GetParameterHistoryInput{Name: aws.String(name)})
		require.NoError(t, err)
		require.Len(t, history.Parameters, 2)
		assert.Equal(t, "one", aws.StringValue(history.Parameters[0].Value))
		assert.Equal(t, "primary", aws.StringValue(history.Parameters[1].Description), "an overwrite keeps the description")

		_, err = c.DeleteParameter(&ssm.DeleteParameterInput{Name: aws.String(name)})
		require.NoError(t, err)
		for _, ref := range []string{name, name + ":1"} {
			harness.ExpectError(t, "ParameterNotFound", func() error {
				_, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(ref)})
				return err
			})
		}
		putString(t, c, name, "again")
		got, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(name)})
		require.NoError(t, err)
		assert.EqualValues(t, 1, aws.Int64Value(got.Parameter.Version), "a recreated parameter starts again")
	})

	t.Run("Labels", func(t *testing.T) {
		const name = "/labels/release"
		putString(t, c, name, "v1")
		_, err := c.PutParameter(&ssm.PutParameterInput{Name: aws.String(name), Value: aws.String("v2"), Overwrite: aws.Bool(true)})
		require.NoError(t, err)

		label := func(version int64) {
			out, err := c.LabelParameterVersion(&ssm.LabelParameterVersionInput{
				Name: aws.String(name), ParameterVersion: aws.Int64(version), Labels: aws.StringSlice([]string{"prod", "1bad"}),
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"1bad"}, aws.StringValueSlice(out.InvalidLabels))
		}
		read := func() string {
			got, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(name + ":prod")})
			require.NoError(t, err)
			return aws.StringValue(got.Parameter.Value)
		}
		label(1)
		assert.Equal(t, "v1", read())
		label(2)
		assert.Equal(t, "v2", read(), "a label moves to the version it was last put on")

		out, err := c.UnlabelParameterVersion(&ssm.UnlabelParameterVersionInput{
			Name: aws.String(name), ParameterVersion: aws.Int64(2), Labels: aws.StringSlice([]string{"prod"}),
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"prod"}, aws.StringValueSlice(out.RemovedLabels))
		harness.ExpectError(t, "ParameterVersionNotFound", func() error {
			_, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(name + ":prod")})
			return err
		})
	})

	t.Run("SecureString", func(t *testing.T) {
		const name, secret = "/secure/password", "correct horse battery staple"
		_, err := c.PutParameter(&ssm.PutParameterInput{Name: aws.String(name), Value: aws.String(secret), Type: aws.String("SecureString")})
		require.NoError(t, err)

		sealed, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(name)})
		require.NoError(t, err)
		assert.NotEmpty(t, aws.StringValue(sealed.Parameter.Value))
		assert.NotContains(t, aws.StringValue(sealed.Parameter.Value), secret)

		opened, err := c.GetParameter(&ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
		require.NoError(t, err)
		assert.Equal(t, secret, aws.StringValue(opened.Parameter.Value))
	})

	t.Run("HierarchyAndPages", func(t *testing.T) {
		var direct, all []string
		for i := range 12 {
			name := fmt.Sprintf("/tree/p%02d", i)
			putString(t, c, name, "v")
			direct, all = append(direct, name), append(all, name)
		}
		putString(t, c, "/tree/sub/deep", "v")
		putString(t, c, "/treehouse", "v")
		all = append(all, "/tree/sub/deep")

		for recursive, want := range map[bool][]string{false: direct, true: all} {
			var got []string
			pages := 0
			err := c.GetParametersByPathPages(&ssm.GetParametersByPathInput{
				Path: aws.String("/tree"), Recursive: aws.Bool(recursive), MaxResults: aws.Int64(5),
			}, func(p *ssm.GetParametersByPathOutput, _ bool) bool {
				pages++
				got = append(got, names(p.Parameters)...)
				return true
			})
			require.NoError(t, err)
			assert.ElementsMatch(t, want, got, "recursive=%v", recursive)
			assert.Equal(t, 3, pages, "recursive=%v", recursive)
		}
	})

	t.Run("DescribeAndTags", func(t *testing.T) {
		_, err := c.PutParameter(&ssm.PutParameterInput{
			Name: aws.String("/tagged/a"), Value: aws.String("x,y"), Type: aws.String("StringList"),
			Tags: []*ssm.Tag{{Key: aws.String("env"), Value: aws.String("dev")}},
		})
		require.NoError(t, err)
		putString(t, c, "/tagged/b", "v")

		describe := func(key, option string, values ...string) []string {
			out, err := c.DescribeParameters(&ssm.DescribeParametersInput{ParameterFilters: []*ssm.ParameterStringFilter{
				{Key: aws.String("Path"), Values: aws.StringSlice([]string{"/tagged"})},
				{Key: aws.String(key), Option: aws.String(option), Values: aws.StringSlice(values)},
			}})
			require.NoError(t, err)
			var got []string
			for _, p := range out.Parameters {
				got = append(got, aws.StringValue(p.Name))
			}
			return got
		}
		assert.Equal(t, []string{"/tagged/a"}, describe("tag:env", "Equals", "dev"))
		assert.Equal(t, []string{"/tagged/a"}, describe("Type", "Equals", "StringList"))
		assert.ElementsMatch(t, []string{"/tagged/a", "/tagged/b"}, describe("Type", "BeginsWith", "String"))

		resource, parameter := aws.String("/tagged/a"), aws.String("Parameter")
		_, err = c.AddTagsToResource(&ssm.AddTagsToResourceInput{
			ResourceId: resource, ResourceType: parameter, Tags: []*ssm.Tag{{Key: aws.String("team"), Value: aws.String("core")}},
		})
		require.NoError(t, err)
		_, err = c.RemoveTagsFromResource(&ssm.RemoveTagsFromResourceInput{
			ResourceId: resource, ResourceType: parameter, TagKeys: aws.StringSlice([]string{"env"}),
		})
		require.NoError(t, err)
		tags, err := c.ListTagsForResource(&ssm.ListTagsForResourceInput{ResourceId: resource, ResourceType: parameter})
		require.NoError(t, err)
		assert.Equal(t, []*ssm.Tag{{Key: aws.String("team"), Value: aws.String("core")}}, tags.TagList)
		assert.Empty(t, describe("tag:env", "Equals", "dev"))
	})

	t.Run("BatchGetAndDelete", func(t *testing.T) {
		putString(t, c, "/batch/a", "1")
		putString(t, c, "/batch/b", "2")
		refs := aws.StringSlice([]string{"/batch/b", "/batch/missing", "/batch/a"})

		got, err := c.GetParameters(&ssm.GetParametersInput{Names: refs})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"/batch/a", "/batch/b"}, names(got.Parameters))
		assert.Equal(t, []string{"/batch/missing"}, aws.StringValueSlice(got.InvalidParameters))

		gone, err := c.DeleteParameters(&ssm.DeleteParametersInput{Names: refs})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"/batch/a", "/batch/b"}, aws.StringValueSlice(gone.DeletedParameters))
		assert.Equal(t, []string{"/batch/missing"}, aws.StringValueSlice(gone.InvalidParameters))
	})
}

// An input this version does not support fails with its code and stores nothing.
func TestUnsupportedInputsStoreNothing(t *testing.T) {
	env := harness.LoadEnv(t)
	c := newTenant(t, env, "ssm-refuse").Client.SSM
	expiration := `[{"Type":"Expiration","Version":"1.0","Attributes":{"Timestamp":"2099-01-01T00:00:00.000Z"}}]`

	for name, tc := range map[string]struct {
		code string
		edit func(*ssm.PutParameterInput)
	}{
		"advanced tier":     {"ValidationException", func(in *ssm.PutParameterInput) { in.Tier = aws.String("Advanced") }},
		"parameter policy":  {"InvalidPolicyTypeException", func(in *ssm.PutParameterInput) { in.Policies = aws.String(expiration) }},
		"image data type":   {"ValidationException", func(in *ssm.PutParameterInput) { in.DataType = aws.String("aws:ec2:image") }},
		"value over 4096":   {"ValidationException", func(in *ssm.PutParameterInput) { in.Value = aws.String(strings.Repeat("x", 4097)) }},
		"customer KMS key":  {"InvalidKeyId", func(in *ssm.PutParameterInput) { in.Type, in.KeyId = aws.String("SecureString"), aws.String("alias/mine") }},
		"reserved prefix":   {"AccessDeniedException", func(in *ssm.PutParameterInput) { in.Name = aws.String("/aws/refused") }},
		"trailing slash":    {"ValidationException", func(in *ssm.PutParameterInput) { in.Name = aws.String("/refused/") }},
		"pattern mismatch":  {"ParameterPatternMismatchException", func(in *ssm.PutParameterInput) { in.AllowedPattern = aws.String(`^\d+$`) }},
		"tag key with aws:": {"ValidationException", func(in *ssm.PutParameterInput) { in.Tags = []*ssm.Tag{{Key: aws.String("aws:x"), Value: aws.String("v")}} }},
	} {
		t.Run(name, func(t *testing.T) {
			in := &ssm.PutParameterInput{Name: aws.String("/refused/p"), Value: aws.String("value"), Type: aws.String("String")}
			tc.edit(in)
			harness.ExpectError(t, tc.code, func() error {
				_, err := c.PutParameter(in)
				return err
			})
			left, err := c.DescribeParameters(&ssm.DescribeParametersInput{})
			require.NoError(t, err)
			assert.Empty(t, left.Parameters)
		})
	}
}

// Accounts are isolated, and a Deny on a path holds however the path is written.
func TestAccessIsScoped(t *testing.T) {
	env := harness.LoadEnv(t)
	owner, other := newTenant(t, env, "ssm-owner"), newTenant(t, env, "ssm-other")
	putString(t, owner.Client.SSM, "/app/public/a", "open")
	putString(t, owner.Client.SSM, "/app/secret/b", "closed")

	harness.ExpectError(t, "ParameterNotFound", func() error {
		_, err := other.Client.SSM.GetParameter(&ssm.GetParameterInput{Name: aws.String("/app/public/a")})
		return err
	})
	seen, err := other.Client.SSM.DescribeParameters(&ssm.DescribeParametersInput{})
	require.NoError(t, err)
	assert.Empty(t, seen.Parameters)

	arn := func(path string) string {
		return fmt.Sprintf("arn:aws:ssm:%s:%s:parameter%s", aws.StringValue(owner.Client.SSM.Config.Region), owner.AccountID, path)
	}
	user := userWithPolicy(t, env, owner.Client.IAM, "ssm-reader",
		map[string]any{"Effect": "Allow", "Action": "ssm:*", "Resource": "*"},
		map[string]any{"Effect": "Deny", "Action": "ssm:*", "Resource": []string{arn("/app/secret"), arn("/app/secret/*")}},
	)
	got, err := user.GetParameter(&ssm.GetParameterInput{Name: aws.String("/app/public/a")})
	require.NoError(t, err)
	assert.Equal(t, "open", aws.StringValue(got.Parameter.Value))
	harness.ExpectError(t, "AccessDeniedException", func() error {
		_, err := user.GetParameter(&ssm.GetParameterInput{Name: aws.String("/app/secret/b")})
		return err
	})
	for _, path := range []string{"/app/secret", "/app/secret/"} {
		harness.ExpectError(t, "AccessDeniedException", func() error {
			_, err := user.GetParametersByPath(&ssm.GetParametersByPathInput{Path: aws.String(path)})
			return err
		})
	}
}

// A write through one gateway is read at once through each other gateway.
func TestEveryGatewayReadsTheSameStore(t *testing.T) {
	env := harness.LoadEnv(t)
	if len(env.NodeIPs) < 2 {
		t.Skip("needs more than one node")
	}
	c := newTenant(t, env, "ssm-nodes").Client.SSM
	for i, writer := range env.NodeIPs {
		name := fmt.Sprintf("/nodes/from%d", i)
		_, err := onNode(t, env, c, writer).PutParameter(&ssm.PutParameterInput{
			Name: aws.String(name), Value: aws.String(writer), Type: aws.String("SecureString"),
		})
		require.NoError(t, err, "put through %s", writer)
		for _, reader := range env.NodeIPs {
			got, err := onNode(t, env, c, reader).GetParameter(&ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
			require.NoError(t, err, "written through %s, read through %s", writer, reader)
			assert.Equal(t, writer, aws.StringValue(got.Parameter.Value))
		}
	}
}

// Account termination finds the parameters, removes them and finishes.
func TestAccountTerminationRemovesParameters(t *testing.T) {
	env := harness.LoadEnv(t)
	info := harness.SpxAdminAccountCreate(t, fmt.Sprintf("E2E ssm-close %d", time.Now().UnixNano()), "")
	c := harness.NewAccountCarousel().Add(t, env, "ssm-close", info).Client.SSM
	putString(t, c, "/close/a", "v")
	require.NotEmpty(t, accountKeys(t, env, info.AccountID))
	_, err := c.PutParameter(&ssm.PutParameterInput{Name: aws.String("/close/a"), Value: aws.String("v2"), Overwrite: aws.Bool(true)})
	require.NoError(t, err)

	plan := harness.SpxRun(t, false, "admin", "account", "delete", info.AccountID, "--name", info.AccountName, "--dry-run")
	assert.Contains(t, plan, "ssm-parameter")
	harness.SpxRun(t, false, "admin", "account", "delete", info.AccountID, "--name", info.AccountName, "--yes")
	assert.Empty(t, accountKeys(t, env, info.AccountID), "no record outlives the account")
}
