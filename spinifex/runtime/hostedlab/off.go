//go:build !hostedlab

// Package hostedlab holds the opt-in lab profile for the hosted console
// sign-in. Only a build with the hostedlab tag reads a profile; this default
// build has no profile, no issuer route and no change to external egress.
package hostedlab

import (
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/spinifexui"
)

// Console returns no hosted sign-in, so the console keeps its existing entry.
func Console(string, string) (*spinifexui.HostedSignIn, error) { return nil, nil }

// ExternalOIDC leaves the gateway issuer network unchanged.
func ExternalOIDC(*oidcdiscovery.Config) error { return nil }

// BrandingRole returns no role, so only IAM users may change the branding.
func BrandingRole() (string, error) { return "", nil }

// BoundedNetworkHistory keeps the existing network-test history read.
func BoundedNetworkHistory() (bool, error) { return false, nil }
