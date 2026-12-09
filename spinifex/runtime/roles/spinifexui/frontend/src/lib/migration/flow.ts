import type { Assessment, Connection, MigrationRun } from "./types"

// Marks the migration area in the DOM. scripts/check-ui-preview.sh looks for it
// in a built dist/, where it appears only when the build flag is on.
export const MIGRATION_BUNDLE_MARKER = "spinifex-migration-area"

export const STEPS = [
  { id: "connect", label: "Connect", path: "/migrate/connect" },
  { id: "discover", label: "Discover", path: "/migrate/discover" },
  { id: "migrate", label: "Migrate", path: "/migrate/run" },
  { id: "result", label: "Cut over", path: "/migrate/result" },
] as const

export type StepId = (typeof STEPS)[number]["id"]

export type MigratePath = "/migrate" | (typeof STEPS)[number]["path"]

export interface MigrationFlow {
  connection?: Connection
  assessment?: Assessment
  migration?: MigrationRun
}

// The current migration is the newest connection and the newest records made
// from it; the lists arrive newest first.
export function currentFlow(
  connections: Connection[],
  assessments: Assessment[],
  migrations: MigrationRun[],
): MigrationFlow {
  const [connection] = connections

  const assessment = assessments.find(
    (a) => a.ConnectionId === connection?.ConnectionId,
  )

  return {
    connection,
    assessment,
    migration: migrations.find(
      (m) => m.AssessmentId === assessment?.AssessmentId,
    ),
  }
}

export function stepsDone(flow: MigrationFlow): Record<StepId, boolean> {
  const { assessment } = flow

  return {
    connect: flow.connection?.Status === "active",
    discover:
      assessment?.Status === "succeeded" && assessment.Verdict !== "blocked",
    migrate: flow.migration?.Status === "succeeded",
    // The cutover is not available yet, so this step is never done.
    result: false,
  }
}

// A step opens once every step before it is done.
export function stepsReachable(
  done: Record<StepId, boolean>,
): Record<StepId, boolean> {
  const open = (id: StepId) =>
    STEPS.slice(
      0,
      STEPS.findIndex((step) => step.id === id),
    ).every((step) => done[step.id])

  return {
    connect: open("connect"),
    discover: open("discover"),
    migrate: open("migrate"),
    result: open("result"),
  }
}

// The first step that is not done, where /migrate sends the customer.
export function currentStep(flow: MigrationFlow): (typeof STEPS)[number] {
  const done = stepsDone(flow)

  return STEPS.find((step) => !done[step.id]) ?? STEPS[3]
}
