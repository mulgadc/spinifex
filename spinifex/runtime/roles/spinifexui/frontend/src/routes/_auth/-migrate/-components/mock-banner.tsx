import { FlaskConical, PlugZap } from "lucide-react"

import { Badge } from "@/components/ui/badge"

// Connect, Discover and Migrate act on the real AWS account and this
// cluster; the cutover checklist is still a preview.
export function MockBadge({ live }: { live: boolean }) {
  if (live) {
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

  return (
    <Badge
      data-testid="mock-badge"
      title="Preview. This checklist records your own progress; it does not change AWS or Spinifex."
      variant="outline"
    >
      <FlaskConical data-icon="inline-start" />
      Preview checklist
    </Badge>
  )
}
