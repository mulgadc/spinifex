package iam

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// ClusterIssuerLookup reads the issuer and keys a local EKS cluster
// publishes. Not found is a zero value with found false and a nil error.
type ClusterIssuerLookup interface {
	LookupClusterOIDCIssuer(ctx context.Context, accountID, clusterName string) (issuer string, found bool, err error)
	LookupClusterJWKS(ctx context.Context, accountID, clusterName string) (jwks []byte, found bool, err error)
}

// LocalOIDC selects the offline EKS path. Hosts are the platform hosts that
// serve EKS discovery; an EKS-shaped issuer on one of them stays local.
type LocalOIDC struct {
	Clusters ClusterIssuerLookup
	Hosts    []string
}

// OIDCIssuerPath is the verification path for an issuer.
type OIDCIssuerPath int

const (
	// OIDCIssuerExternal is verified with keys fetched from the issuer.
	OIDCIssuerExternal OIDCIssuerPath = iota
	// OIDCIssuerLocal is a published local cluster issuer with keys.
	OIDCIssuerLocal
	// OIDCIssuerLocalUnavailable is in the local namespace without a
	// published cluster or keys. It is refused with no outbound fetch.
	OIDCIssuerLocalUnavailable
)

// ExternalOIDCResolver fetches and verifies an external issuer's metadata.
type ExternalOIDCResolver interface {
	Resolve(ctx context.Context, issuer string, thumbprints []string) (*oidcdiscovery.Provider, error)
}

// SetOIDCIssuers lets registration accept external issuers. Without it only
// EKS-shaped issuers are accepted. Must be called before requests are handled.
func (s *IAMServiceImpl) SetOIDCIssuers(local LocalOIDC, external ExternalOIDCResolver) {
	s.localOIDC = local
	s.externalOIDC = external
}

// ClassifyOIDCIssuer selects the path for issuer. A cluster's exact published
// issuer is local; another EKS-shaped issuer is local only on a local host.
func ClassifyOIDCIssuer(ctx context.Context, local LocalOIDC, issuer string) (OIDCIssuerPath, error) {
	accountID, clusterName, err := ParseEKSIssuerURL(issuer)
	if err != nil {
		return OIDCIssuerExternal, nil //nolint:nilerr // An issuer outside the EKS shape is external.
	}
	published, found, err := local.Clusters.LookupClusterOIDCIssuer(ctx, accountID, clusterName)
	if err != nil {
		return 0, err
	}
	if found && published == issuer {
		_, hasKeys, err := local.Clusters.LookupClusterJWKS(ctx, accountID, clusterName)
		if err != nil {
			return 0, err
		}
		if hasKeys {
			return OIDCIssuerLocal, nil
		}
		return OIDCIssuerLocalUnavailable, nil
	}
	u, err := url.Parse(issuer)
	if err != nil {
		return 0, err
	}
	if slices.Contains(local.Hosts, oidcdiscovery.NormalizeHost(u.Hostname())) {
		return OIDCIssuerLocalUnavailable, nil
	}
	return OIDCIssuerExternal, nil
}

// checkOIDCProviderIssuer validates issuer before its record is written and
// returns the thumbprint list to store.
func (s *IAMServiceImpl) checkOIDCProviderIssuer(ctx context.Context, issuer string, clientIDs, thumbprints []string) ([]string, error) {
	if s.externalOIDC == nil || s.localOIDC.Clusters == nil {
		// STS verifies tokens only from Spinifex EKS issuers here, so refuse any other.
		if _, _, err := ParseEKSIssuerURL(issuer); err != nil {
			slog.Debug("CreateOpenIDConnectProvider: issuer not cluster-local", "host", oidcdiscovery.LogHost(issuer), "err", err)
			return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
				"The specified value for url is invalid: only Spinifex EKS cluster issuers are supported, because tokens from other issuers cannot be verified: %v", err)
		}
		return thumbprints, nil
	}

	path, err := ClassifyOIDCIssuer(ctx, s.localOIDC, issuer)
	if err != nil {
		return nil, fmt.Errorf("look up local OIDC issuer: %w", err)
	}
	switch path {
	case OIDCIssuerLocal:
		return thumbprints, nil
	case OIDCIssuerLocalUnavailable:
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"The specified value for url is invalid: no local EKS cluster publishes this issuer and its keys.")
	case OIDCIssuerExternal:
	}
	if len(clientIDs) == 0 {
		return nil, awserrors.Errorf(awserrors.ErrorIAMInvalidInput,
			"ClientIDList must contain at least one client ID for an external OpenID Connect provider.")
	}
	if err := validateOIDCThumbprintHex(thumbprints); err != nil {
		return nil, err
	}

	provider, err := s.externalOIDC.Resolve(ctx, issuer, thumbprints)
	if err != nil {
		slog.Info("CreateOpenIDConnectProvider: external issuer refused", "host", oidcdiscovery.LogHost(issuer), "err", err)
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
