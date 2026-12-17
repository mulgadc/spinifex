package daemon

import (
	"context"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
)

// migrationWiring is what this daemon has installed for migration. Every
// daemon serves the participant routes and runs the cleanup loop; an enabled
// one also needs its executor. Without a config the setting is unknown.
func (d *Daemon) migrationWiring() capability.Wiring {
	if d.config == nil {
		never := func() bool { return false }
		return capability.Wiring{AdmissionSeal: never, ParticipantRoutes: never, CleanupLoop: never, Owner: never}
	}
	return migrationcleanup.Wiring(d.migrationCleanup.Load, d.config.Migration.Enabled,
		d.migrationCopyAdmits.Load, d.migrationCopyRunning.Load)
}

// migrationCapability answers the gateway's readiness probe for this daemon.
func (d *Daemon) migrationCapability(_ context.Context, req *migrationv1.CapabilityRequest, _ string) (*migrationv1.CapabilityReply, error) {
	return capability.Answer(migrationv1.RoleDaemon, d.node, d.migrationWiring().For(migrationv1.RoleDaemon), req)
}
