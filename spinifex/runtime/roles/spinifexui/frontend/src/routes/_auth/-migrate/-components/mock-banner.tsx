import { FlaskConical } from "lucide-react"

import { Badge } from "@/components/ui/badge"

// A small marker on every migration page while it runs on the mock client.
export function MockBadge() {
  return (
    <Badge
      data-testid="mock-badge"
      title="Mock data. The migration API is not available yet. Nothing here reads or changes AWS or Spinifex."
      variant="outline"
    >
      <FlaskConical data-icon="inline-start" />
      Mock data
    </Badge>
  )
}
