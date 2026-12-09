import { PlugZap } from "lucide-react"

import { Badge } from "@/components/ui/badge"

// Connect, Discover and Migrate act on the real AWS account and this cluster.
export function LiveBadge() {
  return (
    <Badge
      data-testid="live-badge"
      title="This step uses your real AWS account and this Spinifex cluster."
      variant="outline"
    >
      <PlugZap data-icon="inline-start" />
      Live AWS account
    </Badge>
  )
}
