package iam

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// ClusterIssuerLookup reports the issuer a local EKS cluster publishes.
// Not found is ("", false, nil).
type ClusterIssuerLookup interface {
	LookupClusterOIDCIssuer(ctx context.Context, accountID, clusterName string) (issuer string, found bool, err error)
}

// ExternalOIDCResolver fetches and verifies an external issuer's metadata.
type ExternalOIDCResolver interface {
	Resolve(ctx context.Context, issuer string, thumbprints []string) (*oidcdiscovery.Provider, error)
}

// SetOIDCIssuers lets registration accept external issuers. Without it only
// EKS-shaped issuers are accepted. Must be called before requests are handled.
func (s *IAMServiceImpl) SetOIDCIssuers(local ClusterIssuerLookup, external ExternalOIDCResolver) {
	s.clusterIssuers = local
	s.externalOIDC = external
}

// IsLocalOIDCIssuer reports whether issuer is exactly the issuer a local EKS
// cluster publishes. Such an issuer is verified offline.
func IsLocalOIDCIssuer(ctx context.Context, local ClusterIssuerLookup, issuer string) (bool, error) {
	accountID, clusterName, err := ParseEKSIssuerURL(issuer)
	if err != nil {
		return false, nil //nolint:nilerr // An issuer outside the EKS shape is not local.
	}
	published, found, err := local.LookupClusterOIDCIssuer(ctx, accountID, clusterName)
	if err != nil {
		return false, err
	}
	return found && published == issuer, nil
}

// checkOIDCProviderIssuer validates issuer before its record is written and
// returns the thumbprint list to store.
func (s *IAMServiceImpl) checkOIDCProviderIssuer(ctx context.Context, issuer string, clientIDs, thumbprints []string) ([]string, error) {
	if s.externalOIDC == nil || s.clusterIssuers == nil {
		// STS verifies tokens only from Spinifex EKS issuers here, so refuse any other.
		if _, _, err := ParseEKSIssuerURL(issuer); err != nil {
			slog.Debug("CreateOpenIDConnectProvider: issuer not cluster-local", "url", issuer, "err", err)
			return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
				"The specified value for url is invalid: only Spinifex EKS cluster issuers are supported, because tokens from other issuers cannot be verified: %v", err)
		}
		return thumbprints, nil
	}

	local, err := IsLocalOIDCIssuer(ctx, s.clusterIssuers, issuer)
	if err != nil {
		return nil, fmt.Errorf("look up local OIDC issuer: %w", err)
	}
	if local {
		return thumbprints, nil
	}
	if len(clientIDs) == 0 {
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"ClientIDList must contain at least one client ID for an external OpenID Connect provider.")
	}

	provider, err := s.externalOIDC.Resolve(ctx, issuer, thumbprints)
	if err != nil {
		slog.Info("CreateOpenIDConnectProvider: external issuer refused", "url", issuer, "err", err)
		if errors.Is(err, oidcdiscovery.ErrUnreachable) {
			return nil, errors.New(awserrors.ErrorIAMOpenIDIdPCommunication)
		}
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"The specified value for url is invalid: the OpenID Connect provider could not be verified: %v", err)
	}
	if len(thumbprints) > 0 {
		return thumbprints, nil
	}

	// Without a list, keep only thumbprints from connections the platform roots verified.
	var derived []string
	for _, ep := range []oidcdiscovery.EndpointTLS{provider.DiscoveryTLS, provider.KeySetTLS} {
		if ep.RootTrusted && ep.TopIntermediateThumbprint != "" && !slices.Contains(derived, ep.TopIntermediateThumbprint) {
			derived = append(derived, ep.TopIntermediateThumbprint)
		}
	}
	return derived, nil
}
