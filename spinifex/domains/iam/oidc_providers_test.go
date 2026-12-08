package iam

import (
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

const testIssuer = "https://10.0.0.1:9999/oidc/eks/ap-southeast-2/000000000001/h1"

func TestCreateOpenIDConnectProvider(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"

	out, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String(testIssuer),
		ClientIDList: aws.StringSlice([]string{"sts.amazonaws.com"}),
	})
	if err != nil {
		t.Fatalf("CreateOpenIDConnectProvider: %v", err)
	}

	wantARN := OIDCProviderARN(acct, strings.TrimPrefix(testIssuer, "https://"))
	if aws.StringValue(out.OpenIDConnectProviderArn) != wantARN {
		t.Fatalf("ARN = %q, want %q", aws.StringValue(out.OpenIDConnectProviderArn), wantARN)
	}

	// The registry key STS reads must now exist for this exact issuer.
	kv, err := svc.js.KeyValue(t.Context(), IAMAccountBucketName(acct))
	if err != nil {
		t.Fatalf("open account bucket: %v", err)
	}
	if _, err := kv.Get(t.Context(), OIDCProviderKey(testIssuer)); err != nil {
		t.Fatalf("provider key not written for issuer: %v", err)
	}
}

func TestCreateOpenIDConnectProvider_Idempotent(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"
	in := &iam.CreateOpenIDConnectProviderInput{Url: aws.String(testIssuer)}

	if _, err := svc.CreateOpenIDConnectProvider(acct, in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, err := svc.CreateOpenIDConnectProvider(acct, in)
	if err == nil || awserrors.ValidErrorCodeFromError(err) != awserrors.ErrorIAMEntityAlreadyExists {
		t.Fatalf("duplicate create err = %v, want EntityAlreadyExists", err)
	}
}

func TestCreateOpenIDConnectProvider_InvalidURL(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	for _, bad := range []string{"", "http://insecure.example", "://nohost", "ftp://x"} {
		_, err := svc.CreateOpenIDConnectProvider("000000000001",
			&iam.CreateOpenIDConnectProviderInput{Url: aws.String(bad)})
		if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMInvalidInput {
			t.Fatalf("url %q: err = %v, want InvalidInput", bad, err)
		}
	}
}

func TestCreateOpenIDConnectProvider_RefusesIssuerSTSCannotVerify(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"

	_, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String("https://token.actions.githubusercontent.com"),
		ClientIDList: aws.StringSlice([]string{"sts.amazonaws.com"}),
	})
	requireIAMError(t, err, awserrors.ErrorIAMInvalidInput,
		"The specified value for url is invalid: only Spinifex EKS cluster issuers are supported, "+
			"because tokens from other issuers cannot be verified: issuer path must be /oidc/eks/{region}/{accountID}/{clusterName}")
	out, err := svc.ListOpenIDConnectProviders(acct, &iam.ListOpenIDConnectProvidersInput{})
	require.NoError(t, err)
	assert.Empty(t, out.OpenIDConnectProviderList, "Q-247.5: a refused issuer must not be stored")

	_, err = svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String(testIssuer),
		ClientIDList: aws.StringSlice([]string{"sts.amazonaws.com"}),
	})
	require.NoError(t, err, "Q-247.5: a cluster-local issuer must still register")
}

func TestGetOpenIDConnectProvider(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"
	created, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String(testIssuer),
		ClientIDList: aws.StringSlice([]string{"sts.amazonaws.com"}),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := svc.GetOpenIDConnectProvider(acct, &iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: created.OpenIDConnectProviderArn,
	})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if aws.StringValue(got.Url) != testIssuer {
		t.Fatalf("Url = %q, want %q", aws.StringValue(got.Url), testIssuer)
	}
	if len(got.ClientIDList) != 1 || aws.StringValue(got.ClientIDList[0]) != "sts.amazonaws.com" {
		t.Fatalf("ClientIDList = %v", aws.StringValueSlice(got.ClientIDList))
	}
}

// TestGetOpenIDConnectProvider_UrlIsParseableWithAPort reproduces what a caller
// does with the returned URL: parse it, force the https scheme, and compare
// against what it sent. Stripping the scheme from an issuer carrying a port
// makes the value unparseable, so the comparison can never succeed.
func TestGetOpenIDConnectProvider_UrlIsParseableWithAPort(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"
	created, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String(testIssuer),
		ClientIDList: aws.StringSlice([]string{"sts.amazonaws.com"}),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := svc.GetOpenIDConnectProvider(acct, &iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: created.OpenIDConnectProviderArn,
	})
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	readBack, err := url.Parse(aws.StringValue(got.Url))
	if err != nil {
		t.Fatalf("returned Url is not parseable: %v", err)
	}
	readBack.Scheme = "https"
	if readBack.String() != testIssuer {
		t.Fatalf("read-back URL = %q, want %q", readBack.String(), testIssuer)
	}
}

func TestGetOpenIDConnectProvider_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	_, err := svc.GetOpenIDConnectProvider("000000000001", &iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: aws.String(OIDCProviderARN("000000000001", "10.0.0.1:9999/oidc/eks/x/y/z")),
	})
	if err == nil || awserrors.ValidErrorCodeFromError(err) != awserrors.ErrorIAMNoSuchEntity {
		t.Fatalf("err = %v, want NoSuchEntity", err)
	}
}

func TestListOpenIDConnectProviders(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"

	// Empty account (bucket not yet created) lists nothing, not an error.
	empty, err := svc.ListOpenIDConnectProviders(acct, &iam.ListOpenIDConnectProvidersInput{})
	if err != nil {
		t.Fatalf("list empty: %v", err)
	}
	if len(empty.OpenIDConnectProviderList) != 0 {
		t.Fatalf("empty list = %d entries", len(empty.OpenIDConnectProviderList))
	}

	issuers := []string{testIssuer, "https://10.0.0.1:9999/oidc/eks/ap-southeast-2/000000000001/h2"}
	for _, iss := range issuers {
		if _, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{Url: aws.String(iss)}); err != nil {
			t.Fatalf("create %s: %v", iss, err)
		}
	}

	out, err := svc.ListOpenIDConnectProviders(acct, &iam.ListOpenIDConnectProvidersInput{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(out.OpenIDConnectProviderList) != 2 {
		t.Fatalf("list = %d entries, want 2", len(out.OpenIDConnectProviderList))
	}
	want := map[string]bool{
		OIDCProviderARN(acct, strings.TrimPrefix(issuers[0], "https://")): true,
		OIDCProviderARN(acct, strings.TrimPrefix(issuers[1], "https://")): true,
	}
	for _, e := range out.OpenIDConnectProviderList {
		if !want[aws.StringValue(e.Arn)] {
			t.Fatalf("unexpected ARN %q", aws.StringValue(e.Arn))
		}
	}
}

func TestDeleteOpenIDConnectProvider(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	acct := "000000000001"
	created, err := svc.CreateOpenIDConnectProvider(acct, &iam.CreateOpenIDConnectProviderInput{Url: aws.String(testIssuer)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := svc.DeleteOpenIDConnectProvider(acct, &iam.DeleteOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: created.OpenIDConnectProviderArn,
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// Second delete is NoSuchEntity.
	_, err = svc.DeleteOpenIDConnectProvider(acct, &iam.DeleteOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: created.OpenIDConnectProviderArn,
	})
	if err == nil || awserrors.ValidErrorCodeFromError(err) != awserrors.ErrorIAMNoSuchEntity {
		t.Fatalf("second delete err = %v, want NoSuchEntity", err)
	}
}

func TestIssuerProviderARNRoundTrip(t *testing.T) {
	t.Parallel()
	arn := OIDCProviderARN("000000000001", strings.TrimPrefix(testIssuer, "https://"))
	got, err := issuerFromOIDCProviderARN(arn)
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if got != testIssuer {
		t.Fatalf("round-trip issuer = %q, want %q", got, testIssuer)
	}
	if OIDCProviderKey(got) != OIDCProviderKey(testIssuer) {
		t.Fatal("round-trip key mismatch")
	}
}

// The messages are the ones AWS returned; the lists are checked before the Url.
func TestCreateOpenIDConnectProvider_ListEntryLengths(t *testing.T) {
	t.Parallel()
	const (
		clientIDMsg   = "1 validation error detected: Value at 'clientIDList' failed to satisfy constraint: Member must satisfy constraint: [Member must have length less than or equal to 255, Member must have length greater than or equal to 1]"
		thumbprintMsg = "1 validation error detected: Value at 'thumbprintList' failed to satisfy constraint: Member must satisfy constraint: [Member must have length less than or equal to 40, Member must have length greater than or equal to 40]"
	)
	thumbprint := strings.Repeat("9", 40)
	cases := []struct {
		name        string
		clientIDs   []string
		thumbprints []string
		wantMsg     string
	}{
		{"empty client ID", []string{"sts.amazonaws.com", ""}, []string{thumbprint}, clientIDMsg},
		{"256-character client ID", []string{strings.Repeat("c", 256)}, []string{thumbprint}, clientIDMsg},
		{"39-character thumbprint", []string{"sts.amazonaws.com"}, []string{strings.Repeat("9", 39)}, thumbprintMsg},
		{"41-character thumbprint", []string{"sts.amazonaws.com"}, []string{thumbprint, strings.Repeat("9", 41)}, thumbprintMsg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := setupTestIAMService(t)
			_, err := svc.CreateOpenIDConnectProvider(testAccountID, &iam.CreateOpenIDConnectProviderInput{
				Url: aws.String("http://not-https.example.com"), ClientIDList: aws.StringSlice(tc.clientIDs), ThumbprintList: aws.StringSlice(tc.thumbprints),
			})
			requireIAMError(t, err, awserrors.ErrorValidationError, tc.wantMsg)
		})
	}

	svc := setupTestIAMService(t)
	_, err := svc.CreateOpenIDConnectProvider(testAccountID, &iam.CreateOpenIDConnectProviderInput{
		Url:            aws.String(testIssuer),
		ClientIDList:   aws.StringSlice([]string{"c", strings.Repeat("c", 255)}),
		ThumbprintList: aws.StringSlice([]string{thumbprint}),
	})
	if err != nil {
		t.Fatalf("entries at the length bounds: %v", err)
	}
}

func TestUpdateOpenIDConnectProviderThumbprint(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	oldPin, newPin := strings.Repeat("a", 40), strings.Repeat("b", 40)
	out, err := svc.CreateOpenIDConnectProvider(testAccountID, &iam.CreateOpenIDConnectProviderInput{
		Url:            aws.String(testIssuer),
		ClientIDList:   aws.StringSlice([]string{"sts.amazonaws.com"}),
		ThumbprintList: aws.StringSlice([]string{oldPin}),
	})
	require.NoError(t, err)
	arn := out.OpenIDConnectProviderArn
	update := func(pins ...string) error {
		_, err := svc.UpdateOpenIDConnectProviderThumbprint(testAccountID, &iam.UpdateOpenIDConnectProviderThumbprintInput{
			OpenIDConnectProviderArn: arn, ThumbprintList: aws.StringSlice(pins),
		})
		return err
	}
	pins := func() []string {
		got, err := svc.GetOpenIDConnectProvider(testAccountID, &iam.GetOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn})
		require.NoError(t, err)
		return aws.StringValueSlice(got.ThumbprintList)
	}

	require.NoError(t, update(oldPin, newPin))
	assert.Equal(t, []string{oldPin, newPin}, pins(), "overlap holds both pins")
	require.NoError(t, update(newPin))
	assert.Equal(t, []string{newPin}, pins(), "the update replaces the list")

	nonHex := strings.Repeat("g", 40)
	requireIAMError(t, update(oldPin, nonHex), awserrors.ErrorIAMInvalidInput,
		"Thumbprint list contains a value that is not a 40-character hexadecimal SHA-1 thumbprint.")
	six := []string{oldPin, newPin, strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40), strings.Repeat("f", 40)}
	requireIAMError(t, update(six...), awserrors.ErrorValidationError,
		"1 validation error detected: Value at 'thumbprintList' failed to satisfy constraint: Member must have length less than or equal to 5")
	assert.Equal(t, []string{newPin}, pins(), "a refused update leaves the pins unchanged")

	_, err = svc.UpdateOpenIDConnectProviderThumbprint(testAccountID, &iam.UpdateOpenIDConnectProviderThumbprintInput{
		OpenIDConnectProviderArn: aws.String(OIDCProviderARN(testAccountID, "missing.example.com")),
		ThumbprintList:           aws.StringSlice([]string{newPin}),
	})
	require.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "unknown provider: %v", err)

	hostPath, err := OIDCProviderHostPathFromARN(aws.StringValue(arn))
	require.NoError(t, err)
	_, err = svc.UpdateOpenIDConnectProviderThumbprint(testAccountID, &iam.UpdateOpenIDConnectProviderThumbprintInput{
		OpenIDConnectProviderArn: aws.String(OIDCProviderARN("999999999999", hostPath)),
		ThumbprintList:           aws.StringSlice([]string{oldPin}),
	})
	require.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "another account's ARN: %v", err)
	assert.Equal(t, []string{newPin}, pins(), "an ARN for another account leaves the pins unchanged")
}
