import {
  DescribeClustersCommand,
  DescribeContainerInstancesCommand,
  DescribeServicesCommand,
  DescribeTaskDefinitionCommand,
  DescribeTasksCommand,
  paginateListClusters,
  paginateListContainerInstances,
  paginateListServices,
  paginateListTaskDefinitions,
  paginateListTasks,
} from "@aws-sdk/client-ecs"
import { queryOptions } from "@tanstack/react-query"

import { getEcsClient } from "@/lib/aws-client"

const CLUSTER_STALE_TIME = 30_000
const TASK_STALE_TIME = 15_000

// AWS refuses a describe call with more items than these.
const DESCRIBE_CLUSTERS_MAX = 100
const DESCRIBE_SERVICES_MAX = 10
const DESCRIBE_TASKS_MAX = 100

// describeInBatches sends one describe call per batch of at most size items, in
// sequence so a large cluster does not burst the API, and keeps list order.
export async function describeInBatches<T>(
  items: string[],
  size: number,
  describe: (batch: string[]) => Promise<T[] | undefined>,
): Promise<T[]> {
  const out: T[] = []

  for (let i = 0; i < items.length; i += size) {
    // oxlint-disable-next-line no-await-in-loop -- one batch at a time keeps a large cluster under the API burst quota
    const described = await describe(items.slice(i, i + size))

    out.push(...(described ?? []))
  }

  return out
}

// ecsClustersQueryOptions lists cluster ARNs then describes them so the list can
// render names and status in one query. ListClusters returns ARNs only.
export const ecsClustersQueryOptions = queryOptions({
  queryKey: ["ecs", "clusters"],
  queryFn: async () => {
    const client = getEcsClient()
    const clusterArns: string[] = []

    for await (const page of paginateListClusters({ client }, {})) {
      clusterArns.push(...(page.clusterArns ?? []))
    }

    return await describeInBatches(
      clusterArns,
      DESCRIBE_CLUSTERS_MAX,
      async (clusters) => {
        const described = await client.send(
          new DescribeClustersCommand({ clusters }),
        )

        return described.clusters
      },
    )
  },
  staleTime: CLUSTER_STALE_TIME,
})

export const ecsClusterQueryOptions = (clusterName: string) =>
  queryOptions({
    queryKey: ["ecs", "clusters", clusterName],
    queryFn: async () => {
      const described = await getEcsClient().send(
        new DescribeClustersCommand({
          clusters: [clusterName],
          include: ["TAGS"],
        }),
      )

      return described.clusters?.[0] ?? null
    },
    staleTime: CLUSTER_STALE_TIME,
  })

export const ecsServicesQueryOptions = (clusterName: string) =>
  queryOptions({
    queryKey: ["ecs", "clusters", clusterName, "services"],
    queryFn: async () => {
      const client = getEcsClient()

      const serviceArns: string[] = []

      for await (const page of paginateListServices(
        { client },
        { cluster: clusterName },
      )) {
        serviceArns.push(...(page.serviceArns ?? []))
      }

      return await describeInBatches(
        serviceArns,
        DESCRIBE_SERVICES_MAX,
        async (services) => {
          const described = await client.send(
            new DescribeServicesCommand({ cluster: clusterName, services }),
          )

          return described.services
        },
      )
    },
    staleTime: CLUSTER_STALE_TIME,
  })

export const ecsTasksQueryOptions = (clusterName: string) =>
  queryOptions({
    queryKey: ["ecs", "clusters", clusterName, "tasks"],
    queryFn: async () => {
      const client = getEcsClient()

      const taskArns: string[] = []

      for await (const page of paginateListTasks(
        { client },
        { cluster: clusterName },
      )) {
        taskArns.push(...(page.taskArns ?? []))
      }

      return await describeInBatches(
        taskArns,
        DESCRIBE_TASKS_MAX,
        async (tasks) => {
          const described = await client.send(
            new DescribeTasksCommand({ cluster: clusterName, tasks }),
          )

          return described.tasks
        },
      )
    },
    staleTime: TASK_STALE_TIME,
  })

export const ecsContainerInstancesQueryOptions = (clusterName: string) =>
  queryOptions({
    queryKey: ["ecs", "clusters", clusterName, "container-instances"],
    queryFn: async () => {
      const client = getEcsClient()

      const containerInstanceArns: string[] = []

      for await (const page of paginateListContainerInstances(
        { client },
        { cluster: clusterName },
      )) {
        containerInstanceArns.push(...(page.containerInstanceArns ?? []))
      }

      if (containerInstanceArns.length === 0) {
        return []
      }

      const described = await client.send(
        new DescribeContainerInstancesCommand({
          cluster: clusterName,
          containerInstances: containerInstanceArns,
        }),
      )

      return described.containerInstances ?? []
    },
    staleTime: CLUSTER_STALE_TIME,
  })

// ecsTaskDefinitionsQueryOptions returns the family:revision ARNs. Task
// definitions are account-scoped, so this query is not cluster-keyed.
export const ecsTaskDefinitionsQueryOptions = queryOptions({
  queryKey: ["ecs", "task-definitions"],
  queryFn: async () => {
    const arns: string[] = []

    for await (const page of paginateListTaskDefinitions(
      { client: getEcsClient() },
      {},
    )) {
      arns.push(...(page.taskDefinitionArns ?? []))
    }

    return arns
  },
  staleTime: CLUSTER_STALE_TIME,
})

// ecsTaskDefinitionQueryOptions resolves a single revision so a wizard can read
// its network mode (awsvpc gating) and default container name/port for a load
// balancer. The ref is "family", "family:revision", or an ARN.
export const ecsTaskDefinitionQueryOptions = (taskDefinition: string) =>
  queryOptions({
    queryKey: ["ecs", "task-definitions", taskDefinition],
    queryFn: async () => {
      const out = await getEcsClient().send(
        new DescribeTaskDefinitionCommand({ taskDefinition }),
      )

      return out.taskDefinition
    },
    enabled: taskDefinition !== "",
    staleTime: CLUSTER_STALE_TIME,
  })
