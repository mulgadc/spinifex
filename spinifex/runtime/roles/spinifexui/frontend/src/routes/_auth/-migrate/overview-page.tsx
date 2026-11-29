import { ArrowRight, RotateCcw } from "lucide-react"

import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import {
  CUTOVER_ITEMS,
  type MigrationFlow,
  STEPS,
  type StepId,
  stepsDone,
  stepsReachable,
} from "@/lib/migration/flow"

import { useResetMock } from "./-components/client"
import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"

const DESCRIPTIONS: Record<StepId, string> = {
  connect:
    "Create one CloudFormation stack in the AWS account and paste the connection code it outputs.",
  assess:
    "Read the account into a resource map and check each resource against Spinifex.",
  generate:
    "Generate one Terraform project and its DIFFERENCES.md into an S3 bucket on this cluster.",
  copy: "Copy each EBS volume from a snapshot, and the S3 objects, while the AWS workload keeps running.",
  apply:
    "Add the copy results to the project and run one tofu apply on this cluster.",
  verify: "Check that the Spinifex workload runs and serves traffic.",
  cutover:
    "Stop writes on AWS, run the final sync, switch DNS, then retire the AWS resources.",
}

function connectSummary({ connection }: MigrationFlow): string | undefined {
  if (connection?.AwsAccountId) {
    return `AWS account ${connection.AwsAccountId}, ${connection.Region ?? ""}`
  }

  return connection && `${connection.Name}: waiting for the code`
}

const SUMMARIES: Partial<
  Record<StepId, (flow: MigrationFlow) => string | undefined>
> = {
  connect: connectSummary,
  assess: ({ assessment }) =>
    assessment?.VerdictBanner ?? assessment?.StatusMessage,
  generate: ({ bundle }) => bundle && `Bundle ${bundle.Status}`,
  copy: ({ copy }) => copy && `${copy.StatusMessage} (${copy.Progress}%)`,
  apply: ({ local }) => (local.applied ? "Marked as applied" : undefined),
  verify: ({ local }) => (local.verified ? "Checks passed" : undefined),
  cutover: ({ local }) => {
    const marked = CUTOVER_ITEMS.filter((item) => local.cutover[item]).length

    return marked > 0
      ? `${marked} of ${CUTOVER_ITEMS.length} items done`
      : undefined
  },
}

export function OverviewPage() {
  const navigate = useMigrateNavigate()
  const reset = useResetMock()

  return (
    <MigratePage
      actions={
        <Button
          onClick={() => {
            void reset()
          }}
          variant="outline"
        >
          <RotateCcw data-icon="inline-start" />
          Reset mock
        </Button>
      }
      subtitle="Move a workload from an AWS account to this cluster. The AWS workload keeps running until you switch traffic."
      title="Migrate from AWS"
    >
      {(flow) => {
        const done = stepsDone(flow)
        const reachable = stepsReachable(done)
        const next = STEPS.find((step) => !done[step.id])

        return (
          <div className="flex flex-col gap-4">
            {next && (
              <div>
                <Button
                  onClick={() => {
                    navigate(next.path)
                  }}
                >
                  {flow.connection
                    ? `Continue: ${next.label}`
                    : "Start migration"}
                  <ArrowRight data-icon="inline-end" />
                </Button>
              </div>
            )}
            <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">
              {STEPS.map((step, index) => {
                const text = SUMMARIES[step.id]?.(flow)

                return (
                  <Card data-step={step.id} key={step.id} size="sm">
                    <CardHeader>
                      <CardTitle>
                        <div className="flex items-center justify-between gap-2">
                          {index + 1}. {step.label}
                          {done[step.id] && (
                            <StatusBadge tone="success">done</StatusBadge>
                          )}
                        </div>
                      </CardTitle>
                      <CardDescription>{DESCRIPTIONS[step.id]}</CardDescription>
                    </CardHeader>
                    <CardContent>
                      <div className="flex items-center justify-between gap-2">
                        <span className="truncate text-muted-foreground">
                          {text ??
                            (reachable[step.id]
                              ? "Not started"
                              : "Not reached")}
                        </span>
                        <Button
                          disabled={!reachable[step.id]}
                          onClick={() => {
                            navigate(step.path)
                          }}
                          size="sm"
                          variant="outline"
                        >
                          Open
                        </Button>
                      </div>
                    </CardContent>
                  </Card>
                )
              })}
            </div>
          </div>
        )
      }}
    </MigratePage>
  )
}
