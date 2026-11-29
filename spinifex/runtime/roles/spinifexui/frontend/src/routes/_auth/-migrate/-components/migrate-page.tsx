import type { ReactNode } from "react"

import { PanelSpinner } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { PageHeading } from "@/components/page-heading"
import type { MigrationFlow, StepId } from "@/lib/migration/flow"

import { MockBanner } from "./mock-banner"
import { StepList } from "./step-list"
import { useMigrationFlow } from "./use-flow"

// The frame of every migration page: heading, mock notice and step list, then
// the page body once the current migration has loaded.
export function MigratePage({
  title,
  subtitle,
  step,
  actions,
  children,
}: {
  title: string
  subtitle?: string
  step?: StepId
  actions?: ReactNode
  children: (flow: MigrationFlow) => ReactNode
}) {
  const { flow, isPending, error } = useMigrationFlow()

  return (
    <>
      <PageHeading actions={actions} subtitle={subtitle} title={title} />
      <MockBanner />
      <StepList current={step} flow={flow} />
      {error && (
        <ErrorBanner error={error} msg="Could not read the migration" />
      )}
      {isPending ? <PanelSpinner /> : children(flow)}
    </>
  )
}
