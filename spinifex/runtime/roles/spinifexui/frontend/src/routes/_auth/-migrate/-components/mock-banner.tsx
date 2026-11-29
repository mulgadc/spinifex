import { FlaskConical } from "lucide-react"

// Shown on every migration page while the console runs on the mock client.
export function MockBanner() {
  return (
    <div
      className="mb-4 flex items-start gap-2 rounded-md border border-warning-border bg-warning-subtle px-3 py-2 text-sm text-warning-foreground"
      role="note"
    >
      <FlaskConical aria-hidden className="mt-0.5 size-4 shrink-0" />
      <p>
        Mock data. The migration API is not available yet. Nothing here reads or
        changes AWS or Spinifex.
      </p>
    </div>
  )
}
