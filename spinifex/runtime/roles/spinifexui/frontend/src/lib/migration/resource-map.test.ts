import { describe, expect, it } from "vitest"

import { buildResourceMap, displayName, linksOf } from "./resource-map"
import { SAMPLE_FIXTURE } from "./sample-fixture.test-utils"

const { Resources, Links } = SAMPLE_FIXTURE
const model = buildResourceMap(Resources, Links)

const members = model.vpcs.flatMap((v) =>
  v.zones.flatMap((z) => z.subnets.flatMap((s) => s.members)),
)

describe("buildResourceMap", () => {
  it("places every instance in one subnet", () => {
    const instances = Resources.filter((r) => r.Kind === "instance")
    const placed = members.map((m) => m.resource.AwsId)

    expect(placed).toStrictEqual(
      expect.arrayContaining(instances.map((i) => i.AwsId)),
    )
    expect(new Set(placed).size).toBe(placed.length)
  })

  it("attaches each volume to its instance by device", () => {
    const db = members.find((m) => displayName(m.resource) === "shop-db-1")

    expect(db?.volumes.map((v) => v.device)).toStrictEqual([
      "/dev/sda1 (root)",
      "/dev/sdf",
    ])
  })

  it("names the instances a load balancer reaches", () => {
    const nlb = members.find((m) => m.resource.Kind === "load_balancer")

    expect(nlb?.targets.length).toBeGreaterThan(0)
  })

  it("counts each resource once, on the map or as hidden", () => {
    const vpcParts = model.vpcs.flatMap((v) => [
      v.vpc,
      ...v.gateways,
      ...v.securityGroups,
      ...v.zones.flatMap((z) =>
        z.subnets.flatMap((s) => [
          s.subnet,
          ...(s.routeTable ? [s.routeTable] : []),
          ...s.members.flatMap((m) => [
            m.resource,
            ...m.volumes.map((volume) => volume.resource),
          ]),
        ]),
      ),
    ])

    expect(vpcParts.length + model.regional.length + model.hidden).toBe(
      Resources.length,
    )
  })
})

describe("linksOf", () => {
  it("reads each link from the side of the given resource", () => {
    const [link] = Links

    if (!link) {
      throw new Error("the fixture has no links")
    }

    expect(linksOf(link.From, Resources, Links)).toContainEqual(
      expect.objectContaining({ direction: "to", type: link.Type }),
    )
    expect(linksOf(link.To, Resources, Links)).toContainEqual(
      expect.objectContaining({ direction: "from", type: link.Type }),
    )
  })
})
