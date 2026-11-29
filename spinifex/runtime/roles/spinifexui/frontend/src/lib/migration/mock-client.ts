import { SignedFetchError } from "@/lib/signed-fetch"

import type { MigrationClient } from "./client"
import { SPIKE_FIXTURE } from "./spike-fixture"
import type {
  AssessedResource,
  Assessment,
  Bundle,
  BundleObject,
  Connection,
  CopyPass,
  CopyTask,
  JobStatus,
  ResourceStatus,
  SpikeFixture,
  Verdict,
  VolumeCopy,
  WorkloadCheck,
} from "./types"

export const CONNECTION_CODE_PREFIX = "spxmig1."

// Job lengths, shortened from the spike so one walkthrough takes about a minute.
export const DISCOVERY_MS = 8000
export const CHECK_MS = 4000
export const BUNDLE_MS = 3000
const COPY_SCALE = 0.25
const S3_COPY_MS = 10_000
const FINAL_PASS_SCALE = 0.1

// The share of blocks that changed on AWS between the two passes.
const FINAL_PASS_BLOCKS = 0.04

// The footprint that the spike measured for a copied volume.
const FOOTPRINT = 1.3
const TARGET_FREE_GIB = 129
const MAX_RESULTS = 100

// scripts/check-ui-preview.sh finds a preview bundle by this string.
export const MOCK_STORAGE_KEY = "spinifex-migration-mock"

const INSTANCE_SIZES = new Map([
  ["t3.micro", { vcpus: 2, memoryGiB: 1 }],
  ["t3.small", { vcpus: 2, memoryGiB: 2 }],
])

interface StoredBundle {
  BundleId: string
  TargetBucketS3Uri: string
  CreatedAt: number
  Token: string
}

interface StoredAssessment {
  AssessmentId: string
  ConnectionId: string
  Regions: string[]
  CreatedAt: number
  Bundles: StoredBundle[]
}

interface StoredCopyTask {
  CopyTaskId: string
  ConnectionId: string
  AssessmentId: string
  ServiceRoleArn: string
  Pass: CopyPass
  CreatedAt: number
  CancelledAt?: number
}

interface MockState {
  connections: Connection[]
  assessments: StoredAssessment[]
  copyTasks: StoredCopyTask[]
  tokens: Record<string, string>
}

type KeyValueStore = Pick<Storage, "getItem" | "setItem" | "removeItem">

export interface MockOptions {
  now?: () => number
  storage?: KeyValueStore
  fixture?: SpikeFixture
}

export type MockMigrationClient = MigrationClient & { reset: () => void }

function emptyState(): MockState {
  return { connections: [], assessments: [], copyTasks: [], tokens: {} }
}

function isMockState(value: unknown): value is MockState {
  return (
    typeof value === "object" &&
    value !== null &&
    "connections" in value &&
    "assessments" in value &&
    "copyTasks" in value &&
    "tokens" in value
  )
}

function loadState(storage: KeyValueStore | undefined): MockState {
  const stored = storage?.getItem(MOCK_STORAGE_KEY)

  if (!stored) {
    return emptyState()
  }

  try {
    const parsed: unknown = JSON.parse(stored)

    return isMockState(parsed) ? parsed : emptyState()
  } catch {
    return emptyState()
  }
}

function newId(prefix: string): string {
  return `${prefix}-${crypto.randomUUID().replaceAll("-", "").slice(0, 8)}`
}

function refuse(action: string, code: string, message: string): never {
  throw new SignedFetchError(`${action} failed: 400 - ${message}`, code, 400)
}

function notFound(action: string, id: string): never {
  throw new SignedFetchError(
    `${action} failed: 404 - ${id} does not exist`,
    "ResourceNotFoundException",
    404,
  )
}

function fraction(elapsed: number, duration: number): number {
  if (duration <= 0) {
    return 1
  }

  return Math.min(1, Math.max(0, elapsed / duration))
}

export const MOCK_COPY_RESULTS_NAME =
  "copy-results.MOCK-SAMPLE-DO-NOT-APPLY.json"

function textBlob(text: string): Blob {
  return new Blob([text], { type: "text/plain" })
}

function base64UrlEncode(text: string): string {
  return btoa(text)
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replace(/[=]+$/u, "")
}

function base64UrlDecode(text: string): string {
  return atob(text.replaceAll("-", "+").replaceAll("_", "/"))
}

interface CodeBody {
  Region: string
  TrustAnchorArn: string
  ProfileArn: string
  DiscoveryRoleArn: string
  DataRoleArn?: string
}

function isCodeBody(value: unknown): value is CodeBody {
  return (
    typeof value === "object" &&
    value !== null &&
    "Region" in value &&
    "TrustAnchorArn" in value &&
    "ProfileArn" in value &&
    "DiscoveryRoleArn" in value &&
    (!("DataRoleArn" in value) || typeof value.DataRoleArn === "string")
  )
}

// A connection code as the stack output would hold it, for the mock only.
export function sampleConnectionCode(
  connectionId: string,
  accounts?: { anchor: string; roles: string },
  options?: { discoveryOnly?: boolean; discoveryRole?: string },
): string {
  const anchor = accounts?.anchor ?? SPIKE_FIXTURE.Source.AwsAccountId
  const roles = accounts?.roles ?? SPIKE_FIXTURE.Source.AwsAccountId
  const region = SPIKE_FIXTURE.Source.Region

  const body: CodeBody = {
    Region: region,
    TrustAnchorArn: `arn:aws:rolesanywhere:${region}:${anchor}:trust-anchor/4f1c2a9e-0b7d-4c55-9e1a-6a2f3c8d1e70`,
    ProfileArn: `arn:aws:rolesanywhere:${region}:${anchor}:profile/9a3e7b12-5c44-4f0a-8d6b-2e1f0c9a7b31`,
    DiscoveryRoleArn: `arn:aws:iam::${roles}:role/${options?.discoveryRole ?? `SpinifexMigrationDiscovery-${connectionId}`}`,
    ...(options?.discoveryOnly !== true && {
      DataRoleArn: `arn:aws:iam::${roles}:role/SpinifexMigrationData-${connectionId}`,
    }),
  }

  return CONNECTION_CODE_PREFIX + base64UrlEncode(JSON.stringify(body))
}

function decodeCode(code: string): CodeBody {
  const trimmed = code.trim()

  if (!trimmed.startsWith(CONNECTION_CODE_PREFIX)) {
    refuse(
      "VerifyConnection",
      "InvalidConnectionCode",
      `not a Spinifex connection code (want prefix ${CONNECTION_CODE_PREFIX})`,
    )
  }

  try {
    const parsed: unknown = JSON.parse(
      base64UrlDecode(trimmed.slice(CONNECTION_CODE_PREFIX.length)),
    )

    if (isCodeBody(parsed)) {
      return parsed
    }
  } catch {
    // Reported below with the same message as a code of the wrong shape.
  }

  return refuse(
    "VerifyConnection",
    "InvalidConnectionCode",
    "the connection code is damaged; copy it again from the stack outputs",
  )
}

function arnAccount(arn: string): string {
  return arn.split(":")[4] ?? ""
}

function forecast(fixture: SpikeFixture): Assessment["CapacityForecast"] {
  const instances = fixture.Resources.filter((r) => r.Kind === "instance")

  const sizes = instances.map(
    (r) =>
      INSTANCE_SIZES.get(r.Attributes.instance_type ?? "") ?? {
        vcpus: 2,
        memoryGiB: 4,
      },
  )

  return {
    RequiredGiB: Math.ceil(
      fixture.Volumes.reduce((sum, v) => sum + v.SizeGiB, 0) * FOOTPRINT,
    ),
    FreeGiB: TARGET_FREE_GIB,
    VCpus: sizes.reduce((sum, s) => sum + s.vcpus, 0),
    MemoryGiB: sizes.reduce((sum, s) => sum + s.memoryGiB, 0),
  }
}

function countBy(resources: AssessedResource[]): Map<string, number> {
  const counts = new Map<string, number>()

  for (const resource of resources) {
    counts.set(resource.Kind, (counts.get(resource.Kind) ?? 0) + 1)
  }

  return counts
}

function differencesMarkdown(fixture: SpikeFixture): string {
  const lines = [
    "> Mock output from the Spinifex console preview. It is not a generated bundle.",
    "",
    "# DIFFERENCES",
    "",
    `Source: AWS account ${fixture.Source.AwsAccountId}, ${fixture.Source.Region}, ${fixture.Source.Selector}.`,
    "",
  ]

  for (const resource of fixture.Resources) {
    if (resource.Differences.length === 0) {
      continue
    }

    lines.push(
      `## ${resource.TerraformType} ${resource.Name ?? resource.AwsId}`,
      "",
      `Status: ${resource.Status}.`,
      "",
      ...resource.Differences.map((d) => `- ${d}`),
      "",
    )
  }

  return lines.join("\n")
}

function bundleSample(fixture: SpikeFixture): string {
  const imports = fixture.Volumes.filter((v) => !v.Root)
    .map(
      (v) =>
        `import {\n  to = ${v.TargetAddress}\n  id = var.copied_volume_ids["${v.TargetAddress}"]\n}`,
    )
    .join("\n\n")

  return [
    "# Mock output from the Spinifex console preview. It is not a generated bundle.",
    "# A real bundle is a Terraform project: providers.tf, main.tf, variables.tf,",
    "# imports.tf, README.md and DIFFERENCES.md.",
    "",
    "# imports.tf",
    imports,
    "",
    "import {",
    `  to = ${fixture.Bucket.TargetAddress}`,
    `  id = "${fixture.Bucket.TargetBucket}"`,
    "}",
    "",
  ].join("\n")
}

function copyResultsJson(task: CopyTask): string {
  return JSON.stringify(
    {
      _comment:
        "Mock output from the Spinifex console preview. Do not use it with tofu.",
      copied_volume_ids: Object.fromEntries(
        task.Volumes.filter((v) => !v.Root).map((v) => [
          v.TargetAddress,
          v.TargetVolumeId ?? "",
        ]),
      ),
      root_image_ids: Object.fromEntries(
        task.Volumes.filter((v) => v.Root).map((v) => [
          v.TargetAddress,
          v.ImageId ?? "",
        ]),
      ),
      copied_bucket_names: Object.fromEntries(
        task.Buckets.map((b) => [b.TargetAddress, b.TargetBucket]),
      ),
    },
    null,
    2,
  )
}

// The mock serves the console while the backend action is absent. Job state is
// derived from the clock at read time, so tests move time without a sleep.
export function createMockMigrationClient(
  options: MockOptions = {},
): MockMigrationClient {
  const now = options.now ?? Date.now
  const { storage } = options
  const fixture = options.fixture ?? SPIKE_FIXTURE
  let state = loadState(storage)

  function save() {
    storage?.setItem(MOCK_STORAGE_KEY, JSON.stringify(state))
  }

  function byToken(token: string): string | undefined {
    return state.tokens[token]
  }

  function remember(token: string, id: string) {
    state.tokens[token] = id
  }

  function assessmentView(stored: StoredAssessment): Assessment {
    const elapsed = now() - stored.CreatedAt
    const discovered = fraction(elapsed, DISCOVERY_MS)
    const complete = elapsed >= DISCOVERY_MS + CHECK_MS
    const totals = countBy(fixture.Resources)
    const verdict = fixture.Verdict.Verdict
    let stage: Assessment["Stage"] = "complete"

    if (elapsed < DISCOVERY_MS) {
      stage = "discovery"
    } else if (!complete) {
      stage = "check"
    }

    const counts: Record<ResourceStatus, number> = {
      supported: 0,
      "supported-with-differences": 0,
      "not-supported": 0,
    }

    for (const resource of fixture.Resources) {
      counts[resource.Status] += 1
    }

    const view: Assessment = {
      AssessmentId: stored.AssessmentId,
      ConnectionId: stored.ConnectionId,
      Regions: stored.Regions,
      CreatedAt: stored.CreatedAt,
      Status: complete ? "succeeded" : "running",
      Progress: Math.round(fraction(elapsed, DISCOVERY_MS + CHECK_MS) * 100),
      StatusMessage: {
        discovery: "Reading the AWS account",
        check: "Checking compatibility",
        complete: "Assessment complete",
      }[stage],
      Stage: stage,
      DiscoveredCounts: Object.fromEntries(
        [...totals.entries()].map(([kind, total]) => [
          kind,
          Math.round(total * discovered),
        ]),
      ),
      Bundles: stored.Bundles.map((bundle) => bundleView(bundle)),
    }

    if (complete) {
      view.Verdict = verdict
      view.VerdictBanner = fixture.Verdict.Banner
      view.ResourceCounts = counts
      view.Blockers = fixture.Resources.filter(
        (r) => r.Status === "not-supported",
      )
        .slice(0, MAX_RESULTS)
        .map((r) => ({ AwsId: r.AwsId, Setting: r.Differences[0] ?? "" }))
      view.CapacityForecast = forecast(fixture)
    }

    return view
  }

  function bundleView(stored: StoredBundle): Bundle {
    const done = fraction(now() - stored.CreatedAt, BUNDLE_MS)
    const base = `${stored.TargetBucketS3Uri.replace(/\/+$/u, "")}/spinny-shop-${stored.BundleId}`

    const bundle: Bundle = {
      BundleId: stored.BundleId,
      Status: done >= 1 ? "succeeded" : "running",
      Progress: Math.round(done * 100),
      TargetBucketS3Uri: stored.TargetBucketS3Uri,
    }

    if (done >= 1) {
      bundle.BundleS3Uri = `${base}/bundle.tar.gz`
      bundle.DifferencesS3Uri = `${base}/DIFFERENCES.md`
      bundle.Sha256 =
        "9b2f0c3e5d41a8e7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a2f1e0d9c8b7a6f5e4d3"
    }

    return bundle
  }

  function copyTaskView(stored: StoredCopyTask): CopyTask {
    const end = stored.CancelledAt ?? now()
    const elapsed = end - stored.CreatedAt
    const final = stored.Pass === "final"
    const timeScale = final ? COPY_SCALE * FINAL_PASS_SCALE : COPY_SCALE
    const blockScale = final ? FINAL_PASS_BLOCKS : 1

    const settled = (done: number): JobStatus => {
      if (done >= 1) {
        return "succeeded"
      }

      return stored.CancelledAt === undefined ? "running" : "cancelled"
    }

    const volumes: VolumeCopy[] = fixture.Volumes.map((v) => {
      const done = fraction(elapsed, v.Seconds * 1000 * timeScale)
      const total = Math.round(v.BlocksTotal * blockScale)
      const status = settled(done)

      const view: VolumeCopy = {
        SourceVolumeId: v.SourceVolumeId,
        SourceSnapshotId: final
          ? `${v.SourceSnapshotId.slice(0, -4)}f1a2`
          : v.SourceSnapshotId,
        Name: v.Name,
        InstanceName: v.InstanceName,
        TargetAddress: v.TargetAddress,
        Device: v.Device,
        SizeGiB: v.SizeGiB,
        Root: v.Root,
        Status: status,
        BlocksTotal: total,
        BlocksChecked: Math.round(total * done),
        BlocksZero: Math.round(v.BlocksZero * blockScale * done),
        BlocksMismatched: v.BlocksMismatched,
        MiBps: status === "running" ? v.MiBps : 0,
        TargetVolumeId: v.TargetVolumeId,
      }

      if (status === "succeeded" && v.Root) {
        view.ImageId = v.ImageId
        view.ImageName = v.ImageName
      }

      return view
    })

    const bucketDone = fraction(
      elapsed,
      S3_COPY_MS * (final ? FINAL_PASS_SCALE : 1),
    )

    const objects = final
      ? Math.round(fixture.Bucket.ObjectsTotal * FINAL_PASS_BLOCKS)
      : fixture.Bucket.ObjectsTotal

    const bytes = final
      ? Math.round(fixture.Bucket.BytesTotal * FINAL_PASS_BLOCKS)
      : fixture.Bucket.BytesTotal

    const buckets = [
      {
        SourceBucket: fixture.Bucket.SourceBucket,
        TargetBucket: fixture.Bucket.TargetBucket,
        TargetAddress: fixture.Bucket.TargetAddress,
        Status: settled(bucketDone),
        ObjectsTotal: objects,
        ObjectsCopied: Math.round(objects * bucketDone),
        BytesCopied: Math.round(bytes * bucketDone),
        Conflicts: 0,
      },
    ]

    const parts = [
      ...volumes.map((v) => v.BlocksChecked / Math.max(1, v.BlocksTotal)),
      bucketDone,
    ]

    const progress = parts.reduce((sum, p) => sum + p, 0) / parts.length
    const succeeded = progress >= 1
    let status: JobStatus = succeeded ? "succeeded" : "running"

    if (!succeeded && stored.CancelledAt !== undefined) {
      status = "cancelled"
    }

    const task: CopyTask = {
      CopyTaskId: stored.CopyTaskId,
      ConnectionId: stored.ConnectionId,
      AssessmentId: stored.AssessmentId,
      ServiceRoleArn: stored.ServiceRoleArn,
      Pass: stored.Pass,
      Status: status,
      Progress: Math.round(progress * 100),
      StatusMessage: {
        running: "Copying",
        succeeded: "Copy complete",
        cancelled: "Cancelled; the copied volumes are kept",
      }[status],
      CreatedAt: stored.CreatedAt,
      Volumes: volumes,
      Buckets: buckets,
    }

    if (succeeded) {
      task.ResultsS3Uri = `s3://spinny-shop-migration/${stored.CopyTaskId}/copy-results.auto.tfvars.json`
    }

    return task
  }

  function findAssessment(action: string, id: string): StoredAssessment {
    return (
      state.assessments.find((a) => a.AssessmentId === id) ??
      notFound(action, id)
    )
  }

  function findConnection(action: string, id: string): Connection {
    return (
      state.connections.find((c) => c.ConnectionId === id) ??
      notFound(action, id)
    )
  }

  const client: MockMigrationClient = {
    async CreateConnection({ Name, ClientToken }) {
      const existing = byToken(ClientToken)

      if (existing) {
        return { Connection: findConnection("CreateConnection", existing) }
      }

      const id = newId("conn")

      const connection: Connection = {
        ConnectionId: id,
        Name,
        Status: "pending",
        CreatedAt: now(),
        TemplateUrl:
          "https://<template-bucket>.s3.amazonaws.com/spinifex-migration/connect-v1.yaml",
        QuickCreateUrl: `https://console.aws.amazon.com/cloudformation/home#/stacks/quickcreate?templateURL=<template-url>&stackName=spinifex-migration-${id}`,
        CertificateSubject: `CN=spx-${id}, OU=<spinifex-account>, O=spinifex-migration-<cluster-id>`,
      }

      state.connections.push(connection)
      remember(ClientToken, id)
      save()

      return await Promise.resolve({ Connection: connection })
    },

    async VerifyConnection({ ConnectionId, ConnectionCode }) {
      const connection = findConnection("VerifyConnection", ConnectionId)
      const body = decodeCode(ConnectionCode)

      const arns = [
        body.TrustAnchorArn,
        body.ProfileArn,
        body.DiscoveryRoleArn,
        ...(body.DataRoleArn === undefined ? [] : [body.DataRoleArn]),
      ]

      const accounts = [...new Set(arns.map(arnAccount))]

      if (accounts.length > 1) {
        refuse(
          "VerifyConnection",
          "InvalidConnectionCode",
          `the ARNs name more than one account: ${accounts.join(", ")}`,
        )
      }

      if (!body.DiscoveryRoleArn.endsWith(`-${ConnectionId}`)) {
        refuse(
          "VerifyConnection",
          "InvalidConnectionCode",
          `the code was made for another connection, not ${ConnectionId}`,
        )
      }

      const account = accounts[0] ?? ""

      if (
        connection.AwsAccountId !== undefined &&
        connection.AwsAccountId !== account
      ) {
        refuse(
          "VerifyConnection",
          "ConnectionBound",
          `the connection is bound to account ${connection.AwsAccountId}`,
        )
      }

      // The first verification binds the discovery role; a later code may
      // add a data role but never replace that binding.
      if (
        connection.DiscoveryRoleArn !== undefined &&
        connection.DiscoveryRoleArn !== body.DiscoveryRoleArn
      ) {
        refuse(
          "VerifyConnection",
          "ConnectionBound",
          `the connection is bound to role ${connection.DiscoveryRoleArn}`,
        )
      }

      connection.Status = "active"
      connection.AwsAccountId = account
      connection.Region = body.Region
      connection.DiscoveryRoleArn = body.DiscoveryRoleArn
      connection.DataRoleArn = body.DataRoleArn ?? connection.DataRoleArn
      save()

      return await Promise.resolve({ Connection: { ...connection } })
    },

    async DescribeConnections({ ConnectionIds }) {
      const connections = state.connections.filter(
        (c) => !ConnectionIds || ConnectionIds.includes(c.ConnectionId),
      )

      return await Promise.resolve({
        Connections: connections.map((c) => ({ ...c })),
      })
    },

    async StartAssessment({ ConnectionId, Regions, ClientToken }) {
      const existing = byToken(ClientToken)

      if (existing) {
        return { AssessmentId: existing }
      }

      const connection = findConnection("StartAssessment", ConnectionId)

      if (connection.Status !== "active") {
        refuse(
          "StartAssessment",
          "ConnectionNotActive",
          `connection ${ConnectionId} is ${connection.Status}; verify it first`,
        )
      }

      const id = newId("asmt")

      state.assessments.push({
        AssessmentId: id,
        ConnectionId,
        Regions,
        CreatedAt: now(),
        Bundles: [],
      })
      remember(ClientToken, id)
      save()

      return await Promise.resolve({ AssessmentId: id })
    },

    async DescribeAssessments({ AssessmentIds }) {
      const assessments = state.assessments.filter(
        (a) => !AssessmentIds || AssessmentIds.includes(a.AssessmentId),
      )

      return await Promise.resolve({
        Assessments: assessments.map((a) => assessmentView(a)),
      })
    },

    async GetAssessmentResults({
      AssessmentId,
      Filter,
      MaxResults,
      NextToken,
    }) {
      const stored = findAssessment("GetAssessmentResults", AssessmentId)

      if (assessmentView(stored).Stage === "discovery") {
        return { Resources: [], Links: [] }
      }

      const matching = fixture.Resources.filter(
        (r) => !Filter || r.Status === Filter,
      )

      const start = NextToken ? Number(NextToken) : 0
      const limit = MaxResults ?? MAX_RESULTS
      const page = matching.slice(start, start + limit)
      const ids = new Set(page.map((r) => r.AwsId))

      const next =
        start + limit < matching.length ? String(start + limit) : undefined

      return await Promise.resolve({
        Resources: page,
        Links: fixture.Links.filter((l) => ids.has(l.From)),
        ...(next !== undefined && { NextToken: next }),
      })
    },

    async GenerateBundle({ AssessmentId, TargetBucketS3Uri, ClientToken }) {
      const existing = byToken(ClientToken)

      if (existing) {
        return { BundleId: existing }
      }

      const stored = findAssessment("GenerateBundle", AssessmentId)
      const view = assessmentView(stored)

      if (view.Status !== "succeeded") {
        refuse(
          "GenerateBundle",
          "AssessmentNotComplete",
          `assessment ${AssessmentId} is ${view.Status}`,
        )
      }

      if (view.Verdict === "blocked") {
        const blockers = (view.Blockers ?? [])
          .map((b) => `${b.AwsId} (${b.Setting})`)
          .join("; ")

        refuse(
          "GenerateBundle",
          "AssessmentBlocked",
          `the verdict is blocked: ${blockers}`,
        )
      }

      if (!TargetBucketS3Uri.startsWith("s3://")) {
        refuse(
          "GenerateBundle",
          "ValidationException",
          "TargetBucketS3Uri must start with s3://",
        )
      }

      const id = newId("bndl")

      stored.Bundles.push({
        BundleId: id,
        TargetBucketS3Uri,
        CreatedAt: now(),
        Token: ClientToken,
      })
      remember(ClientToken, id)
      save()

      return await Promise.resolve({ BundleId: id })
    },

    async CreateCopyTask(input) {
      const existing = byToken(input.ClientToken)

      if (existing) {
        return { CopyTaskId: existing }
      }

      const connection = findConnection("CreateCopyTask", input.ConnectionId)

      if (connection.DataRoleArn === undefined) {
        refuse(
          "CreateCopyTask",
          "DataRoleMissing",
          "the connection has no data-copy role; update the stack and verify again",
        )
      }

      if (!input.ServiceRoleArn.startsWith("arn:aws:iam::")) {
        refuse(
          "CreateCopyTask",
          "ValidationException",
          "ServiceRoleArn must be an IAM role ARN",
        )
      }

      findAssessment("CreateCopyTask", input.AssessmentId)
      const id = newId("copy")

      state.copyTasks.push({
        CopyTaskId: id,
        ConnectionId: input.ConnectionId,
        AssessmentId: input.AssessmentId,
        ServiceRoleArn: input.ServiceRoleArn,
        Pass: input.Pass,
        CreatedAt: now(),
      })
      remember(input.ClientToken, id)
      save()

      return await Promise.resolve({ CopyTaskId: id })
    },

    async DescribeCopyTasks({ CopyTaskIds }) {
      const tasks = state.copyTasks.filter(
        (t) => !CopyTaskIds || CopyTaskIds.includes(t.CopyTaskId),
      )

      return await Promise.resolve({
        CopyTasks: tasks.map((t) => copyTaskView(t)),
      })
    },

    async CancelCopyTask({ CopyTaskId }) {
      const stored =
        state.copyTasks.find((t) => t.CopyTaskId === CopyTaskId) ??
        notFound("CancelCopyTask", CopyTaskId)

      if (copyTaskView(stored).Status === "running") {
        stored.CancelledAt = now()
        save()
      }

      return await Promise.resolve({ CopyTask: copyTaskView(stored) })
    },

    async GetBundleObject({ S3Uri }): Promise<BundleObject> {
      const name = S3Uri.split("/").at(-1) ?? "object"

      if (name === "DIFFERENCES.md") {
        return { FileName: name, Body: textBlob(differencesMarkdown(fixture)) }
      }

      // The sample keeps a name that OpenTofu does not load by itself, so it
      // cannot become live input to an apply.
      if (name === "copy-results.auto.tfvars.json") {
        const task = state.copyTasks
          .map((t) => copyTaskView(t))
          .find((t) => t.ResultsS3Uri === S3Uri)

        return {
          FileName: MOCK_COPY_RESULTS_NAME,
          Body: textBlob(task ? copyResultsJson(task) : "{}"),
        }
      }

      return await Promise.resolve({
        FileName: "spinny-shop-bundle-sample.txt",
        Body: textBlob(bundleSample(fixture)),
      })
    },

    async VerifyWorkload({ AssessmentId }) {
      const copied = state.copyTasks
        .filter((t) => t.AssessmentId === AssessmentId)
        .map((t) => copyTaskView(t))
        .some((t) => t.Pass === "initial" && t.Status === "succeeded")

      const status = copied ? "passed" : "pending"
      const instances = fixture.Resources.filter((r) => r.Kind === "instance")
      const data = fixture.Volumes.find((v) => !v.Root)

      const checks: WorkloadCheck[] = [
        {
          Id: "instances",
          Label: "Instances run from their copied root volumes",
          Status: status,
          Detail: instances.map((i) => i.Name ?? i.AwsId).join(", "),
        },
        {
          Id: "targets",
          Label: "Load balancer targets are healthy",
          Status: status,
          Detail: "3 of 3 targets healthy on port 80",
        },
        {
          Id: "volume",
          Label: "Data volume is attached",
          Status: status,
          Detail: data
            ? `${data.Name} at ${data.Device} on ${data.InstanceName}`
            : "",
        },
        {
          Id: "bucket",
          Label: "Bucket object count matches the source",
          Status: status,
          Detail: `${fixture.Bucket.ObjectsTotal} of ${fixture.Bucket.ObjectsTotal} objects in ${fixture.Bucket.TargetBucket}`,
        },
        {
          Id: "http",
          Label: "The application answers through the load balancer",
          Status: status,
          Detail: "HTTP 200 from / and /health",
        },
      ]

      return await Promise.resolve({ Checks: checks })
    },

    reset() {
      state = emptyState()
      storage?.removeItem(MOCK_STORAGE_KEY)
    },
  }

  return client
}

export function isVerdictReady(verdict: Verdict | undefined): boolean {
  return verdict === "ready" || verdict === "ready-with-differences"
}
