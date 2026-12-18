import { describe, expect, it } from "vitest"

import {
  loadBalancerName,
  offerableGatewayLoadBalancers,
} from "./vpc-endpoint-services"

describe("loadBalancerName", () => {
  it("reads the name from a Gateway Load Balancer ARN", () => {
    expect(
      loadBalancerName(
        "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:loadbalancer/gwy/inspect/0123456789abcdef",
      ),
    ).toBe("inspect")
  })

  it("returns a value that is not a load balancer ARN unchanged", () => {
    expect(loadBalancerName("not-an-arn")).toBe("not-an-arn")
  })
})

describe("offerableGatewayLoadBalancers", () => {
  it("offers only active load balancers of type gateway", () => {
    const offered = offerableGatewayLoadBalancers([
      {
        LoadBalancerName: "gwy-active",
        Type: "gateway",
        State: { Code: "active" },
      },
      {
        LoadBalancerName: "gwy-provisioning",
        Type: "gateway",
        State: { Code: "provisioning" },
      },
      { LoadBalancerName: "nlb", Type: "network", State: { Code: "active" } },
    ])

    expect(offered.map((lb) => lb.LoadBalancerName)).toStrictEqual([
      "gwy-active",
    ])
  })
})
