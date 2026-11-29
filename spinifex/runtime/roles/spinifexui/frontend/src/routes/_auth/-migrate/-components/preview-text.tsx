import { StatusBadge } from "@/components/state-badge"

// Commands the customer runs with their own tools. They are example text with
// no copy button, because the preview has nothing real to run them against.
export function PreviewText({ title, text }: { title: string; text: string }) {
  return (
    <div className="flex flex-col gap-1">
      <span className="flex items-center gap-2 text-xs font-medium">
        {title}
        <StatusBadge tone="caution">preview</StatusBadge>
      </span>
      <pre className="overflow-x-auto rounded-md border bg-muted/40 p-3 font-mono text-xs whitespace-pre">
        {text}
      </pre>
    </div>
  )
}
