import { useSyncExternalStore } from "react"
import { z } from "zod"

import type { Assessment, Bundle, Connection, CopyTask } from "./types"

export const STEPS = [
  { id: "connect", label: "Connect", path: "/migrate/connect" },
  { id: "assess", label: "Assess", path: "/migrate/assessment" },
  { id: "generate", label: "Generate", path: "/migrate/generate" },
  { id: "copy", label: "Copy data", path: "/migrate/copy" },
  { id: "apply", label: "Apply", path: "/migrate/apply" },
  { id: "verify", label: "Verify", path: "/migrate/verify" },
  { id: "cutover", label: "Cut over", path: "/migrate/cutover" },
] as const

export type StepId = (typeof STEPS)[number]["id"]

export type MigratePath = "/migrate" | (typeof STEPS)[number]["path"]

export const CUTOVER_ITEMS = [
  "stop-writes",
  "final-sync",
  "check-again",
  "switch-dns",
  "retire-aws",
] as const

export type CutoverItem = (typeof CUTOVER_ITEMS)[number]

// Steps the customer confirms in the console, with no API action behind them.
export interface LocalFlow {
  applied: boolean
  verified: boolean
  cutover: Partial<Record<CutoverItem, boolean>>
}

export interface MigrationFlow {
  connection?: Connection
  assessment?: Assessment
  bundle?: Bundle
  copy?: CopyTask
  finalCopy?: CopyTask
  local: LocalFlow
}

// The current migration is the newest connection and the newest records made
// from it; the lists arrive newest first.
export function currentFlow(
  connections: Connection[],
  assessments: Assessment[],
  copyTasks: CopyTask[],
  local: LocalFlow,
): MigrationFlow {
  const [connection] = connections

  const assessment = assessments.find(
    (a) => a.ConnectionId === connection?.ConnectionId,
  )

  const forAssessment = copyTasks.filter(
    (t) => t.AssessmentId === assessment?.AssessmentId,
  )

  return {
    connection,
    assessment,
    bundle: assessment?.Bundles.at(-1),
    copy: forAssessment.find((t) => t.Pass === "initial"),
    finalCopy: forAssessment.find((t) => t.Pass === "final"),
    local,
  }
}

export function stepsDone(flow: MigrationFlow): Record<StepId, boolean> {
  const { assessment, local } = flow
  const copied = flow.copy?.Status === "succeeded"

  return {
    connect: flow.connection?.Status === "active",
    assess:
      assessment?.Status === "succeeded" && assessment.Verdict !== "blocked",
    generate: flow.bundle?.Status === "succeeded",
    copy: copied,
    apply: copied && local.applied,
    verify: copied && local.applied && local.verified,
    cutover: CUTOVER_ITEMS.every((item) => local.cutover[item] === true),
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
    assess: open("assess"),
    generate: open("generate"),
    copy: open("copy"),
    apply: open("apply"),
    verify: open("verify"),
    cutover: open("cutover"),
  }
}

export const LOCAL_FLOW_KEY = "spinifex-migration-flow"
const EMPTY: LocalFlow = { applied: false, verified: false, cutover: {} }
const listeners = new Set<() => void>()
let cached: { raw: string | null; value: LocalFlow } | undefined

const localSchema = z.object({
  applied: z.boolean(),
  verified: z.boolean(),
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
