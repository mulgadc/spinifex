import {
  displayName,
  type MapMember,
  type MapSubnet,
  type MapVpc,
  type ResourceMapModel,
} from "./resource-map"
import type { AssessedResource, ResourceLink } from "./types"

export const CARD_WIDTH = 220
export const CARD_HEIGHT = 88

const PAD = 16
const HEAD = 24
const GAP_X = 24
const GAP_Y = 32
const GAP_BOX = 48

export interface GraphCard {
  id: string
  // The resource the card stands for; a note card has none.
  resource?: AssessedResource
  label: string
  detail: string
}

export interface GraphBox {
  id: string
  label: string
  x: number
  y: number
  width: number
  height: number
}

export interface GraphEdge {
  id: string
  // The ends carry no direction; the canvas orients each line by place.
  a: string
  b: string
  label?: string
  // A route to the internet, drawn in its own colour.
  heavy?: boolean
}

export interface ResourceGraph {
  cards: GraphCard[]
  places: Map<string, { x: number; y: number }>
  boxes: GraphBox[]
  edges: GraphEdge[]
}

interface Build {
  cards: GraphCard[]
  places: Map<string, { x: number; y: number }>
  boxes: GraphBox[]
}

export function cardDetail(resource: AssessedResource): string {
  const a = resource.Attributes

  switch (resource.Kind) {
    case "vpc":
    case "subnet": {
      return a.cidr_block ?? resource.TerraformType
    }

    case "instance": {
      return [a.instance_type, a.private_ip].filter(Boolean).join(", ")
    }

    case "ebs_volume": {
      return `${a.size ?? "?"} GiB ${a.type ?? ""}`.trim()
    }

    case "load_balancer": {
      return `${a.type ?? ""} load balancer`.trim()
    }

    case "nat_gateway": {
      return "NAT gateway"
    }

    case "internet_gateway": {
      return "internet gateway"
    }

    default: {
      return resource.TerraformType
    }
  }
}

function resourceCard(resource: AssessedResource, detail?: string): GraphCard {
  return {
    id: resource.AwsId,
    resource,
    label: displayName(resource),
    detail: detail ?? cardDetail(resource),
  }
}

// The width of `count` cards side by side.
function span(count: number): number {
  return count * CARD_WIDTH + Math.max(0, count - 1) * GAP_X
}

interface Cell {
  card: GraphCard
  // Cards stacked under the first, such as a server's volumes.
  below: GraphCard[]
}

function cellHeight(cell: Cell): number {
  return CARD_HEIGHT + cell.below.length * (CARD_HEIGHT + GAP_Y)
}

// Cells in rows of `columns`; returns the grid's size and puts each card.
function placeGrid(
  build: Build,
  cells: Cell[],
  columns: number,
  x: number,
  y: number,
) {
  let top = y

  for (let start = 0; start < cells.length; start += columns) {
    const row = cells.slice(start, start + columns)

    for (const [index, cell] of row.entries()) {
      for (const [step, card] of [cell.card, ...cell.below].entries()) {
        build.cards.push(card)
        build.places.set(card.id, {
          x: x + index * (CARD_WIDTH + GAP_X),
          y: top + step * (CARD_HEIGHT + GAP_Y),
        })
      }
    }

    top += Math.max(...row.map((cell) => cellHeight(cell))) + GAP_Y
  }

  return {
    width: span(Math.min(columns, cells.length)),
    height: Math.max(0, top - GAP_Y - y),
  }
}

function memberCell(member: MapMember): Cell {
  return {
    card: resourceCard(member.resource),
    below: member.volumes.map((v) => resourceCard(v.resource)),
  }
}

function subnetBox(
  build: Build,
  subnet: MapSubnet,
  x: number,
  y: number,
  compact: boolean,
) {
  const columns = compact ? 1 : Math.min(2, Math.max(1, subnet.members.length))
  const cells = subnet.members.map((m) => memberCell(m))
  const inner = x + PAD
  const head = y + HEAD

  build.cards.push(resourceCard(subnet.subnet))
  build.places.set(subnet.subnet.AwsId, { x: inner, y: head })

  const grid = placeGrid(
    build,
    cells,
    columns,
    inner,
    head + CARD_HEIGHT + GAP_Y,
  )

  const width = 2 * PAD + span(Math.max(1, Math.min(columns, cells.length)))
  const rows = cells.length === 0 ? 0 : GAP_Y + grid.height
  const height = HEAD + CARD_HEIGHT + rows + PAD

  build.boxes.push({
    id: `box:${subnet.subnet.AwsId}`,
    label: subnet.subnet.AvailabilityZone ?? "regional",
    x,
    y,
    width,
    height,
  })

  return { width, height }
}

// Subnets with a route to an internet gateway come first, as the way in.
function subnetsOf(group: MapVpc, links: ResourceLink[]): MapSubnet[] {
  const gateways = new Set(group.gateways.map((g) => g.AwsId))

  const isPublic = (s: MapSubnet) =>
    s.routeTable !== undefined &&
    links.some(
      (l) =>
        l.Type === "routes" &&
        l.From === s.routeTable?.AwsId &&
        gateways.has(l.To),
    )

  return group.zones
    .flatMap((z) => z.subnets)
    .toSorted((a, b) => Number(isPublic(b)) - Number(isPublic(a)))
}

function vpcBox(
  build: Build,
  group: MapVpc,
  links: ResourceLink[],
  y: number,
  compact: boolean,
): number {
  const top: GraphCard[] = [
    resourceCard(group.vpc),
    ...group.gateways.map((g) => resourceCard(g)),
  ]

  if (group.securityGroups.length > 0) {
    top.push({
      id: `note:${group.vpc.AwsId}:security-groups`,
      label: `${group.securityGroups.length} security groups`,
      detail: group.securityGroups.map((sg) => displayName(sg)).join(", "),
    })
  }

  const inner = PAD
  const head = y + HEAD
  const topCols = compact ? 1 : top.length

  const topGrid = placeGrid(
    build,
    top.map((card) => ({ card, below: [] })),
    topCols,
    inner + PAD,
    head,
  )

  const subnets = subnetsOf(group, links)
  const below = head + topGrid.height + GAP_Y
  let across = inner
  let down = below
  let width = PAD + topGrid.width
  let bottom = below

  for (const subnet of subnets) {
    const size = subnetBox(
      build,
      subnet,
      compact ? inner : across,
      down,
      compact,
    )

    if (compact) {
      down += size.height + GAP_Y
      width = Math.max(width, size.width)
    } else {
      across += size.width + GAP_X
    }

    bottom = Math.max(bottom, down + (compact ? 0 : size.height))
  }

  if (compact) {
    bottom = down - GAP_Y
  } else {
    width = Math.max(width, across - GAP_X - inner)
  }

  const height = bottom - y + PAD

  build.boxes.push({
    id: `box:${group.vpc.AwsId}`,
    label: "VPC",
    x: 0,
    y,
    width: width + 2 * PAD,
    height,
  })

  return y + height
}

type AddEdge = (a: string, b: string, label?: string, heavy?: boolean) => void

function memberEdges(member: MapMember, links: ResourceLink[], add: AddEdge) {
  const id = member.resource.AwsId

  for (const volume of member.volumes) {
    add(id, volume.resource.AwsId, volume.device.replace(/ \(root\)$/u, ""))
  }

  for (const target of member.targetIds) {
    add(id, target)
  }

  if (member.resource.Kind === "nat_gateway") {
    for (const l of links) {
      if (l.Type === "uses" && l.From === id) {
        add(id, l.To)
      }
    }
  }
}

function subnetEdges(
  subnet: MapSubnet,
  links: ResourceLink[],
  gateways: Set<string>,
  add: AddEdge,
) {
  const table = subnet.routeTable?.AwsId

  for (const l of links) {
    if (l.Type === "routes" && l.From === table) {
      add(subnet.subnet.AwsId, l.To, l.Detail, gateways.has(l.To))
    }
  }
}

// An instance profile's role, and what a role may read: the IAM chain.
function accessEdges(
  model: ResourceMapModel,
  links: ResourceLink[],
  add: AddEdge,
) {
  const kinds = new Map(model.regional.map((r) => [r.AwsId, r.Kind]))

  for (const l of links) {
    const ends = `${kinds.get(l.From)}>${kinds.get(l.To)}`

    if (
      (l.Type === "role" && ends === "instance_profile>iam_role") ||
      (l.Type === "attached" && ends === "iam_role>iam_policy") ||
      (l.Type === "grants-access" && ends.endsWith(">s3_bucket"))
    ) {
      add(l.From, l.To)
    }
  }
}

function edgesOf(
  model: ResourceMapModel,
  links: ResourceLink[],
  placed: Set<string>,
): GraphEdge[] {
  const edges: GraphEdge[] = []
  const seen = new Set<string>()

  const add: AddEdge = (a, b, label, heavy) => {
    const id = `${a}~${b}${label ? `~${label}` : ""}`

    if (placed.has(a) && placed.has(b) && !seen.has(id)) {
      seen.add(id)
      edges.push({ id, a, b, label, heavy })
    }
  }

  for (const group of model.vpcs) {
    const internet = new Set(
      group.gateways
        .filter((g) => g.Kind === "internet_gateway")
        .map((g) => g.AwsId),
    )

    for (const g of group.gateways) {
      add(group.vpc.AwsId, g.AwsId)
    }

    for (const subnet of group.zones.flatMap((z) => z.subnets)) {
      subnetEdges(subnet, links, internet, add)

      for (const member of subnet.members) {
        memberEdges(member, links, add)
      }
    }
  }

  accessEdges(model, links, add)

  return edges
}

// The resources as cards inside the boxes of a VPC and its subnets, with a
// line for each tie the customer reads: volumes, routes, targets, gateways.
// A narrow map stacks everything in one column.
export function buildResourceGraph(
  model: ResourceMapModel,
  links: ResourceLink[],
  compact: boolean,
): ResourceGraph {
  const build: Build = { cards: [], places: new Map(), boxes: [] }
  let y = 0

  for (const group of model.vpcs) {
    y = vpcBox(build, group, links, y, compact) + GAP_BOX
  }

  if (model.regional.length > 0) {
    // Beside the VPCs on a wide map, so the whole fits a panel's shape.
    const left = compact
      ? 0
      : Math.max(0, ...build.boxes.map((b) => b.x + b.width)) + GAP_BOX

    const top = compact ? y : 0
    const head = top + HEAD

    const grid = placeGrid(
      build,
      model.regional.map((r) => ({ card: resourceCard(r), below: [] })),
      1,
      left + PAD,
      head,
    )

    build.boxes.push({
      id: "box:regional",
      label: "Regional",
      x: left,
      y: top,
      width: grid.width + 2 * PAD,
      height: HEAD + grid.height + PAD,
    })
  }

  return {
    ...build,
    edges: edgesOf(model, links, new Set(build.places.keys())),
  }
}
