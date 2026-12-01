import { describe, expect, it } from "vitest"

import { buildResourceGraph, CARD_HEIGHT, CARD_WIDTH } from "./resource-graph"
import { buildResourceMap, displayName } from "./resource-map"
import { SPIKE_FIXTURE } from "./spike-fixture"

const { Resources, Links } = SPIKE_FIXTURE
const model = buildResourceMap(Resources, Links)

const wide = buildResourceGraph(model, Links, false)
const compact = buildResourceGraph(model, Links, true)

const idOf = (name: string) =>
  Resources.find((r) => displayName(r) === name)?.AwsId ?? ""

describe("buildResourceGraph", () => {
  it("draws every placed resource once, plus the security group note", () => {
    // Route tables show as lines and security groups as one note.
    const subnets = model.vpcs.flatMap((v) => v.zones.flatMap((z) => z.subnets))
    const tables = subnets.filter((s) => s.routeTable).length
    const groups = model.vpcs.flatMap((v) => v.securityGroups).length
    const placed = Resources.length - model.hidden - tables - groups

    expect(wide.cards.filter((c) => c.resource)).toHaveLength(placed)
    expect(wide.cards.filter((c) => !c.resource)).toHaveLength(1)
    expect(new Set(wide.cards.map((c) => c.id)).size).toBe(wide.cards.length)
  })

  it("puts the subnet with an internet route first", () => {
    const first = wide.places.get(idOf("spinny-public-a"))
    const second = wide.places.get(idOf("spinny-private-a"))

    expect(first?.x).toBeLessThan(second?.x ?? 0)
  })

  it("ties volumes, routes and load balancer targets with lines", () => {
    const has = (a: string, b: string) =>
      wide.edges.some(
        (e) =>
          (e.a === idOf(a) && e.b === idOf(b)) ||
          (e.b === idOf(a) && e.a === idOf(b)),
      )

    expect(has("spinny-db-1", "spinny-db-data")).toBeTruthy()
    expect(has("spinny-shop-nlb", "spinny-web-2")).toBeTruthy()
    expect(has("spinny-nat", "spinny-nat-eip")).toBeTruthy()
    expect(has("spinny-public-a", "spinny-igw")).toBeTruthy()

    const route = wide.edges.find((e) => e.b === idOf("spinny-igw") && e.label)

    expect(route).toMatchObject({ label: "0.0.0.0/0", heavy: true })
    expect(
      wide.edges.find((e) => e.b === idOf("spinny-nat"))?.heavy,
    ).toBeFalsy()
  })

  it("labels a volume's line with its device", () => {
    const line = wide.edges.find((e) => e.b === idOf("spinny-db-data"))

    expect(line?.label).toBe("/dev/sdf")
  })

  it("keeps cards from overlapping", () => {
    for (const graph of [wide, compact]) {
      const places = [...graph.places.values()]

      for (const [i, a] of places.entries()) {
        for (const b of places.slice(i + 1)) {
          const apart =
            Math.abs(a.x - b.x) >= CARD_WIDTH ||
            Math.abs(a.y - b.y) >= CARD_HEIGHT

          expect(apart).toBeTruthy()
        }
      }
    }
  })

  it("stacks a narrow map in one column", () => {
    const xs = new Set([...compact.places.values()].map((p) => p.x))
    const width = Math.max(...compact.boxes.map((b) => b.x + b.width))

    expect(xs.size).toBeLessThanOrEqual(2)
    expect(width).toBeLessThan(CARD_WIDTH + 120)
  })

  it("encloses each subnet's cards in its box", () => {
    const box = wide.boxes.find(
      (b) => b.id === `box:${idOf("spinny-private-a")}`,
    )

    const card = wide.places.get(idOf("spinny-db-data"))

    expect(box && card).toBeTruthy()
    expect(card?.x).toBeGreaterThan(box?.x ?? 0)
    expect((card?.y ?? 0) + CARD_HEIGHT).toBeLessThan(
      (box?.y ?? 0) + (box?.height ?? 0),
    )
  })
})
