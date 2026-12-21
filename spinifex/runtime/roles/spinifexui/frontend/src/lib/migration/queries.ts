import {
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query"
import { createContext, use, useRef } from "react"

import type { MigrationClient } from "./client"
import type {
  AssessedResource,
  Assessment,
  Connection,
  GenerateBundleInput,
  StartAssessmentInput,
  MigrationResults,
  MigrationRun,
  ResourceLink,
} from "./types"

export const POLL_MS = 1000

export const MigrationClientContext = createContext<MigrationClient | null>(
  null,
)

export function useMigrationClient(): MigrationClient {
  const client = use(MigrationClientContext)

  if (!client) {
    throw new Error("useMigrationClient needs a MigrationClientContext")
  }

  return client
}

export const migrationKeys = {
  all: ["migration"] as const,
  connections: ["migration", "connections"] as const,
  assessments: ["migration", "assessments"] as const,
  results: (id: string, stage: string) =>
    ["migration", "assessments", id, "results", stage] as const,
  migrations: ["migration", "runs"] as const,
}

function newestFirst<T extends { CreatedAt: number }>(items: T[]): T[] {
  return items.toSorted((a, b) => b.CreatedAt - a.CreatedAt)
}

function running(status: string): boolean {
  return status === "pending" || status === "running"
}

export function connectionsQueryOptions(client: MigrationClient) {
  return queryOptions({
    queryKey: migrationKeys.connections,
    queryFn: async () =>
      newestFirst(
        await allConnections(
          async (input) => await client.DescribeConnections(input),
        ),
      ),
  })
}

// Reads every page of DescribeConnections.
export async function allConnections(
  describeConnections: MigrationClient["DescribeConnections"],
): Promise<Connection[]> {
  const connections: Connection[] = []
  let nextToken: string | undefined

  do {
    // Each page needs the token the one before it returned.
    // oxlint-disable-next-line no-await-in-loop
    const page = await describeConnections({ NextToken: nextToken })

    connections.push(...page.Connections)
    nextToken = page.NextToken
  } while (nextToken)

  return connections
}

// Ends the Spinifex side of every connection that is not deleted, on every
// page. The stack in AWS stays until the customer deletes it.
export async function endConnections(
  client: Pick<MigrationClient, "DescribeConnections" | "DeleteConnection">,
): Promise<void> {
  const connections = await allConnections(
    async (input) => await client.DescribeConnections(input),
  )

  await Promise.all(
    connections
      .filter((c) => c.Status !== "deleted")
      .map(
        async (c) =>
          await client.DeleteConnection({ ConnectionId: c.ConnectionId }),
      ),
  )
}

export function assessmentsQueryOptions(client: MigrationClient) {
  return queryOptions({
    queryKey: migrationKeys.assessments,
    queryFn: async () => {
      const assessments: Assessment[] = []
      let nextToken: string | undefined

      do {
        // oxlint-disable-next-line no-await-in-loop
        const page = await client.DescribeAssessments({ NextToken: nextToken })

        assessments.push(...page.Assessments)
        nextToken = page.NextToken
      } while (nextToken)

      return newestFirst(assessments)
    },
    refetchInterval: (query) =>
      query.state.data?.some(
        (a) => running(a.Status) || a.Bundles.some((b) => running(b.Status)),
      )
        ? POLL_MS
        : false,
  })
}

export function migrationsQueryOptions(client: MigrationClient) {
  return queryOptions({
    queryKey: migrationKeys.migrations,
    queryFn: async () => {
      const runs: MigrationRun[] = []
      let nextToken: string | undefined

      do {
        // oxlint-disable-next-line no-await-in-loop
        const page = await client.DescribeMigrations({ NextToken: nextToken })

        runs.push(...page.Migrations)
        nextToken = page.NextToken
      } while (nextToken)

      return newestFirst(runs)
    },
    refetchInterval: (query) =>
      query.state.data?.some((m) => running(m.Status)) ? POLL_MS : false,
  })
}

// Reads one page of the results of a run. The key holds the snapshot
// revision, so a poll reads the page again only when a new snapshot exists.
// A page that the new snapshot refuses reads page 0 of it.
export function useMigrationResults(run: MigrationRun, page: number) {
  const client = useMigrationClient()

  return useQuery({
    queryKey: [
      ...migrationKeys.migrations,
      run.MigrationId,
      "results",
      run.ResultsRevision,
      page,
    ],
    enabled: run.ResultsRevision > 0,
    staleTime: Infinity,
    queryFn: async (): Promise<{ page: number; results: MigrationResults }> => {
      if (page > 0) {
        try {
          return {
            page,
            results: await client.GetMigrationResults({
              MigrationId: run.MigrationId,
              NextToken: `${run.ResultsRevision}.${page}`,
            }),
          }
        } catch (error) {
          if (
            !(error instanceof Error) ||
            error.name !== "ValidationException"
          ) {
            throw error
          }
        }
      }

      return {
        page: 0,
        results: await client.GetMigrationResults({
          MigrationId: run.MigrationId,
        }),
      }
    },
  })
}

export function useMigrations() {
  return useQuery(migrationsQueryOptions(useMigrationClient()))
}

// The server binds a token to the assessment and the role, so the token
// stays the same for a repeat of one request and changes with either value.
export function useStartMigration() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()
  const sent = useRef<{ key: string; token: string }>(undefined)

  return useMutation({
    mutationFn: async ({
      assessmentId,
      serviceRoleArn,
    }: {
      assessmentId: string
      serviceRoleArn?: string
    }) => {
      const arn = serviceRoleArn?.trim() ?? ""
      const key = `${assessmentId}\n${arn}`

      if (sent.current?.key !== key) {
        sent.current = { key, token: crypto.randomUUID() }
      }

      return await client.StartMigration({
        AssessmentId: assessmentId,
        ClientToken: sent.current.token,
        ...(arn !== "" && { ServiceRoleArn: arn }),
      })
    },
    onSuccess: invalidate,
  })
}

export function useRetryMigration() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (migrationId: string) =>
      await client.RetryMigration({ MigrationId: migrationId }),
    onSuccess: invalidate,
  })
}

export function useConnections() {
  return useQuery(connectionsQueryOptions(useMigrationClient()))
}

export function useAssessments() {
  return useQuery(assessmentsQueryOptions(useMigrationClient()))
}

// The results change only when the job moves to its next stage, so the stage
// is in the key and a finished assessment reads them once.
export function useAssessmentResults(assessment: Assessment | undefined) {
  const client = useMigrationClient()
  const id = assessment?.AssessmentId ?? ""
  const stage = assessment?.Stage ?? "discovery"

  return useQuery({
    queryKey: migrationKeys.results(id, stage),
    enabled: assessment !== undefined && stage !== "discovery",
    queryFn: async () => {
      const resources: AssessedResource[] = []
      const links: ResourceLink[] = []
      let nextToken: string | undefined

      do {
        // oxlint-disable-next-line no-await-in-loop
        const page = await client.GetAssessmentResults({
          AssessmentId: id,
          NextToken: nextToken,
        })

        resources.push(...page.Resources)
        links.push(...page.Links)
        nextToken = page.NextToken
      } while (nextToken)

      return { resources, links }
    },
  })
}

function useInvalidate() {
  const queryClient = useQueryClient()

  return async () => {
    await queryClient.invalidateQueries({ queryKey: migrationKeys.all })
  }
}

export function useCreateConnection() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (name: string) =>
      await client.CreateConnection({
        Name: name,
        ClientToken: crypto.randomUUID(),
      }),
    onSuccess: invalidate,
  })
}

export function useConnectionTemplate() {
  const client = useMigrationClient()

  return useMutation({
    mutationFn: async (connectionId: string) =>
      await client.GetConnectionTemplate({ ConnectionId: connectionId }),
  })
}

// The template, stack name and parameters of one connection.
export function useTemplateParameters(connectionId: string) {
  const client = useMigrationClient()

  return useQuery({
    queryKey: ["migration", "template", connectionId],
    queryFn: async () =>
      await client.GetConnectionTemplate({ ConnectionId: connectionId }),
    staleTime: Infinity,
  })
}

// The quick-create link for one connection and region.
export function useQuickCreate(connectionId: string, region: string) {
  const client = useMigrationClient()

  return useQuery({
    queryKey: ["migration", "quick-create", connectionId, region],
    queryFn: async () =>
      await client.GetConnectionTemplate({
        ConnectionId: connectionId,
        Region: region,
      }),
    enabled: region !== "",
    staleTime: Infinity,
  })
}

// Saves text as a file in the browser.
export function saveTextFile(fileName: string, text: string): void {
  const url = URL.createObjectURL(new Blob([text], { type: "text/yaml" }))
  const anchor = document.createElement("a")

  anchor.href = url
  anchor.download = fileName
  anchor.click()
  URL.revokeObjectURL(url)
}

export function useVerifyConnection() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (input: {
      ConnectionId: string
      ConnectionCode: string
    }) => await client.VerifyConnection(input),
    onSuccess: invalidate,
  })
}

export function useStartAssessment() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (input: Omit<StartAssessmentInput, "ClientToken">) =>
      await client.StartAssessment({
        ...input,
        ClientToken: crypto.randomUUID(),
      }),
    onSuccess: invalidate,
  })
}

export function useGenerateBundle() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (input: Omit<GenerateBundleInput, "ClientToken">) =>
      await client.GenerateBundle({
        ...input,
        ClientToken: crypto.randomUUID(),
      }),
    onSuccess: invalidate,
  })
}

// Saves an object of the customer's bucket as a file in the browser.
export function useDownload() {
  const client = useMigrationClient()

  return useMutation({
    mutationFn: async (s3Uri: string) => {
      const object = await client.GetBundleObject({ S3Uri: s3Uri })

      const url = URL.createObjectURL(object.Body)

      const anchor = document.createElement("a")

      anchor.href = url
      anchor.download = object.FileName
      anchor.click()
      URL.revokeObjectURL(url)

      return object
    },
  })
}
