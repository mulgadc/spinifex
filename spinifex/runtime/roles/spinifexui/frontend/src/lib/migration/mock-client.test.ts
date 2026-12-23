import { beforeEach, describe, expect, it } from "vitest"

import { SignedFetchError } from "@/lib/signed-fetch"

import {
  BUNDLE_MS,
  CHECK_MS,
  createMockMigrationClient,
  DISCOVERY_MS,
  type MockMigrationClient,
  plannedResources,
  sampleConnectionCode,
  STACK_CREATE_MS,
  VERIFY_MS,
} from "./mock-client.test-utils"
import { SAMPLE_FIXTURE } from "./sample-fixture.test-utils"

const ROLE = "arn:aws:iam::000000000000:role/spinifex-migration-copy"

const NO_MAPPINGS = { Regions: {}, AvailabilityZones: {}, InstanceTypes: {} }

let clock = 0
let client: MockMigrationClient

function tick(ms: number) {
  clock += ms
}

async function connectionsOf(source: MockMigrationClient) {
  const { Connections } = await source.DescribeConnections({})

  return Connections
}

async function assessmentOf(id: string) {
  const { Assessments } = await client.DescribeAssessments({
    AssessmentIds: [id],
  })

  return Assessments[0]
}

async function copyTaskOf(id: string) {
  const { CopyTasks } = await client.DescribeCopyTasks({ CopyTaskIds: [id] })

  return CopyTasks[0]
}

async function connected(): Promise<string> {
  const { Connection } = await client.CreateConnection({
    Name: "shop",
    ClientToken: "conn-token",
  })

  await client.VerifyConnection({
    ConnectionId: Connection.ConnectionId,
    ConnectionCode: sampleConnectionCode(Connection.ConnectionId),
  })

  return Connection.ConnectionId
}

async function assessed(): Promise<{ connectionId: string; id: string }> {
  const connectionId = await connected()

  const { AssessmentId } = await client.StartAssessment({
    ConnectionId: connectionId,
    Regions: ["us-east-1"],
    ClientToken: "asmt-token",
  })

  tick(DISCOVERY_MS + CHECK_MS)

  return { connectionId, id: AssessmentId }
}

describe("createMockMigrationClient", () => {
  beforeEach(() => {
    clock = 1_000_000
    client = createMockMigrationClient({ now: () => clock })
  })

  describe("connections", () => {
    it("takes the account and the Region from the pasted code", async () => {
      const id = await connected()
      const { Connections } = await client.DescribeConnections({})

      expect(Connections).toHaveLength(1)
      expect(Connections[0]).toMatchObject({
        ConnectionId: id,
        Status: "active",
        AwsAccountId: SAMPLE_FIXTURE.Source.AwsAccountId,
        Region: SAMPLE_FIXTURE.Source.Region,
      })
    })

    it("returns the same connection for a repeated client token", async () => {
      const first = await client.CreateConnection({
        Name: "a",
        ClientToken: "t",
      })

      const second = await client.CreateConnection({
        Name: "a",
        ClientToken: "t",
      })

      expect(second.Connection.ConnectionId).toBe(first.Connection.ConnectionId)
      await expect(connectionsOf(client)).resolves.toHaveLength(1)
    })

    it.each([
      ["a code without the prefix", () => "not-a-code"],
      ["a damaged code", () => "spxmig1.!!!"],
      [
        "ARNs from two accounts",
        (id: string) =>
          sampleConnectionCode(id, {
            anchor: "111111111111",
            roles: "222222222222",
          }),
      ],
      [
        "a code for another connection",
        () => sampleConnectionCode("conn-other"),
      ],
    ])("refuses %s", async (_, code) => {
      const { Connection } = await client.CreateConnection({
        Name: "a",
        ClientToken: "t",
      })

      const verify = client.VerifyConnection({
        ConnectionId: Connection.ConnectionId,
        ConnectionCode: code(Connection.ConnectionId),
      })

      await expect(verify).rejects.toBeInstanceOf(SignedFetchError)
      await expect(verify).rejects.toMatchObject({
        name: "InvalidConnectionCode",
      })
    })

    it("refuses a code from a second account once bound", async () => {
      const id = await connected()

      const verify = client.VerifyConnection({
        ConnectionId: id,
        ConnectionCode: sampleConnectionCode(id, {
          anchor: "333333333333",
          roles: "333333333333",
        }),
      })

      await expect(verify).rejects.toBeInstanceOf(SignedFetchError)
      await expect(verify).rejects.toMatchObject({ name: "ConnectionBound" })
    })

    it("binds a discovery-only code and then adds the data role", async () => {
      const { Connection } = await client.CreateConnection({
        Name: "a",
        ClientToken: "t",
      })

      const id = Connection.ConnectionId

      const first = await client.VerifyConnection({
        ConnectionId: id,
        ConnectionCode: sampleConnectionCode(id, undefined, {
          discoveryOnly: true,
        }),
      })

      expect(first.Connection.Status).toBe("active")
      expect(first.Connection.DataRoleArn).toBeUndefined()

      const second = await client.VerifyConnection({
        ConnectionId: id,
        ConnectionCode: sampleConnectionCode(id),
      })

      expect(second.Connection.DiscoveryRoleArn).toBe(
        first.Connection.DiscoveryRoleArn,
      )
      expect(second.Connection.DataRoleArn).toMatch(/SpinifexMigrationData-/u)
    })

    it("refuses a code that replaces the bound discovery role", async () => {
      const id = await connected()

      const verify = client.VerifyConnection({
        ConnectionId: id,
        ConnectionCode: sampleConnectionCode(id, undefined, {
          discoveryRole: `Other-${id}`,
        }),
      })

      await expect(verify).rejects.toMatchObject({ name: "ConnectionBound" })
    })
  })

  describe("assessments", () => {
    it("refuses to start on a connection that is not verified", async () => {
      const { Connection } = await client.CreateConnection({
        Name: "a",
        ClientToken: "t",
      })

      const start = client.StartAssessment({
        ConnectionId: Connection.ConnectionId,
        Regions: ["us-east-1"],
        ClientToken: "s",
      })

      await expect(start).rejects.toBeInstanceOf(SignedFetchError)
      await expect(start).rejects.toMatchObject({ name: "ConnectionNotActive" })
    })

    it("moves through discovery and check to a verdict as time passes", async () => {
      const connectionId = await connected()

      const { AssessmentId } = await client.StartAssessment({
        ConnectionId: connectionId,
        Regions: ["us-east-1"],
        ClientToken: "s",
      })

      const read = async () => await assessmentOf(AssessmentId)

      await expect(read()).resolves.toMatchObject({
        Stage: "discovery",
        Progress: 0,
      })
      const discovering = await read()

      expect(discovering?.Verdict).toBeUndefined()

      tick(DISCOVERY_MS)
      await expect(read()).resolves.toMatchObject({
        Stage: "check",
        Status: "running",
      })

      tick(CHECK_MS)

      await expect(read()).resolves.toMatchObject({
        Stage: "complete",
        Status: "succeeded",
        Progress: 100,
        Verdict: SAMPLE_FIXTURE.Verdict.Verdict,
        VerdictBanner: SAMPLE_FIXTURE.Verdict.Banner,
      })
    })

    it("returns no resources during discovery and pages them after", async () => {
      const connectionId = await connected()

      const { AssessmentId } = await client.StartAssessment({
        ConnectionId: connectionId,
        Regions: ["us-east-1"],
        ClientToken: "s",
      })

      const early = await client.GetAssessmentResults({ AssessmentId })

      expect(early.Resources).toStrictEqual([])

      tick(DISCOVERY_MS + CHECK_MS)

      const first = await client.GetAssessmentResults({
        AssessmentId,
        MaxResults: 10,
      })

      expect(first.Resources).toHaveLength(10)
      expect(first.NextToken).toBe("10")

      const ids = new Set(first.Resources.map((r) => r.AwsId))

      expect(first.Links.every((l) => ids.has(l.From))).toBeTruthy()

      const rest = await client.GetAssessmentResults({
        AssessmentId,
        NextToken: first.NextToken,
        MaxResults: 1000,
      })

      expect(rest.NextToken).toBeUndefined()
      expect(first.Resources.length + rest.Resources.length).toBe(
        SAMPLE_FIXTURE.Resources.length,
      )
    })

    it("refuses a bundle before the assessment completes", async () => {
      const connectionId = await connected()

      const { AssessmentId } = await client.StartAssessment({
        ConnectionId: connectionId,
        Regions: ["us-east-1"],
        ClientToken: "s",
      })

      const generate = client.GenerateBundle({
        AssessmentId,
        TargetBucketS3Uri: "s3://shop-migration",
        Mappings: NO_MAPPINGS,
        ClientToken: "b",
      })

      await expect(generate).rejects.toBeInstanceOf(SignedFetchError)
      await expect(generate).rejects.toMatchObject({
        name: "AssessmentNotComplete",
      })
    })

    it("refuses a bundle when the verdict is blocked", async () => {
      client = createMockMigrationClient({
        now: () => clock,
        fixture: {
          ...SAMPLE_FIXTURE,
          Verdict: { Verdict: "blocked", Banner: "Blocked." },
        },
      })

      const { id } = await assessed()

      const generate = client.GenerateBundle({
        AssessmentId: id,
        TargetBucketS3Uri: "s3://shop-migration",
        Mappings: NO_MAPPINGS,
        ClientToken: "b",
      })

      await expect(generate).rejects.toBeInstanceOf(SignedFetchError)
      await expect(generate).rejects.toMatchObject({
        name: "AssessmentBlocked",
      })
    })

    it("finishes a bundle with the bundle and DIFFERENCES.md objects", async () => {
      const { id } = await assessed()

      await client.GenerateBundle({
        AssessmentId: id,
        TargetBucketS3Uri: "s3://shop-migration/",
        Mappings: NO_MAPPINGS,
        ClientToken: "b",
      })

      tick(BUNDLE_MS)

      const assessment = await assessmentOf(id)

      const bundle = assessment?.Bundles[0]

      expect(bundle?.Status).toBe("succeeded")
      expect(bundle?.DifferencesS3Uri).toMatch(
        /^s3:\/\/shop-migration\/shop-bndl-\w+\/DIFFERENCES\.md$/u,
      )

      const differences = await client.GetBundleObject({
        S3Uri: bundle?.DifferencesS3Uri ?? "",
      })

      await expect(differences.Body.text()).resolves.toContain("# DIFFERENCES")
    })
  })

  describe("copy tasks", () => {
    it("counts blocks up to the total and gives each root volume an AMI", async () => {
      const { connectionId, id } = await assessed()

      const { CopyTaskId } = await client.CreateCopyTask({
        ConnectionId: connectionId,
        AssessmentId: id,
        ServiceRoleArn: ROLE,
        Pass: "initial",
        Volumes: [],
        Buckets: [],
        ClientToken: "c",
      })

      const read = async () => await copyTaskOf(CopyTaskId)

      tick(2000)
      const running = await read()

      expect(running?.Status).toBe("running")
      expect(
        running?.Volumes.every((v) => v.ImageId === undefined),
      ).toBeTruthy()
      expect(running?.ResultsS3Uri).toBeUndefined()

      tick(3_600_000)
      const done = await read()

      expect(done?.Status).toBe("succeeded")

      for (const volume of done?.Volumes ?? []) {
        expect(volume.BlocksChecked).toBe(volume.BlocksTotal)
        expect(volume.MiBps).toBe(0)
        expect(volume.ImageId !== undefined).toBe(volume.Root)
      }

      expect(done?.Buckets[0]?.ObjectsCopied).toBe(
        SAMPLE_FIXTURE.Bucket.ObjectsTotal,
      )

      const results = await client.GetBundleObject({
        S3Uri: done?.ResultsS3Uri ?? "",
      })

      await expect(results.Body.text()).resolves.toContain(
        '"copied_volume_ids"',
      )
      expect(results.FileName).not.toMatch(/\.tfvars(?:\.json)?$/u)
    })

    it("keeps the cancelled progress and stops the clock", async () => {
      const { connectionId, id } = await assessed()

      const { CopyTaskId } = await client.CreateCopyTask({
        ConnectionId: connectionId,
        AssessmentId: id,
        ServiceRoleArn: ROLE,
        Pass: "initial",
        Volumes: [],
        Buckets: [],
        ClientToken: "c",
      })

      tick(2000)
      const { CopyTask } = await client.CancelCopyTask({ CopyTaskId })

      expect(CopyTask.Status).toBe("cancelled")

      tick(3_600_000)

      const later = await copyTaskOf(CopyTaskId)

      expect(later?.Progress).toBe(CopyTask.Progress)
    })

    it("refuses a service role that is not an IAM role ARN", async () => {
      const { connectionId, id } = await assessed()

      const create = client.CreateCopyTask({
        ConnectionId: connectionId,
        AssessmentId: id,
        ServiceRoleArn: "spinifex-migration-copy",
        Pass: "initial",
        Volumes: [],
        Buckets: [],
        ClientToken: "c",
      })

      await expect(create).rejects.toBeInstanceOf(SignedFetchError)
      await expect(create).rejects.toMatchObject({
        name: "ValidationException",
      })
    })
  })

  describe("storage", () => {
    it("keeps the records across clients until reset", async () => {
      const store = new Map<string, string>()

      const storage = {
        getItem: (key: string) => store.get(key) ?? null,
        setItem: (key: string, value: string) => {
          store.set(key, value)
        },
        removeItem: (key: string) => {
          store.delete(key)
        },
      }

      client = createMockMigrationClient({ now: () => clock, storage })
      await connected()

      const reloaded = createMockMigrationClient({ now: () => clock, storage })

      await expect(connectionsOf(reloaded)).resolves.toHaveLength(1)

      reloaded.reset()

      const fresh = createMockMigrationClient({ now: () => clock, storage })

      await expect(connectionsOf(fresh)).resolves.toHaveLength(0)
    })
  })

  describe("automatic connect", () => {
    it("binds the account only after the stack exists and is verified", async () => {
      const { Connection } = await client.CreateConnection({
        Name: "shop",
        ClientToken: "auto",
      })

      const id = Connection.ConnectionId

      tick(STACK_CREATE_MS * 10)
      await expect(connectionsOf(client)).resolves.toMatchObject([
        { Status: "pending", SetupStage: "waiting-for-stack" },
      ])

      client.stackCreated(id)
      tick(STACK_CREATE_MS)
      await expect(connectionsOf(client)).resolves.toMatchObject([
        { Status: "pending", SetupStage: "verifying" },
      ])

      tick(VERIFY_MS)
      await expect(connectionsOf(client)).resolves.toMatchObject([
        {
          Status: "active",
          AwsAccountId: SAMPLE_FIXTURE.Source.AwsAccountId,
        },
      ])
    })

    it("ignores a stack signal for an unknown connection", async () => {
      client.stackCreated("conn-unknown")

      await expect(connectionsOf(client)).resolves.toHaveLength(0)
    })
  })

  describe("StartMigration", () => {
    it("refuses an assessment that has not finished", async () => {
      const connectionId = await connected()

      const { AssessmentId } = await client.StartAssessment({
        ConnectionId: connectionId,
        Regions: ["ap-southeast-2"],
        ClientToken: "early",
      })

      await expect(
        client.StartMigration({
          AssessmentId,
          ClientToken: "m",
          ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
        }),
      ).rejects.toThrow(/not ready to migrate/u)
    })

    it("copies, plans, then creates every planned resource once", async () => {
      const { id } = await assessed()

      const { MigrationId } = await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })

      const again = await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })

      expect(again.MigrationId).toBe(MigrationId)

      const runOf = async () => {
        const { Migrations } = await client.DescribeMigrations({
          MigrationIds: [MigrationId],
        })

        return Migrations[0]
      }

      await expect(runOf()).resolves.toMatchObject({
        Phase: "copy",
        AppliedCount: 0,
      })
      const copying = await runOf()

      expect(copying?.Plan).toBeUndefined()

      tick(3_600_000)

      const done = await runOf()
      const planned = plannedResources(SAMPLE_FIXTURE)

      expect(done).toMatchObject({
        Status: "succeeded",
        Phase: "complete",
        Applied: [],
        AppliedCount: planned.length,
      })
      expect(done?.Copy.Volumes).toStrictEqual([])

      const results = await client.GetMigrationResults({ MigrationId })

      expect(results.ResultsRevision).toBe(done?.ResultsRevision)
      expect(results.Applied.map((r) => r.Address)).toStrictEqual(
        planned.map((r) => r.Address),
      )
      expect(new Set(planned.map((r) => r.Address)).size).toBe(planned.length)
      expect(
        results.Volumes.every((v) => v.Status === "succeeded"),
      ).toBeTruthy()
      expect(done?.Endpoint).toBeDefined()
    })
  })
})
