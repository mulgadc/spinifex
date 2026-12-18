import { screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const { sdk } = vi.hoisted(() => {
  interface SdkCommand {
    readonly constructor: { name: string }
    readonly input: object
  }

  return {
    sdk: {
      send: vi.fn<(command: SdkCommand) => Promise<unknown>>(async () => ({
        ServiceConfiguration: { ServiceId: "vpce-svc-new" },
      })),
    },
  }
})

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(sdk.send)
})

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

import { elbv2LoadBalancersQueryOptions } from "@/queries/elbv2"

import { CreateVpcEndpointServicePage } from "./create-vpc-endpoint-service-page"

const GWY =
  "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:loadbalancer/gwy/inspect/0123456789abcdef"

function setup() {
  sdk.send.mockClear()
  const onClose = vi.fn()
  const queryClient = createTestQueryClient()
  queryClient.setQueryData(elbv2LoadBalancersQueryOptions.queryKey, {
    $metadata: {},
    LoadBalancers: [
      {
        LoadBalancerArn: GWY,
        LoadBalancerName: "inspect",
        Type: "gateway",
        State: { Code: "active" },
      },
      {
        LoadBalancerArn: "arn:nlb",
        LoadBalancerName: "web",
        Type: "network",
        State: { Code: "active" },
      },
    ],
  })
  renderWithClient(
    <CreateVpcEndpointServicePage onClose={onClose} />,
    queryClient,
  )

  return onClose
}

function created() {
  return sdk.send.mock.calls
    .filter(
      ([command]) =>
        command.constructor.name ===
        "CreateVpcEndpointServiceConfigurationCommand",
    )
    .map(([command]) => command.input)
}

describe("CreateVpcEndpointServicePage", () => {
  it("offers only Gateway Load Balancers", () => {
    setup()

    expect(
      screen.getByRole("switch", { name: "Load balancer inspect" }),
    ).toBeInTheDocument()
    expect(
      screen.queryByRole("switch", { name: "Load balancer web" }),
    ).not.toBeInTheDocument()
  })

  it("creates a service for the chosen load balancer with acceptance required", async () => {
    const user = userEvent.setup()
    const onClose = setup()

    await user.type(screen.getByLabelText("Name (optional)"), "inspection")
    await user.click(
      screen.getByRole("switch", { name: "Load balancer inspect" }),
    )
    await user.click(
      screen.getByRole("button", { name: "Create endpoint service" }),
    )

    await waitFor(() => {
      expect(onClose).toHaveBeenCalledWith("vpce-svc-new")
    })
    expect(created()).toStrictEqual([
      {
        ClientToken: expect.any(String),
        GatewayLoadBalancerArns: [GWY],
        AcceptanceRequired: true,
        TagSpecifications: [
          {
            ResourceType: "vpc-endpoint-service",
            Tags: [{ Key: "Name", Value: "inspection" }],
          },
        ],
      },
    ])
  })

  it("sends AcceptanceRequired false when the switch is off", async () => {
    const user = userEvent.setup()
    setup()

    await user.click(
      screen.getByRole("switch", { name: "Load balancer inspect" }),
    )
    await user.click(
      screen.getByRole("switch", { name: "Acceptance required" }),
    )
    await user.click(
      screen.getByRole("button", { name: "Create endpoint service" }),
    )

    await waitFor(() => {
      expect(created()).toHaveLength(1)
    })
    expect(created()[0]).toMatchObject({ AcceptanceRequired: false })
  })

  it("sends nothing until a load balancer is chosen", async () => {
    const user = userEvent.setup()
    setup()

    await user.click(
      screen.getByRole("button", { name: "Create endpoint service" }),
    )

    await expect(
      screen.findByText("Choose at least one load balancer"),
    ).resolves.toBeInTheDocument()
    expect(created()).toStrictEqual([])
  })
})
