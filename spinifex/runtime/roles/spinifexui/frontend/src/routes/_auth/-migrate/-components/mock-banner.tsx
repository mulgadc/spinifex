import { FlaskConical, PlugZap } from "lucide-react"

import { Badge } from "@/components/ui/badge"

// The connect step talks to AWS for real; every later step still runs on
// the mock client with the spinny-shop sample data.
export function MockBadge({ live }: { live: boolean }) {
  if (live) {
    return (
      <Badge
        data-testid="live-badge"
        title="This step creates a real connection to your AWS account."
        variant="outline"
      >
        <PlugZap data-icon="inline-start" />
        Live AWS connection
      </Badge>
    )
  }

  return (
    <Badge
      data-testid="mock-badge"
      title="Sample data. This step does not read your AWS account yet; it shows the spinny-shop sample workload. Nothing here changes AWS or Spinifex."
      variant="outline"
    >
      <FlaskConical data-icon="inline-start" />
      Sample data, not your account
    </Badge>
  )
}
