import { describe, expect, it } from "vitest"

import {
  CUTOVER_ITEMS,
  currentFlow,
  type LocalFlow,
  STEPS,
  stepsDone,
  stepsReachable,
} from "./flow"
import type { Assessment, Connection, CopyTask } from "./types"

const LOCAL: LocalFlow = { applied: false, verified: false, cutover: {} }

function connection(id: string, status: Connection["Status"]): Connection {
  return {
    ConnectionId: id,
    Name: id,
    Status: status,
    CreatedAt: 0,
    TemplateUrl: "",
    QuickCreateUrl: "",
    CertificateSubject: "",
  }
}

function assessment(
  id: string,
  connectionId: string,
  verdict: Assessment["Verdict"],
): Assessment {
  return {
    AssessmentId: id,
    ConnectionId: connectionId,
    Regions: ["us-east-1"],
    CreatedAt: 0,
    Status: "succeeded",
    Progress: 100,
    StatusMessage: "",
    Stage: "complete",
    DiscoveredCounts: {},
    Bundles: [
      {
        BundleId: "bndl-1",
        Status: "succeeded",
        Progress: 100,
        TargetBucketS3Uri: "s3://b",
      },
    ],
    Verdict: verdict,
  }
}

function copy(assessmentId: string, status: CopyTask["Status"]): CopyTask {
  return {
    CopyTaskId: "copy-1",
    ConnectionId: "conn-new",
    AssessmentId: assessmentId,
    ServiceRoleArn: "",
    Pass: "initial",
    Status: status,
    Progress: 0,
    StatusMessage: "",
    CreatedAt: 0,
    Volumes: [],
    Buckets: [],
  }
}

describe("currentFlow", () => {
  it("follows the newest connection and only its records", () => {
    const flow = currentFlow(
      [connection("conn-new", "active"), connection("conn-old", "active")],
      [assessment("asmt-old", "conn-old", "ready")],
      [],
      LOCAL,
    )

    expect(flow.connection?.ConnectionId).toBe("conn-new")
    expect(flow.assessment).toBeUndefined()
  })
})

describe("stepsDone and stepsReachable", () => {
  it("opens only connect for a new migration", () => {
    const reachable = stepsReachable(stepsDone(currentFlow([], [], [], LOCAL)))

    expect(STEPS.filter((s) => reachable[s.id]).map((s) => s.id)).toStrictEqual(
      ["connect"],
    )
  })

  it("stops at assess while the verdict is blocked", () => {
    const flow = currentFlow(
      [connection("conn-new", "active")],
      [assessment("asmt", "conn-new", "blocked")],
      [],
      LOCAL,
    )

    expect(stepsReachable(stepsDone(flow)).generate).toBeFalsy()
  })

  it("opens cut over after the copy, apply and verify", () => {
    const flow = currentFlow(
      [connection("conn-new", "active")],
      [assessment("asmt", "conn-new", "ready-with-differences")],
      [copy("asmt", "succeeded")],
      { applied: true, verified: true, cutover: {} },
    )

    const done = stepsDone(flow)

    expect(stepsReachable(done).cutover).toBeTruthy()
    expect(done.cutover).toBeFalsy()

    const all = stepsDone({
      ...flow,
      local: {
        ...flow.local,
        cutover: Object.fromEntries(CUTOVER_ITEMS.map((i) => [i, true])),
      },
    })

    expect(all.cutover).toBeTruthy()
  })
})
