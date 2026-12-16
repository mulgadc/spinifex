package daemon

import (
	"context"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
)

// migrationWiring is what this daemon has installed for migration. A daemon
// that disables migration owns no copy work; an enabled one needs its executor.
// Without a config the setting is unknown, so the owner wiring is not proven.
func (d *Daemon) migrationWiring() capability.Wiring {
	return capability.Wiring{
		AdmissionSeal: func() bool {
			return d.config != nil && (!d.config.Migration.Enabled || d.migrationCopyAdmits.Load())
		},
		Owner: func() bool {
			return d.config != nil && (!d.config.Migration.Enabled || d.migrationCopyRunning.Load())
		},
	}
}

// migrationCapability answers the gateway's readiness probe for this daemon.
func (d *Daemon) migrationCapability(_ context.Context, req *migrationv1.CapabilityRequest, _ string) (*migrationv1.CapabilityReply, error) {
	return capability.Answer(migrationv1.RoleDaemon, d.node, d.migrationWiring().For(migrationv1.RoleDaemon), req)
}
