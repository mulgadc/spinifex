import type { Node, NodeProps } from "@xyflow/react"
import {
  Box,
  FolderOpen,
  Globe,
  HardDrive,
  IdCard,
  Image,
  Key,
  MapPin,
  Network,
  Router,
  Server,
  Shield,
  Waypoints,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"
import { createContext, use, useEffect, useMemo, useRef, useState } from "react"

import { Handles, rootUnit } from "@/components/topology/network-topology"
import {
  TopologyCanvas,
  type TopologyEdge,
} from "@/components/topology/topology-canvas"
import {
  buildResourceGraph,
  CARD_WIDTH,
  type GraphBox,
  type GraphCard,
} from "@/lib/migration/resource-graph"
import type { ResourceMapModel } from "@/lib/migration/resource-map"
import type { ResourceLink } from "@/lib/migration/types"
import { cn } from "@/lib/utils"

import { ResourceStatusBadge } from "./resource-status"

const ICONS = {
  vpc: Network,
  internet_gateway: Globe,
  nat_gateway: Router,
  load_balancer: Waypoints,
  instance: Server,
  ebs_volume: HardDrive,
  s3_bucket: FolderOpen,
  eip: MapPin,
  key_pair: Key,
  ami: Image,
  iam_role: IdCard,
  iam_policy: Shield,
  instance_profile: IdCard,
  security_group: Shield,
} satisfies Record<string, LucideIcon>

type KnownKind = keyof typeof ICONS

function isKnown(kind: string): kind is KnownKind {
  return kind in ICONS
}

// Below this width the map stacks in one column, so a card stays readable.
const COMPACT_BELOW = 640

// The flow fits its view once, so a panel that changes width by this much
// remounts it to fit again.
const FIT_STEP = 40

interface MapProps {
  model: ResourceMapModel
  links: ResourceLink[]
  // The map draws card by card, and each card gets its badge once the
  // compatibility check has reached it.
  isShown: (id: string) => boolean
  isChecked: (id: string) => boolean
  selected?: string
  onSelect: (id: string) => void
}

type MapState = Pick<MapProps, "isShown" | "isChecked" | "selected">

// Reveal and selection live in context, not in node data: a new nodes array
// makes React Flow measure every card again.
const MapStateContext = createContext<MapState>({
  isShown: () => true,
  isChecked: () => true,
})

interface CardData extends Record<string, unknown> {
  card: GraphCard
}

type CardNode = Node<CardData, "card">

interface BoxData extends Record<string, unknown> {
  box: GraphBox
}

type BoxNode = Node<BoxData, "box">

function Card({ data }: NodeProps<CardNode>) {
  const { card } = data
  const { isShown, isChecked, selected } = use(MapStateContext)
  const { resource } = card
  const Icon = resource && isKnown(resource.Kind) ? ICONS[resource.Kind] : Box
  const checked = resource !== undefined && isChecked(card.id)
  const differs = checked && resource.Status !== "supported"

  return (
    <div
      className={cn(
        "flex h-22 w-55 flex-col gap-0.5 overflow-hidden rounded-lg border bg-card p-2.5 text-card-foreground transition-opacity duration-300",
        resource
          ? "cursor-pointer hover:border-ring"
          : "border-dashed bg-muted",
        differs &&
          resource.Status === "supported-with-differences" &&
          "border-caution-border",
        differs &&
          resource.Status === "not-supported" &&
          "border-danger-border bg-danger-subtle",
        selected === card.id && "ring-2 ring-ring/40",
        !isShown(card.id) && "opacity-0",
      )}
      data-map-node={card.id}
      data-testid={`card-${card.id}`}
    >
      <Handles direction="down" />
      <span className="flex items-center gap-2">
        <Icon aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        <span className="truncate font-mono text-xs font-medium">
          {card.label}
        </span>
      </span>
      <span
        className="truncate font-mono text-2xs text-muted-foreground"
        title={card.detail}
      >
        {card.detail}
      </span>
      {checked && (
        <span className="mt-auto">
          <ResourceStatusBadge status={resource.Status} />
        </span>
      )}
    </div>
  )
}

function BoxLabel({ data }: NodeProps<BoxNode>) {
  return (
    <div
      className="size-full rounded-lg border border-dashed border-muted-foreground/40 bg-muted/40 px-3 py-1"
      data-testid={data.box.id}
    >
      <span className="text-2xs font-medium text-muted-foreground">
        {data.box.label}
      </span>
    </div>
  )
}

const NODE_TYPES = { card: Card, box: BoxLabel }

function Legend() {
  return (
    <ul
      aria-label="Map legend"
      className="flex flex-wrap gap-x-4 gap-y-2 text-2xs text-muted-foreground"
    >
      <li className="flex items-center gap-1.5">
        <ResourceStatusBadge status="supported" />
      </li>
      <li className="flex items-center gap-1.5">
        <ResourceStatusBadge status="supported-with-differences" />
      </li>
      <li className="flex items-center gap-1.5">
        <ResourceStatusBadge status="not-supported" />
      </li>
      <li className="flex items-center gap-1.5">
        <svg aria-hidden className="h-2 w-6" viewBox="0 0 24 8">
          <path
            className="fill-none stroke-warning stroke-2"
            d="M 0 4 L 24 4"
          />
        </svg>
        Route to the internet
      </li>
    </ul>
  )
}

// A narrow panel stacks the map in one column.
function useCompact() {
  const ref = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(0)

  useEffect(() => {
    const observer = new ResizeObserver(([entry]) => {
      setWidth(Math.round((entry?.contentRect.width ?? 0) / FIT_STEP))
    })

    if (ref.current) {
      observer.observe(ref.current)
    }

    return () => {
      observer.disconnect()
    }
  }, [])

  const px = width * FIT_STEP

  return { ref, compact: px > 0 && px < COMPACT_BELOW, width }
}

// The account drawn as a topology: a VPC holds its subnets, each subnet holds
// what runs in it, and lines tie volumes, routes and targets. Regional
// resources stand in a box below. Pan, zoom and fit as on the network map.
export function ResourceMap({
  model,
  links,
  isShown,
  isChecked,
  selected,
  onSelect,
}: MapProps) {
  const { ref, compact, width } = useCompact()

  const graph = useMemo(
    () => buildResourceGraph(model, links, compact),
    [model, links, compact],
  )

  const unit = rootUnit()

  const nodes = useMemo(() => {
    const boxes = graph.boxes.map((box): BoxNode => ({
      id: box.id,
      type: "box",
      position: { x: box.x * unit, y: box.y * unit },
      width: box.width * unit,
      height: box.height * unit,
      data: { box },
      className: "pointer-events-none",
      draggable: false,
      selectable: false,
      connectable: false,
      zIndex: -1,
    }))

    const cards = graph.cards.map((card): CardNode => {
      const place = graph.places.get(card.id) ?? { x: 0, y: 0 }

      return {
        id: card.id,
        type: "card",
        position: { x: place.x * unit, y: place.y * unit },
        data: { card },
        draggable: true,
        connectable: false,
      }
    })

    return [...boxes, ...cards]
  }, [graph, unit])

  const edges = useMemo(() => {
    const at = (id: string) => graph.places.get(id) ?? { x: 0, y: 0 }

    return graph.edges
      .filter((edge) => isShown(edge.a) && isShown(edge.b))
      .map((edge): TopologyEdge => {
        const [from, to] = [at(edge.a), at(edge.b)]
        const across = Math.abs(from.x - to.x) > CARD_WIDTH / 2
        // Across columns a line leaves the near side, otherwise bottom to top.
        const flip = across ? from.x > to.x : from.y > to.y

        return {
          id: edge.id,
          type: "line",
          source: flip ? edge.b : edge.a,
          target: flip ? edge.a : edge.b,
          sourceHandle: across ? "side" : undefined,
          targetHandle: across ? "side" : undefined,
          data: { label: edge.label, heavy: edge.heavy },
        }
      })
  }, [graph, isShown])

  const ends = useMemo(
    () => edges.map(({ id, source, target }) => ({ id, source, target })),
    [edges],
  )

  const state = useMemo(
    () => ({ isShown, isChecked, selected }),
    [isShown, isChecked, selected],
  )

  return (
    <div className="flex flex-col gap-3" data-testid="resource-map">
      {/* The page's header and the card's title take about 16rem. */}
      <div
        className="h-[calc(100dvh-16rem)] min-h-96 overflow-hidden rounded-lg border"
        ref={ref}
      >
        <MapStateContext value={state}>
          <TopologyCanvas
            edges={edges}
            fitNodes={
              compact
                ? graph.cards.slice(0, 3).map((card) => card.id)
                : undefined
            }
            layoutKey={`${compact ? "compact" : "wide"}-${width}`}
            links={ends}
            nodeTypes={NODE_TYPES}
            nodes={nodes}
            onNodeClick={(node: CardNode | BoxNode) => {
              if (node.type === "card") {
                onSelect(node.id)
              }
            }}
          />
        </MapStateContext>
      </div>
      <Legend />
      <p className="text-2xs text-muted-foreground">
        Drag to pan and scroll or pinch to zoom. Hover a card to trace its
        lines, or click it for its detail.
        {model.hidden > 0 &&
          ` ${model.hidden} more, such as rules, route tables and listeners, are in the list.`}
      </p>
    </div>
  )
}
