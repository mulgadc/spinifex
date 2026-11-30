import { useSyncExternalStore } from "react"
import { z } from "zod"

import type { Assessment, Connection, MigrationRun } from "./types"

export const STEPS = [
  { id: "connect", label: "Connect", path: "/migrate/connect" },
  { id: "discover", label: "Discover", path: "/migrate/discover" },
  { id: "migrate", label: "Migrate", path: "/migrate/run" },
  { id: "result", label: "Cut over", path: "/migrate/result" },
] as const

export type StepId = (typeof STEPS)[number]["id"]

export type MigratePath =
  | "/migrate"
  | "/migrate/aws-stack"
  | (typeof STEPS)[number]["path"]

export const CUTOVER_ITEMS = ["final-sync", "switch-dns", "retire-aws"] as const

export type CutoverItem = (typeof CUTOVER_ITEMS)[number]

// Cutover steps the customer confirms in the console, with no API action.
export interface LocalFlow {
  cutover: Partial<Record<CutoverItem, boolean>>
}

export interface MigrationFlow {
  connection?: Connection
  assessment?: Assessment
  migration?: MigrationRun
  local: LocalFlow
}

// The current migration is the newest connection and the newest records made
// from it; the lists arrive newest first.
export function currentFlow(
  connections: Connection[],
  assessments: Assessment[],
  migrations: MigrationRun[],
  local: LocalFlow,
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
    local,
  }
}

export function stepsDone(flow: MigrationFlow): Record<StepId, boolean> {
  const { assessment } = flow

  return {
    connect: flow.connection?.Status === "active",
    discover:
      assessment?.Status === "succeeded" && assessment.Verdict !== "blocked",
    migrate: flow.migration?.Status === "succeeded",
    result: CUTOVER_ITEMS.every((item) => flow.local.cutover[item] === true),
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

export const LOCAL_FLOW_KEY = "spinifex-migration-flow"
const EMPTY: LocalFlow = { cutover: {} }
const listeners = new Set<() => void>()
let cached: { raw: string | null; value: LocalFlow } | undefined

const localSchema = z.object({
  cutover: z.partialRecord(z.enum(CUTOVER_ITEMS), z.boolean()),
})

function parseLocal(raw: string): LocalFlow {
  try {
    const parsed = localSchema.safeParse(JSON.parse(raw))

    return parsed.success ? parsed.data : EMPTY
  } catch {
    return EMPTY
  }
}

function readLocal(): LocalFlow {
  const raw = sessionStorage.getItem(LOCAL_FLOW_KEY)

  if (cached?.raw === raw) {
    return cached.value
  }

  const value = raw ? parseLocal(raw) : EMPTY

  cached = { raw, value }

  return value
}

export function updateLocalFlow(change: (flow: LocalFlow) => LocalFlow) {
  sessionStorage.setItem(LOCAL_FLOW_KEY, JSON.stringify(change(readLocal())))

  for (const listener of listeners) {
    listener()
  }
}

export function resetLocalFlow() {
  sessionStorage.removeItem(LOCAL_FLOW_KEY)

  for (const listener of listeners) {
    listener()
  }
}

export function useLocalFlow(): LocalFlow {
  return useSyncExternalStore((listener) => {
    listeners.add(listener)

    return () => {
      listeners.delete(listener)
    }
  }, readLocal)
}
