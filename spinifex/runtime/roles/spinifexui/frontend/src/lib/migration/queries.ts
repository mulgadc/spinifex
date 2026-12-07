import {
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query"
import { createContext, use } from "react"

import type { MigrationClient } from "./client"
import type {
  AssessedResource,
  Assessment,
  Connection,
  CopyTask,
  CreateCopyTaskInput,
  GenerateBundleInput,
  StartAssessmentInput,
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
  copyTasks: ["migration", "copy-tasks"] as const,
  migrations: ["migration", "runs"] as const,
  checks: (id: string) => ["migration", "checks", id] as const,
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
    queryFn: async () => {
      const connections: Connection[] = []
      let nextToken: string | undefined

      do {
        // Each page needs the token the one before it returned.
        // oxlint-disable-next-line no-await-in-loop
        const page = await client.DescribeConnections({ NextToken: nextToken })

        connections.push(...page.Connections)
        nextToken = page.NextToken
      } while (nextToken)

      return newestFirst(connections)
    },
    // Only the mock's stand-in stack turns a connection active by itself; a
    // real one turns active when the customer pastes the code.
    refetchInterval: (query) =>
      query.state.data?.[0]?.SetupStage === undefined ? false : POLL_MS,
  })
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

export function copyTasksQueryOptions(client: MigrationClient) {
  return queryOptions({
    queryKey: migrationKeys.copyTasks,
    queryFn: async () => {
      const tasks: CopyTask[] = []
      let nextToken: string | undefined

      do {
        // oxlint-disable-next-line no-await-in-loop
        const page = await client.DescribeCopyTasks({ NextToken: nextToken })

        tasks.push(...page.CopyTasks)
        nextToken = page.NextToken
      } while (nextToken)

      return newestFirst(tasks)
    },
    refetchInterval: (query) =>
      query.state.data?.some((t) => running(t.Status)) ? POLL_MS : false,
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

export function useMigrations() {
  return useQuery(migrationsQueryOptions(useMigrationClient()))
}

export function useStartMigration() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (assessmentId: string) =>
      await client.StartMigration({
        AssessmentId: assessmentId,
        ClientToken: crypto.randomUUID(),
      }),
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

export function useCopyTasks() {
  return useQuery(copyTasksQueryOptions(useMigrationClient()))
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

export function useWorkloadChecks(assessmentId: string | undefined) {
  const client = useMigrationClient()

  return useQuery({
    queryKey: migrationKeys.checks(assessmentId ?? ""),
    enabled: assessmentId !== undefined,
    queryFn: async () => {
      const { Checks } = await client.VerifyWorkload({
        AssessmentId: assessmentId ?? "",
      })

      return Checks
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

export function useCreateCopyTask() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (input: Omit<CreateCopyTaskInput, "ClientToken">) =>
      await client.CreateCopyTask({
        ...input,
        ClientToken: crypto.randomUUID(),
      }),
    onSuccess: invalidate,
  })
}

export function useCancelCopyTask() {
  const client = useMigrationClient()
  const invalidate = useInvalidate()

  return useMutation({
    mutationFn: async (copyTaskId: string) =>
      await client.CancelCopyTask({ CopyTaskId: copyTaskId }),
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
