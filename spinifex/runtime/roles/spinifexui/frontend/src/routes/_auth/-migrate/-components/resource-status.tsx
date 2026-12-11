import { StatusBadge, type StateTone } from "@/components/state-badge"
import type { ResourceStatus } from "@/lib/migration/types"

const STATUS: Record<ResourceStatus, { tone: StateTone; label: string }> = {
  supported: { tone: "success", label: "Supported" },
  "supported-with-differences": {
    tone: "caution",
    label: "Supported with differences",
  },
  "not-supported": { tone: "danger", label: "Not supported" },
}

export function statusTone(status: ResourceStatus): StateTone {
  return STATUS[status].tone
}

export function ResourceStatusBadge({ status }: { status: ResourceStatus }) {
  return (
    <StatusBadge tone={STATUS[status].tone}>{STATUS[status].label}</StatusBadge>
  )
}
