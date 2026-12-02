package dns

import (
	"log/slog"
	"strings"

	nsconfig "github.com/mulgadc/northstar/pkg/config"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
)

// HostsZone reports whether the most specific zone northstar serves for domain
// or a parent of it passes usable. A zone the caller may not use never falls
// through to a parent, and nor does a zone that cannot be read. An unknown answer
// is false, never an error.
func HostsZone(cfg *config.Config, domain string, usable func(zone string) bool) bool {
	zoneCfg, ok := zoneS3Config(cfg)
	if !ok {
		return false
	}

	domain = strings.ToLower(strings.TrimSpace(domain))
	domain = strings.TrimSuffix(domain, ".")
	if domain == "" {
		return false
	}
	labels := strings.Split(domain, ".")

	// Walk parent labels longest-first: the most specific zone that exists
	// decides. Stop once fewer than two labels remain so a bare TLD ("com") is
	// never queried as a candidate zone on its own.
	for len(labels) >= 2 {
		zone := strings.Join(labels, ".")
		_, exists, err := nsconfig.ReadZoneRaw(zoneCfg.s3, zone)
		if err != nil {
			// The unread zone may serve the name, so a parent must not decide.
			slog.Warn("dns: HostsZone lookup failed, treating as not hosted", "zone", zone, "error", err)
			return false
		}
		if exists {
			return usable(zone)
		}
		labels = labels[1:]
	}
	return false
}
