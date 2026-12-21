package sts

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/golang-jwt/jwt/v5"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// defaultExternalExchanges caps concurrent external exchanges per gateway.
const defaultExternalExchanges = 16

// externalAlgs are the AWS-supported signature algorithms for external issuers.
var externalAlgs = []string{"RS256", "RS384", "RS512", "ES256", "ES384", "ES512"}

// ExternalOIDCResolver fetches and verifies an external issuer's metadata.
type ExternalOIDCResolver interface {
	Resolve(ctx context.Context, issuer string, thumbprints []string) (*oidcdiscovery.Provider, error)
}

// SetExternalOIDC enables exchange of tokens from external issuers. local
// selects the offline EKS path by exact issuer; maxInFlight <= 0 uses the
// default cap. Must be called before requests are handled.
func (s *STSServiceImpl) SetExternalOIDC(local iamdomain.LocalOIDC, external ExternalOIDCResolver, maxInFlight int) {
	if maxInFlight <= 0 {
		maxInFlight = defaultExternalExchanges
	}
	s.localOIDC = local
	s.externalOIDC = external
	s.externalSlots = make(chan struct{}, maxInFlight)
}

// verifiedWebIdentity is a verified token and the values the exchange uses.
type verifiedWebIdentity struct {
	claims *webIdentityClaims
	// audience is the effective audience that {issuer}:aud matches.
	audience []string
	// provider is the Provider value of the response.
	provider string
	// external is true when an external issuer's keys verified the token.
	external bool
	// methods is the verified amr list of an external token, or nil when the
	// claim is missing or is not a list of non-empty strings.
	methods []string
}

// verifyWebIdentityToken verifies rawToken. With external issuers enabled, the
// role account must register the issuer before any cluster state is read.
func (s *STSServiceImpl) verifyWebIdentityToken(ctx context.Context, roleAccountID, roleARN, rawToken string) (*verifiedWebIdentity, error) {
	if s.externalOIDC == nil || s.localOIDC.Clusters == nil {
		return s.verifyClusterWebIdentity(ctx, roleAccountID, roleARN, rawToken)
	}
	unverified := &webIdentityClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(rawToken, unverified); err != nil || unverified.Issuer == "" {
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}
	issuer := unverified.Issuer
	hostPath, err := iamdomain.OIDCProviderHostPathFromURL(issuer)
	if err != nil {
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}
	provider, err := s.iamSvc.GetOpenIDConnectProvider(roleAccountID, &iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: aws.String(iamdomain.OIDCProviderARN(roleAccountID, hostPath)),
	})
	if err != nil {
		if awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity) {
			slog.Warn("AssumeRoleWithWebIdentity: issuer not registered", "role_arn", roleARN, "issuer_host", oidcdiscovery.LogHost(issuer))
			return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
		}
		return nil, fmt.Errorf("read OIDC provider: %w", err)
	}
	if aws.StringValue(provider.Url) != issuer {
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}

	path, err := iamdomain.ClassifyOIDCIssuer(ctx, s.localOIDC, issuer)
	if err != nil {
		return nil, fmt.Errorf("look up local OIDC issuer: %w", err)
	}
	switch path {
	case iamdomain.OIDCIssuerLocal:
		return s.verifyClusterWebIdentity(ctx, roleAccountID, roleARN, rawToken)
	case iamdomain.OIDCIssuerLocalUnavailable:
		slog.Warn("AssumeRoleWithWebIdentity: local issuer has no published cluster or keys",
			"role_arn", roleARN, "issuer_host", oidcdiscovery.LogHost(issuer))
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	case iamdomain.OIDCIssuerExternal:
	}
	return s.verifyExternalWebIdentity(ctx, roleARN, rawToken, issuer, provider)
}

// verifyExternalWebIdentity verifies a token against the registered provider,
// with keys fetched now from the issuer.
func (s *STSServiceImpl) verifyExternalWebIdentity(ctx context.Context, roleARN, rawToken, issuer string, provider *iam.GetOpenIDConnectProviderOutput) (*verifiedWebIdentity, error) {
	select {
	case s.externalSlots <- struct{}{}:
		defer func() { <-s.externalSlots }()
	default:
		slog.Warn("AssumeRoleWithWebIdentity: external exchange limit reached", "issuer_host", oidcdiscovery.LogHost(issuer))
		return nil, errors.New(awserrors.ErrorThrottling)
	}

	resolved, err := s.externalOIDC.Resolve(ctx, issuer, aws.StringValueSlice(provider.ThumbprintList))
	if err != nil {
		slog.Warn("AssumeRoleWithWebIdentity: external issuer refused", "role_arn", roleARN, "issuer_host", oidcdiscovery.LogHost(issuer), "err", err)
		if errors.Is(err, oidcdiscovery.ErrUnreachable) {
			return nil, errors.New(awserrors.ErrorIDPCommunicationError)
		}
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}

	claims := &webIdentityClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods(externalAlgs),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(issuer),
	)
	if _, err := parser.ParseWithClaims(rawToken, claims, externalKeyFunc(resolved.Keys)); err != nil {
		slog.Warn("AssumeRoleWithWebIdentity: token verify failed", "role_arn", roleARN, "err", err)
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}
	if claims.Subject == "" {
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}

	audience := effectiveAudience(claims)
	clientIDs := aws.StringValueSlice(provider.ClientIDList)
	if !slices.ContainsFunc(audience, func(a string) bool { return slices.Contains(clientIDs, a) }) {
		slog.Warn("AssumeRoleWithWebIdentity: audience is not a registered client ID",
			"role_arn", roleARN, "issuer_host", oidcdiscovery.LogHost(issuer), "aud", audience)
		return nil, errors.New(awserrors.ErrorInvalidIdentityToken)
	}
	return &verifiedWebIdentity{claims: claims, audience: audience, provider: issuer, external: true,
		methods: verifiedMethods(claims.Methods)}, nil
}

// verifiedMethods returns the amr claim when it is a JSON array of non-empty
// strings. Any other shape returns nil, so no method condition can hold.
func verifiedMethods(raw json.RawMessage) []string {
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil || elems == nil {
		return nil
	}
	methods := make([]string, 0, len(elems))
	for _, e := range elems {
		var m string
		if json.Unmarshal(e, &m) != nil || m == "" {
			return nil
		}
		methods = append(methods, m)
	}
	return methods
}

// effectiveAudience is azp when the token carries it, and aud otherwise.
func effectiveAudience(claims *webIdentityClaims) []string {
	if claims.AuthorizedParty != "" {
		return []string{claims.AuthorizedParty}
	}
	return []string(claims.Audience)
}

// externalKeyFunc selects the key with the token's kid whose type, curve and
// declared alg fit the token's alg.
func externalKeyFunc(keys []oidcdiscovery.Key) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("missing kid header")
		}
		alg := t.Method.Alg()
		for _, k := range keys {
			if k.KID == kid && (k.Alg == "" || k.Alg == alg) && keyFitsAlg(k.Public, alg) {
				return k.Public, nil
			}
		}
		return nil, fmt.Errorf("no key fits kid %q and alg %s", kid, alg)
	}
}

func keyFitsAlg(pub any, alg string) bool {
	switch key := pub.(type) {
	case *rsa.PublicKey:
		return alg == "RS256" || alg == "RS384" || alg == "RS512"
	case *ecdsa.PublicKey:
		switch alg {
		case "ES256":
			return key.Curve == elliptic.P256()
		case "ES384":
			return key.Curve == elliptic.P384()
		case "ES512":
			return key.Curve == elliptic.P521()
		}
	}
	return false
}
