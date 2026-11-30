import { Check } from "lucide-react"

import {
  type MigrationFlow,
  STEPS,
  type StepId,
  stepsDone,
  stepsReachable,
} from "@/lib/migration/flow"
import { cn } from "@/lib/utils"

import { MigrateLink } from "./links"

function Marker({ index, done }: { index: number; done: boolean }) {
  return (
    <span
      className={cn(
        "flex size-5 items-center justify-center rounded-full border text-xs",
        done && "border-success-border bg-success-subtle text-success",
      )}
    >
      {done ? <Check aria-hidden className="size-3" /> : index + 1}
    </span>
  )
}

// The four steps of a migration. A step not reached yet shows, but is not a
// link, so the customer cannot skip ahead of the data it needs.
export function StepList({
  flow,
  current,
}: {
  flow: MigrationFlow
  current: StepId
}) {
  const done = stepsDone(flow)
  const reachable = stepsReachable(done)

  return (
    <nav aria-label="Migration steps">
      <ol className="flex flex-wrap items-center gap-x-5 gap-y-2 text-sm">
        {STEPS.map((step, index) => {
          const label = (
            <>
              <Marker done={done[step.id]} index={index} />
              {step.label}
            </>
          )

          const className = cn(
            "flex items-center gap-2",
            step.id === current
              ? "font-medium text-foreground"
              : "text-muted-foreground",
          )

          return (
            <li
              aria-current={step.id === current ? "step" : undefined}
              data-done={done[step.id]}
              key={step.id}
            >
              {reachable[step.id] ? (
                <MigrateLink
                  className={cn(className, "hover:text-foreground")}
                  to={step.path}
                >
                  {label}
                </MigrateLink>
              ) : (
                <span aria-disabled className={cn(className, "opacity-60")}>
                  {label}
                </span>
              )}
            </li>
          )
        })}
      </ol>
    </nav>
  )
}
