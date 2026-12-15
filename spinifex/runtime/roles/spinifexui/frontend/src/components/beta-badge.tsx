import { StatusBadge } from "@/components/state-badge"

// A feature that works but can still change: the caution tone, beside its nav
// entry and its page title.
export function BetaBadge() {
  return (
    <span
      className="inline-flex"
      data-testid="beta-badge"
      title="This feature is in beta. It can change before it is generally available."
    >
      <StatusBadge tone="caution">Beta</StatusBadge>
    </span>
  )
}
