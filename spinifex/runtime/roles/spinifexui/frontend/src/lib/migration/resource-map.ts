import type { AssessedResource, ResourceLink } from "./types"

export interface MapVolume {
  resource: AssessedResource
  device: string
}

export interface MapMember {
  resource: AssessedResource
  volumes: MapVolume[]
  // Names of the instances a load balancer reaches through its target groups.
  targets: string[]
  targetIds: string[]
}

export interface MapSubnet {
  subnet: AssessedResource
  routeTable?: AssessedResource
  members: MapMember[]
}

export interface MapZone {
  zone: string
  subnets: MapSubnet[]
}

export interface MapVpc {
  vpc: AssessedResource
  gateways: AssessedResource[]
  securityGroups: AssessedResource[]
  zones: MapZone[]
}

export interface ResourceMapModel {
  vpcs: MapVpc[]
  // Resources outside a VPC that the customer recognises on a map.
  regional: AssessedResource[]
  // Every other resource, such as rules and listeners; the list shows them.
  hidden: number
}

const REGIONAL_KINDS = new Set([
  "s3_bucket",
  "eip",
  "key_pair",
  "ami",
  "iam_role",
  "iam_policy",
  "instance_profile",
  "target_group",
])

export function displayName(resource: AssessedResource): string {
  return resource.Name ?? resource.AwsId
}

// Groups the resources by the typed links: subnets in a VPC, members in a
// subnet, volumes attached to an instance, targets of a load balancer.
export function buildResourceMap(
  resources: AssessedResource[],
  links: ResourceLink[],
): ResourceMapModel {
  const byId = new Map(resources.map((r) => [r.AwsId, r]))
  const placed = new Set<string>()

  const from = (type: string, to: string) =>
    links
      .filter((l) => l.Type === type && l.To === to)
      .flatMap((l) => {
        const resource = byId.get(l.From)

        return resource ? [{ resource, link: l }] : []
      })

  const to = (type: string, fromId: string) =>
    links
      .filter((l) => l.Type === type && l.From === fromId)
      .flatMap((l) => byId.get(l.To) ?? [])

  function member(resource: AssessedResource): MapMember {
    placed.add(resource.AwsId)

    const volumes = from("attached", resource.AwsId)
      .filter(({ resource: v }) => v.Kind === "ebs_volume")
      .map(({ resource: v, link }) => {
        placed.add(v.AwsId)

        return { resource: v, device: link.Detail ?? "" }
      })
      .toSorted((a, b) => a.device.localeCompare(b.device))

    const listeners = from("listener-of", resource.AwsId).map((l) => l.resource)

    const reached = listeners
      .flatMap((l) => to("forwards", l.AwsId))
      .flatMap((tg) => to("targets", tg.AwsId))

    const targets = reached.map((instance) => displayName(instance))

    return {
      resource,
      volumes,
      targets: [...new Set(targets)].toSorted(),
      targetIds: [...new Set(reached.map((instance) => instance.AwsId))],
    }
  }

  function vpcGroup(vpc: AssessedResource): MapVpc {
    placed.add(vpc.AwsId)
    const inVpc = from("in", vpc.AwsId).map((l) => l.resource)
    const subnets = inVpc.filter((r) => r.Kind === "subnet")
    const securityGroups = inVpc.filter((r) => r.Kind === "security_group")
    const gateways = from("attached", vpc.AwsId).map((l) => l.resource)

    for (const r of [...subnets, ...securityGroups, ...gateways]) {
      placed.add(r.AwsId)
    }

    const zones = new Map<string, MapSubnet[]>()

    for (const subnet of subnets.toSorted((a, b) =>
      displayName(a).localeCompare(displayName(b)),
    )) {
      const zone = subnet.AvailabilityZone ?? "regional"
      const routeTable = from("associated", subnet.AwsId)[0]?.resource

      if (routeTable) {
        placed.add(routeTable.AwsId)
      }

      const members = from("in", subnet.AwsId)
        .map((l) => member(l.resource))
        .toSorted((a, b) =>
          displayName(a.resource).localeCompare(displayName(b.resource)),
        )

      zones.set(zone, [
        ...(zones.get(zone) ?? []),
        { subnet, routeTable, members },
      ])
    }

    return {
      vpc,
      gateways,
      securityGroups,
      zones: [...zones.entries()]
        .toSorted(([a], [b]) => a.localeCompare(b))
        .map(([zone, list]) => ({ zone, subnets: list })),
    }
  }

  const vpcs = resources.flatMap((r) => (r.Kind === "vpc" ? [vpcGroup(r)] : []))

  const regional = resources.filter(
    (r) => !placed.has(r.AwsId) && REGIONAL_KINDS.has(r.Kind),
  )

  for (const r of regional) {
    placed.add(r.AwsId)
  }

  return {
    vpcs,
    regional,
    hidden: resources.filter((r) => !placed.has(r.AwsId)).length,
  }
}

// The resources in the order the map draws them: each VPC from the top, then
// the regional column.
export function mapOrder(model: ResourceMapModel): string[] {
  return [
    ...model.vpcs.flatMap((group) => [
      group.vpc.AwsId,
      ...group.gateways.map((g) => g.AwsId),
      ...group.zones.flatMap((zone) =>
        zone.subnets.flatMap((subnet) => [
          subnet.subnet.AwsId,
          ...subnet.members.flatMap((m) => [
            m.resource.AwsId,
            ...m.volumes.map((v) => v.resource.AwsId),
          ]),
        ]),
      ),
    ]),
    ...model.regional.map((r) => r.AwsId),
  ]
}

export interface ResourceLinkView {
  direction: "to" | "from"
  type: string
  other: string
  detail?: string
}

// Every link that touches a resource, read from that resource's side.
export function linksOf(
  id: string,
  resources: AssessedResource[],
  links: ResourceLink[],
): ResourceLinkView[] {
  const byId = new Map(resources.map((r) => [r.AwsId, r]))

  const name = (otherId: string) => {
    const other = byId.get(otherId)

    return other ? displayName(other) : otherId
  }

  return links.flatMap((l): ResourceLinkView[] => {
    if (l.From === id) {
      return [
        { direction: "to", type: l.Type, other: name(l.To), detail: l.Detail },
      ]
    }

    if (l.To === id) {
      return [
        {
          direction: "from",
          type: l.Type,
          other: name(l.From),
          detail: l.Detail,
        },
      ]
    }

    return []
  })
}
