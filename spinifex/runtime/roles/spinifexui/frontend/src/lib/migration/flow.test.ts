import { describe, expect, it } from "vitest"

import {
  CUTOVER_ITEMS,
  currentFlow,
  currentStep,
  type LocalFlow,
  STEPS,
  stepsDone,
  stepsReachable,
} from "./flow"
import type { Assessment, Connection, MigrationRun } from "./types"

const LOCAL: LocalFlow = { cutover: {} }

function connection(id: string, status: Connection["Status"]): Connection {
  return {
    ConnectionId: id,
    Name: id,
    Status: status,
    CreatedAt: 0,
    CreateStackUrl: "",
    TemplateFileName: "",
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
    ResourcesChecked: 0,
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

function run(assessmentId: string, status: MigrationRun["Status"]) {
  const [bundle] = assessment(assessmentId, "conn-new", "ready").Bundles

  if (!bundle) {
    throw new Error("fixture has no bundle")
  }

  return {
    MigrationId: "mig-1",
    AssessmentId: assessmentId,
    ConnectionId: "conn-new",
    Status: status,
    Phase: status === "succeeded" ? "complete" : "copy",
    Progress: 0,
    StatusMessage: "",
    CreatedAt: 0,
    Copy: {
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
    },
    Bundle: bundle,
    Applied: [],
  } satisfies MigrationRun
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

  it("stops at discover while the verdict is blocked", () => {
    const flow = currentFlow(
      [connection("conn-new", "active")],
      [assessment("asmt", "conn-new", "blocked")],
      [],
      LOCAL,
    )

    expect(stepsReachable(stepsDone(flow)).migrate).toBeFalsy()
    expect(currentStep(flow).id).toBe("discover")
  })

  it("keeps the customer on migrate until the run succeeds", () => {
    const flow = currentFlow(
      [connection("conn-new", "active")],
      [assessment("asmt", "conn-new", "ready")],
      [run("asmt", "running")],
      LOCAL,
    )

    expect(stepsReachable(stepsDone(flow)).result).toBeFalsy()
    expect(currentStep(flow).id).toBe("migrate")
  })

  it("opens cut over after the migration run", () => {
    const flow = currentFlow(
      [connection("conn-new", "active")],
      [assessment("asmt", "conn-new", "ready-with-differences")],
      [run("asmt", "succeeded")],
      LOCAL,
    )

    const done = stepsDone(flow)

    expect(stepsReachable(done).result).toBeTruthy()
    expect(done.result).toBeFalsy()

    const all = stepsDone({
      ...flow,
      local: {
        ...flow.local,
        cutover: Object.fromEntries(CUTOVER_ITEMS.map((i) => [i, true])),
      },
    })

    expect(all.result).toBeTruthy()
  })
})
