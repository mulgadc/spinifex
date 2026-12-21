//go:build !hostedlab

package oidcdiscovery

import "net/netip"

type labConfig struct{}

type labRoute struct{}

func newLabRoute(labConfig) labRoute { return labRoute{} }

// labDestination never pins a destination in the default build.
func (r *Resolver) labDestination(_, port string) ([]netip.Addr, string, bool, error) {
	return nil, port, false, nil
}
