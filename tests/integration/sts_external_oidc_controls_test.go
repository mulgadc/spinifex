//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/golang-jwt/jwt/v5"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// localOIDCHost is the platform host that serves local EKS discovery.
const localOIDCHost = "gw.external-oidc.test"

// countedNetwork counts every lookup and dial the resolver makes.
func countedNetwork(cfg oidcdiscovery.Config) (oidcdiscovery.Config, *atomic.Int32) {
	var n atomic.Int32
	lookup, dial := cfg.LookupNetIP, cfg.DialContext
	cfg.LookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		n.Add(1)
		return lookup(ctx, network, host)
	}
	cfg.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		n.Add(1)
		return dial(ctx, network, addr)
	}
	return cfg, &n
}

func assumeWebIdentity(t *testing.T, gw *Gateway, roleARN, token string) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	t.Helper()
	return anonymousSTS(t, gw).AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(roleARN),
		RoleSessionName:  aws.String("oidc-control"),
		WebIdentityToken: aws.String(token),
	})
}

// removeClusterOIDC deletes a cluster's published keys, and its record when
// withMeta is set.
func removeClusterOIDC(t *testing.T, gw *Gateway, accountID, cluster string, withMeta bool) {
	t.Helper()
	js, err := jetstream.New(gw.NATSConn)
	require.NoError(t, err)
	ctx := context.Background()
	kv, err := ekscluster.OpenAccountBucket(ctx, js, accountID)
	require.NoError(t, err)
	require.NoError(t, kv.Delete(ctx, ekscluster.OIDCJWKSKey(cluster)))
	if withMeta {
		require.NoError(t, kv.Delete(ctx, ekscluster.ClusterMetaKey(cluster)))
	}
}

func oidcPins(t *testing.T, cli *iam.IAM, providerARN string) []string {
	t.Helper()
	got, err := cli.GetOpenIDConnectProvider(&iam.GetOpenIDConnectProviderInput{OpenIDConnectProviderArn: aws.String(providerARN)})
	require.NoError(t, err)
	return aws.StringValueSlice(got.ThumbprintList)
}

// TestSTSExternalOIDC_LocalNamespace proves that EKS-shaped issuers on the
// local discovery host never leave the platform, while the same path on
// another host is verified as an external provider.
func TestSTSExternalOIDC_LocalNamespace(t *testing.T) {
	gw := StartGateway(t)
	tenant := createTenantAccount(t, gw, "oidc-local")
	accountID := tenantAccountID(t, tenant)
	localIssuer := func(cluster string) string {
		issuer, err := ekscluster.ClusterOIDCIssuer("https://"+localOIDCHost, testRegion, accountID, cluster)
		require.NoError(t, err)
		return issuer
	}
	idp := startExternalOIDCFixtureAt(t, "/oidc/eks/"+testRegion+"/"+accountID+"/shared")
	cfg, network := countedNetwork(idp.network(nil))
	gw.UseExternalOIDC(cfg, []string{localOIDCHost}, 0)
	register := func(issuer, clientID string, pins ...string) (*iam.CreateOpenIDConnectProviderOutput, error) {
		return tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(issuer),
			ClientIDList:   aws.StringSlice([]string{clientID}),
			ThumbprintList: aws.StringSlice(pins),
		})
	}
	eksToken := func(key *ecdsa.PrivateKey, issuer string) string {
		return signWebIdentity(t, jwt.SigningMethodES256, key, issuer, eksControlAudience, "system:serviceaccount:default:reader")
	}

	t.Run("MissingClusterRefusedOffline", func(t *testing.T) {
		issuer := localIssuer("absent")
		_, err := register(issuer, eksControlAudience)
		requireAWSErrorCode(t, err, awserrors.ErrorIAMInvalidInput)
		_, err = tenant.IAM.GetOpenIDConnectProvider(&iam.GetOpenIDConnectProviderInput{
			OpenIDConnectProviderArn: aws.String("arn:aws:iam::" + accountID + ":oidc-provider/" + strings.TrimPrefix(issuer, "https://")),
		})
		requireAWSErrorCode(t, err, awserrors.ErrorIAMNoSuchEntity)
		require.Zero(t, network.Load(), "no lookup or dial for a local issuer")
	})

	t.Run("MissingKeysRefusedOffline", func(t *testing.T) {
		seedLocalClusterIssuer(t, gw, accountID, "keyless", localIssuer("keyless"))
		removeClusterOIDC(t, gw, accountID, "keyless", false)
		_, err := register(localIssuer("keyless"), eksControlAudience)
		requireAWSErrorCode(t, err, awserrors.ErrorIAMInvalidInput)
		require.Zero(t, network.Load(), "no lookup or dial for a local issuer")
	})

	t.Run("ClusterRemovedAfterRegistration", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		issuer := localIssuer("removed")
		seedClusterOIDC(t, gw, accountID, "removed", issuer, &key.PublicKey)
		provider, err := register(issuer, eksControlAudience, strings.Repeat("0", 40))
		require.NoError(t, err)
		roleARN := exchangeAndRead(t, gw, tenant, accountID, "local-removed-reader", aws.StringValue(provider.OpenIDConnectProviderArn),
			issuer, eksControlAudience, "system:serviceaccount:default:reader", eksToken(key, issuer), strings.TrimPrefix(issuer, "https://"))

		removeClusterOIDC(t, gw, accountID, "removed", false)
		out, err := assumeWebIdentity(t, gw, roleARN, eksToken(key, issuer))
		requireAWSErrorCode(t, err, awserrors.ErrorInvalidIdentityToken)
		require.Nil(t, out.Credentials)

		removeClusterOIDC(t, gw, accountID, "removed", true)
		out, err = assumeWebIdentity(t, gw, roleARN, eksToken(key, issuer))
		requireAWSErrorCode(t, err, awserrors.ErrorInvalidIdentityToken)
		require.Nil(t, out.Credentials)
		require.Zero(t, network.Load(), "the offline EKS path makes no lookup or dial")
	})

	t.Run("SamePathOnAnotherHostIsExternal", func(t *testing.T) {
		seedLocalClusterIssuer(t, gw, accountID, "shared", localIssuer("shared"))
		provider, err := register(idp.issuer, externalOIDCAudience, idp.thumbprint)
		require.NoError(t, err, "external issuer with a local cluster's path")
		exchangeAndRead(t, gw, tenant, accountID, "shared-path-reader", aws.StringValue(provider.OpenIDConnectProviderArn), idp.issuer,
			externalOIDCAudience, externalOIDCSubject, signWebIdentity(t, jwt.SigningMethodRS256, idp.key, idp.issuer, externalOIDCAudience, externalOIDCSubject), idp.issuer)
		require.Positive(t, network.Load(), "the external issuer was fetched")
	})
}

// TestSTSExternalOIDC_ThumbprintRotation rotates the pinned intermediate
// through an overlap and proves that each exchange uses the current pins.
func TestSTSExternalOIDC_ThumbprintRotation(t *testing.T) {
	gw := StartGateway(t)
	tenant := createTenantAccount(t, gw, "oidc-rotation")
	idp := startExternalOIDCFixture(t)
	gw.UseExternalOIDC(idp.network(nil), nil, 0)
	oldPin, newPin := idp.thumbprints[0], idp.thumbprints[1]

	provider, err := tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
		Url:            aws.String(idp.issuer),
		ClientIDList:   aws.StringSlice([]string{externalOIDCAudience}),
		ThumbprintList: aws.StringSlice([]string{oldPin}),
	})
	require.NoError(t, err)
	providerARN := aws.StringValue(provider.OpenIDConnectProviderArn)
	roleARN := createWebIdentityRole(t, tenant, "rotation-reader", providerARN, idp.issuer, externalOIDCAudience, externalOIDCSubject)
	token := signWebIdentity(t, jwt.SigningMethodRS256, idp.key, idp.issuer, externalOIDCAudience, externalOIDCSubject)
	exchange := func(chain int) error {
		idp.serveChain(chain)
		_, err := assumeWebIdentity(t, gw, roleARN, token)
		return err
	}
	setPins := func(cli *iam.IAM, pins ...string) error {
		_, err := cli.UpdateOpenIDConnectProviderThumbprint(&iam.UpdateOpenIDConnectProviderThumbprintInput{
			OpenIDConnectProviderArn: aws.String(providerARN),
			ThumbprintList:           aws.StringSlice(pins),
		})
		return err
	}

	require.NoError(t, exchange(0), "old chain with its pin")
	requireAWSErrorCode(t, exchange(1), awserrors.ErrorInvalidIdentityToken)

	require.NoError(t, setPins(tenant.IAM, oldPin, newPin))
	require.NoError(t, exchange(1), "new chain during overlap")
	require.NoError(t, exchange(0), "old chain during overlap")

	require.NoError(t, setPins(tenant.IAM, newPin))
	requireAWSErrorCode(t, exchange(0), awserrors.ErrorInvalidIdentityToken)
	require.NoError(t, exchange(1), "new chain after the old pin is removed")

	t.Run("NonHexPinRefusedBeforeUpdate", func(t *testing.T) {
		err := setPins(tenant.IAM, oldPin, strings.Repeat("z", 40))
		requireAWSErrorCode(t, err, awserrors.ErrorIAMInvalidInput)
		require.Equal(t, []string{newPin}, oidcPins(t, tenant.IAM, providerARN))
		require.NoError(t, exchange(1))
	})

	t.Run("UnauthorizedUpdateDenied", func(t *testing.T) {
		_, err := tenant.IAM.CreateUser(&iam.CreateUserInput{UserName: aws.String("pin-reader")})
		require.NoError(t, err)
		_, err = tenant.IAM.PutUserPolicy(&iam.PutUserPolicyInput{
			UserName:       aws.String("pin-reader"),
			PolicyName:     aws.String("read-provider"),
			PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:GetOpenIDConnectProvider","Resource":"*"}]}`),
		})
		require.NoError(t, err)
		key, err := tenant.IAM.CreateAccessKey(&iam.CreateAccessKeyInput{UserName: aws.String("pin-reader")})
		require.NoError(t, err)
		reader := gw.ClientsWithCreds(t, aws.StringValue(key.AccessKey.AccessKeyId), aws.StringValue(key.AccessKey.SecretAccessKey))

		requireAWSErrorCode(t, setPins(reader.IAM, oldPin), awserrors.ErrorAccessDenied)
		require.Equal(t, []string{newPin}, oidcPins(t, reader.IAM, providerARN))
	})

	t.Run("RootTrustedChainIgnoresNonmatchingPin", func(t *testing.T) {
		gw.UseExternalOIDC(idp.network(idp.root), nil, 0)
		require.NoError(t, exchange(0), "platform roots verify the chain; the pin does not apply")
	})

	t.Run("NonHexPinRefusedBeforeCreate", func(t *testing.T) {
		other := createTenantAccount(t, gw, "oidc-rotation-create")
		create := func(pin string) error {
			_, err := other.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
				Url:            aws.String(idp.issuer),
				ClientIDList:   aws.StringSlice([]string{externalOIDCAudience}),
				ThumbprintList: aws.StringSlice([]string{pin}),
			})
			return err
		}
		before := idp.requests.Load()
		requireAWSErrorCode(t, create(strings.Repeat("z", 40)), awserrors.ErrorIAMInvalidInput)
		require.Equal(t, before, idp.requests.Load(), "the refused create made no request")
		_, err := other.IAM.GetOpenIDConnectProvider(&iam.GetOpenIDConnectProviderInput{
			OpenIDConnectProviderArn: aws.String("arn:aws:iam::" + tenantAccountID(t, other) + ":oidc-provider/" + strings.TrimPrefix(idp.issuer, "https://")),
		})
		requireAWSErrorCode(t, err, awserrors.ErrorIAMNoSuchEntity)
		require.NoError(t, create(strings.Repeat("0", 40)), "a well-formed pin on a root-trusted endpoint")

		// The same issuer under another account's ARN does not reach this account's record.
		requireAWSErrorCode(t, setPins(other.IAM, oldPin), awserrors.ErrorIAMNoSuchEntity)
		otherARN := "arn:aws:iam::" + tenantAccountID(t, other) + ":oidc-provider/" + strings.TrimPrefix(idp.issuer, "https://")
		require.Equal(t, []string{strings.Repeat("0", 40)}, oidcPins(t, other.IAM, otherARN))
		require.Equal(t, []string{newPin}, oidcPins(t, tenant.IAM, providerARN))
	})
}

// TestSTSExternalOIDC_AudienceAndFetchControls covers client ID rules, the
// effective audience in role trust, an unreachable key set and the limit on
// concurrent external exchanges.
func TestSTSExternalOIDC_AudienceAndFetchControls(t *testing.T) {
	gw := StartGateway(t)
	tenant := createTenantAccount(t, gw, "oidc-audience")
	accountID := tenantAccountID(t, tenant)
	idp := startExternalOIDCFixture(t)
	gw.UseExternalOIDC(idp.network(nil), nil, 1)
	const registered = "registered-client"
	token := func(claims jwt.MapClaims) string {
		claims["iss"], claims["sub"] = idp.issuer, externalOIDCSubject
		return signWebIdentityClaims(t, jwt.SigningMethodRS256, idp.key, claims)
	}
	create := func(clientIDs ...string) (*iam.CreateOpenIDConnectProviderOutput, error) {
		return tenant.IAM.CreateOpenIDConnectProvider(&iam.CreateOpenIDConnectProviderInput{
			Url:            aws.String(idp.issuer),
			ClientIDList:   aws.StringSlice(clientIDs),
			ThumbprintList: aws.StringSlice([]string{idp.thumbprint}),
		})
	}

	_, err := create()
	requireAWSErrorCode(t, err, awserrors.ErrorIAMInvalidInput)
	_, err = tenant.IAM.GetOpenIDConnectProvider(&iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: aws.String("arn:aws:iam::" + accountID + ":oidc-provider/" + strings.TrimPrefix(idp.issuer, "https://")),
	})
	requireAWSErrorCode(t, err, awserrors.ErrorIAMNoSuchEntity)

	provider, err := create(registered)
	require.NoError(t, err)
	providerARN := aws.StringValue(provider.OpenIDConnectProviderArn)
	readerARN := createWebIdentityRole(t, tenant, "audience-reader", providerARN, idp.issuer, registered, externalOIDCSubject)

	t.Run("UnregisteredClientDespiteRoleTrust", func(t *testing.T) {
		roleARN := createWebIdentityRole(t, tenant, "unregistered-aud", providerARN, idp.issuer, "unregistered-client", externalOIDCSubject)
		out, err := assumeWebIdentity(t, gw, roleARN, token(jwt.MapClaims{"aud": "unregistered-client"}))
		requireAWSErrorCode(t, err, awserrors.ErrorInvalidIdentityToken)
		require.Nil(t, out.Credentials)
	})

	t.Run("AuthorizedPartyIsTheEffectiveAudience", func(t *testing.T) {
		azpToken := token(jwt.MapClaims{"aud": "raw-audience", "azp": registered})
		rawARN := createWebIdentityRole(t, tenant, "raw-aud", providerARN, idp.issuer, "raw-audience", externalOIDCSubject)
		out, err := assumeWebIdentity(t, gw, rawARN, azpToken)
		requireAWSErrorCode(t, err, awserrors.ErrorAccessDenied)
		require.Nil(t, out.Credentials)

		out, err = assumeWebIdentity(t, gw, readerARN, azpToken)
		require.NoError(t, err)
		require.Equal(t, registered, aws.StringValue(out.Audience))
		require.Equal(t, idp.issuer, aws.StringValue(out.Provider), "the full verified issuer")
	})

	t.Run("OriginalAudienceDenyWins", func(t *testing.T) {
		hostPath := strings.TrimPrefix(idp.issuer, "https://")
		trust := `{"Version":"2012-10-17","Statement":[` +
			`{"Effect":"Allow","Principal":{"Federated":"` + providerARN + `"},"Action":"sts:AssumeRoleWithWebIdentity",` +
			`"Condition":{"StringEquals":{"` + hostPath + `:aud":"` + registered + `","` + hostPath + `:sub":"` + externalOIDCSubject + `"}}},` +
			`{"Effect":"Deny","Principal":{"Federated":"` + providerARN + `"},"Action":"sts:AssumeRoleWithWebIdentity",` +
			`"Condition":{"StringEquals":{"` + hostPath + `:oaud":"raw-audience"}}}]}`
		role, err := tenant.IAM.CreateRole(&iam.CreateRoleInput{RoleName: aws.String("oaud-deny"), AssumeRolePolicyDocument: aws.String(trust)})
		require.NoError(t, err)
		out, err := assumeWebIdentity(t, gw, aws.StringValue(role.Role.Arn), token(jwt.MapClaims{"aud": "raw-audience", "azp": registered}))
		requireAWSErrorCode(t, err, awserrors.ErrorAccessDenied)
		require.Nil(t, out.Credentials)
	})

	t.Run("UnregisteredIssuerStartsNoFetch", func(t *testing.T) {
		before := idp.requests.Load()
		claims := jwt.MapClaims{"aud": registered, "iss": idp.issuer + "-other", "sub": externalOIDCSubject}
		out, err := assumeWebIdentity(t, gw, readerARN, signWebIdentityClaims(t, jwt.SigningMethodRS256, idp.key, claims))
		requireAWSErrorCode(t, err, awserrors.ErrorInvalidIdentityToken)
		require.Nil(t, out.Credentials)
		require.Equal(t, before, idp.requests.Load(), "an issuer with no provider record is not fetched")
	})

	t.Run("UnreachableKeySet", func(t *testing.T) {
		idp.keysDown.Store(true)
		defer idp.keysDown.Store(false)
		out, err := assumeWebIdentity(t, gw, readerARN, token(jwt.MapClaims{"aud": registered}))
		requireAWSErrorCode(t, err, awserrors.ErrorIDPCommunicationError)
		require.Nil(t, out.Credentials)
	})

	t.Run("ExchangeLimitStartsNoFetch", func(t *testing.T) {
		valid := token(jwt.MapClaims{"aud": registered})
		release := sync.OnceFunc(func() { close(idp.release) })
		defer release()
		idp.hold.Store(true)
		first := make(chan error, 1)
		go func() {
			_, err := assumeWebIdentity(t, gw, readerARN, valid)
			first <- err
		}()
		select {
		case <-idp.held:
		case err := <-first:
			t.Fatalf("the first exchange returned before its key fetch was held: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the first exchange did not reach the key fetch")
		}
		idp.hold.Store(false)
		before := idp.requests.Load()

		out, err := assumeWebIdentity(t, gw, readerARN, valid)
		requireAWSErrorCode(t, err, awserrors.ErrorThrottling)
		require.Nil(t, out.Credentials)
		require.Equal(t, before, idp.requests.Load(), "the refused exchange made no request")

		release()
		select {
		case err := <-first:
			require.NoError(t, err, "the held exchange completes")
		case <-time.After(10 * time.Second):
			t.Fatal("the held exchange did not complete")
		}
	})
}
