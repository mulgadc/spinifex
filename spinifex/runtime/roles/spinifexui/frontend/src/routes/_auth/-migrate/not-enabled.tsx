import { Link } from "@tanstack/react-router"

import { BetaBadge } from "@/components/beta-badge"
import { Button } from "@/components/ui/button"

// A direct link to the area on a node without the migration API. It imports
// nothing from the area, so the page loads no migration code.
export function MigrationNotEnabled() {
  return (
    <div data-testid="migration-not-enabled">
      <div className="mb-6 flex items-center gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">
          Migrate from AWS
        </h1>
        <BetaBadge />
      </div>
      <p className="mb-4 text-muted-foreground">
        Migration from AWS is not turned on for this cluster. Ask the cluster
        operator to turn it on.
      </p>
      <Link to="/">
        <Button variant="outline">Go to the dashboard</Button>
      </Link>
    </div>
  )
}
