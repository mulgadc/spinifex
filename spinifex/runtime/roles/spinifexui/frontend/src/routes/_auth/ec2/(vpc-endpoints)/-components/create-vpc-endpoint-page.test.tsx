import type { ServiceDetail } from "@aws-sdk/client-ec2"
import { screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { afterEach, describe, expect, it, vi } from "vitest"

import { partsToText } from "@/components/cli-command-panel"
import { createTestQueryClient, renderWithClient } from "@/test/render"

const { sdk } = vi.hoisted(() => {
  interface SdkCommand {
    readonly constructor: { name: string }
    readonly input: object
  }

  return {
    sdk: {
      send: vi.fn<(command: SdkCommand) => Promise<unknown>>(async () => ({
        VpcEndpoint: { VpcEndpointId: "vpce-new" },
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

import {
  ec2GatewayEndpointServicesQueryOptions,
  ec2RouteTablesQueryOptions,
  ec2VpcsQueryOptions,
} from "@/queries/ec2"

import {
  buildCreateGwlbEndpointCommands,
  CreateVpcEndpointPage,
} from "./create-vpc-endpoint-page"

const S3 = "com.amazonaws.ap-southeast-2.s3"

function setup(services: ServiceDetail[]) {
  sdk.send.mockClear()
  const onClose = vi.fn()
  const queryClient = createTestQueryClient()
  queryClient.setQueryData(ec2VpcsQueryOptions.queryKey, {
    $metadata: {},
    Vpcs: [
      { VpcId: "vpc-a", CidrBlock: "10.0.0.0/16" },
      { VpcId: "vpc-b", CidrBlock: "10.1.0.0/16" },
    ],
  })
  queryClient.setQueryData(ec2GatewayEndpointServicesQueryOptions.queryKey, {
    $metadata: {},
    ServiceDetails: services,
  })
  queryClient.setQueryData(ec2RouteTablesQueryOptions.queryKey, {
    $metadata: {},
    RouteTables: [
      {
        RouteTableId: "rtb-a1",
        VpcId: "vpc-a",
        Associations: [{ Main: true }],
      },
      { RouteTableId: "rtb-a2", VpcId: "vpc-a" },
      { RouteTableId: "rtb-b1", VpcId: "vpc-b" },
    ],
  })
  renderWithClient(<CreateVpcEndpointPage onClose={onClose} />, queryClient)

  return onClose
}

function created() {
  return sdk.send.mock.calls
    .filter(
      ([command]) => command.constructor.name === "CreateVpcEndpointCommand",
    )
    .map(([command]) => command.input)
}

async function pickVpc(option: string) {
  const user = userEvent.setup()

  await user.click(screen.getByRole("combobox", { name: "VPC" }))
  await user.click(await screen.findByRole("option", { name: option }))
}

async function verify(name: string) {
  const user = userEvent.setup()

  await user.type(screen.getByRole("textbox", { name: "Service name" }), name)
  await user.click(screen.getByRole("button", { name: "Verify service" }))
}

const OFFERED = [{ ServiceName: S3, VpcEndpointPolicySupported: true }]

describe("CreateVpcEndpointPage", () => {
  it("creates an S3 gateway endpoint on the chosen VPC's route tables", async () => {
    const user = userEvent.setup()
    const onClose = setup(OFFERED)

    await pickVpc("vpc-a (10.0.0.0/16)")

    expect(
      screen.queryByRole("switch", { name: "Route table rtb-b1" }),
    ).not.toBeInTheDocument()

    await user.click(screen.getByRole("switch", { name: "Route table rtb-a2" }))
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))

    await waitFor(() => {
      expect(onClose).toHaveBeenCalledWith("vpce-new")
    })
    expect(created()).toStrictEqual([
      {
        ClientToken: expect.any(String),
        VpcEndpointType: "Gateway",
        VpcId: "vpc-a",
        ServiceName: S3,
        RouteTableIds: ["rtb-a2"],
        SubnetIds: undefined,
        PolicyDocument: undefined,
        TagSpecifications: undefined,
      },
    ])
  })

  it("clears the chosen route tables when the VPC changes", async () => {
    const user = userEvent.setup()
    setup(OFFERED)

    await pickVpc("vpc-a (10.0.0.0/16)")
    await user.click(screen.getByRole("switch", { name: "Route table rtb-a1" }))
    await pickVpc("vpc-b (10.1.0.0/16)")

    expect(
      screen.getByRole("switch", { name: "Route table rtb-b1" }),
    ).not.toBeChecked()

    await user.click(screen.getByRole("button", { name: "Create endpoint" }))

    await waitFor(() => {
      expect(created()).toHaveLength(1)
    })
    expect(created()[0]).toMatchObject({
      VpcId: "vpc-b",
      RouteTableIds: undefined,
    })
  })

  it("sends a custom policy, and refuses one that is not JSON", async () => {
    const user = userEvent.setup()
    const onClose = setup(OFFERED)

    await pickVpc("vpc-a (10.0.0.0/16)")
    await user.click(screen.getByRole("radio", { name: "Custom" }))

    const editor = screen.getByRole("textbox", { name: "Policy document" })

    await user.clear(editor)
    await user.click(editor)
    await user.paste("{")
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))

    await expect(
      screen.findByText("Policy must be valid JSON"),
    ).resolves.toBeInTheDocument()
    expect(created()).toStrictEqual([])

    const policy =
      '{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*"}]}'

    await user.clear(editor)
    await user.click(editor)
    await user.paste(policy)
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))

    await waitFor(() => {
      expect(onClose).toHaveBeenCalledWith("vpce-new")
    })
    // Sent as one line, whatever the editor's layout.
    expect(created()).toStrictEqual([
      expect.objectContaining({ PolicyDocument: policy }),
    ])
  })

  it("offers no policy choice where the service does not take one", async () => {
    setup([{ ServiceName: S3, VpcEndpointPolicySupported: false }])

    expect(
      screen.queryByRole("radio", { name: "Custom" }),
    ).not.toBeInTheDocument()
  })

  it("says no gateway service is offered and cannot be sent", async () => {
    const user = userEvent.setup()
    setup([])

    // Without a gateway service the form opens on the other type.
    expect(
      screen.getByRole("radio", {
        name: "Endpoint services that use NLBs and GWLBs",
      }),
    ).toBeChecked()
    await user.click(screen.getByRole("radio", { name: "AWS services" }))

    expect(
      screen.getByText(
        "This formation does not offer a gateway endpoint service yet.",
      ),
    ).toBeInTheDocument()
    expect(
      screen.getByRole("button", { name: "Create endpoint" }),
    ).toBeDisabled()
  })

  it("retries the same request with its token, and a changed one with a new token", async () => {
    const user = userEvent.setup()
    setup(OFFERED)
    sdk.send.mockRejectedValueOnce(new Error("socket hang up"))

    await pickVpc("vpc-a (10.0.0.0/16)")
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))
    await expect(
      screen.findByText(/socket hang up/),
    ).resolves.toBeInTheDocument()

    sdk.send.mockRejectedValueOnce(new Error("socket hang up"))
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))
    await waitFor(() => {
      expect(created()).toHaveLength(2)
    })

    await pickVpc("vpc-b (10.1.0.0/16)")
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))
    await waitFor(() => {
      expect(created()).toHaveLength(3)
    })

    const tokens = created().map((input) =>
      String(new Map(Object.entries(input)).get("ClientToken")),
    )

    expect(tokens[1]).toBe(tokens[0])
    expect(tokens[2]).not.toBe(tokens[0])
  })

  it("keeps the form and its policy when the service refuses a custom policy", async () => {
    const user = userEvent.setup()
    const onClose = setup(OFFERED)
    sdk.send.mockRejectedValueOnce(
      new Error("Custom VPC endpoint policies cannot be set at the moment."),
    )

    await pickVpc("vpc-a (10.0.0.0/16)")
    await user.click(screen.getByRole("radio", { name: "Custom" }))

    const editor = screen.getByRole("textbox", { name: "Policy document" })

    const policy =
      '{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*"}]}'

    await user.clear(editor)
    await user.click(editor)
    await user.paste(policy)
    await user.click(screen.getByRole("button", { name: "Create endpoint" }))

    await expect(
      screen.findByText(/cannot be set at the moment/),
    ).resolves.toBeInTheDocument()
    expect(onClose).not.toHaveBeenCalled()
    expect(JSON.parse(editor.textContent ?? "")).toStrictEqual(
      JSON.parse(policy),
    )
  })

  describe("Gateway Load Balancer endpoint", () => {
    const GWLB = "com.amazonaws.vpce.ap-southeast-2.vpce-svc-0123456789abcdef0"

    afterEach(() => {
      sdk.send.mockImplementation(async () => ({
        VpcEndpoint: { VpcEndpointId: "vpce-new" },
      }))
    })

    // The subnets are read when the form opens, so the answers come first.
    function setupGwlb() {
      sdk.send.mockImplementation(async (command) => {
        if (command.constructor.name === "DescribeVpcEndpointServicesCommand") {
          return {
            ServiceDetails: [
              {
                ServiceName: GWLB,
                ServiceType: [{ ServiceType: "GatewayLoadBalancer" }],
                AvailabilityZones: ["ap-southeast-2a"],
                AcceptanceRequired: true,
                Owner: "000000000001",
              },
            ],
          }
        }

        if (command.constructor.name === "DescribeSubnetsCommand") {
          return {
            Subnets: [
              {
                SubnetId: "subnet-a1",
                VpcId: "vpc-a",
                AvailabilityZone: "ap-southeast-2a",
                CidrBlock: "10.0.1.0/24",
              },
              {
                SubnetId: "subnet-a2",
                VpcId: "vpc-a",
                AvailabilityZone: "ap-southeast-2b",
                CidrBlock: "10.0.2.0/24",
              },
              {
                SubnetId: "subnet-b1",
                VpcId: "vpc-b",
                AvailabilityZone: "ap-southeast-2a",
                CidrBlock: "10.1.1.0/24",
              },
            ],
          }
        }

        return { VpcEndpoint: { VpcEndpointId: "vpce-gwlb" } }
      })

      return setup([])
    }

    it("creates the endpoint in one subnet of a zone the service supports", async () => {
      const user = userEvent.setup()
      const onClose = setupGwlb()

      expect(
        screen.getByRole("button", { name: "Create endpoint" }),
      ).toBeDisabled()

      await verify(GWLB)
      await expect(
        screen.findByText("Service name verified."),
      ).resolves.toBeInTheDocument()
      expect(
        sdk.send.mock.calls
          .filter(
            ([command]) =>
              command.constructor.name === "DescribeVpcEndpointServicesCommand",
          )
          .map(([command]) => command.input),
      ).toStrictEqual([{ ServiceNames: [GWLB] }])

      await pickVpc("vpc-a (10.0.0.0/16)")
      await user.click(screen.getByRole("combobox", { name: "Subnet" }))

      // Only vpc-a's subnet in the service's zone can hold the endpoint.
      expect(
        screen.queryByRole("option", { name: /subnet-a2/ }),
      ).not.toBeInTheDocument()
      expect(
        screen.queryByRole("option", { name: /subnet-b1/ }),
      ).not.toBeInTheDocument()
      await user.click(await screen.findByRole("option", { name: /subnet-a1/ }))
      await user.click(screen.getByRole("button", { name: "Create endpoint" }))

      await waitFor(() => {
        expect(onClose).toHaveBeenCalledWith("vpce-gwlb")
      })
      expect(created()).toStrictEqual([
        {
          ClientToken: expect.any(String),
          VpcEndpointType: "GatewayLoadBalancer",
          VpcId: "vpc-a",
          ServiceName: GWLB,
          RouteTableIds: undefined,
          SubnetIds: ["subnet-a1"],
          PolicyDocument: undefined,
          TagSpecifications: undefined,
        },
      ])
    })

    it("shows the refusal for an unknown service and cannot be sent", async () => {
      setupGwlb()
      sdk.send.mockImplementation(async (command) => {
        if (command.constructor.name === "DescribeVpcEndpointServicesCommand") {
          throw new Error(
            "The Vpc Endpoint Service 'com.amazonaws.vpce.ap-southeast-2.vpce-svc-0ffffffffffffffff' does not exist",
          )
        }

        return {}
      })

      await verify(
        "com.amazonaws.vpce.ap-southeast-2.vpce-svc-0ffffffffffffffff",
      )

      await expect(
        screen.findByText(/does not exist/),
      ).resolves.toBeInTheDocument()
      expect(
        screen.getByRole("button", { name: "Create endpoint" }),
      ).toBeDisabled()
    })

    it("asks to verify again after the name changes", async () => {
      const user = userEvent.setup()
      setupGwlb()

      await verify(GWLB)
      await expect(
        screen.findByText("Service name verified."),
      ).resolves.toBeInTheDocument()

      await user.type(
        screen.getByRole("textbox", { name: "Service name" }),
        "1",
      )

      expect(
        screen.queryByText("Service name verified."),
      ).not.toBeInTheDocument()
      expect(
        screen.getByText("Verify the service to choose a subnet."),
      ).toBeInTheDocument()
      expect(
        screen.getByRole("button", { name: "Create endpoint" }),
      ).toBeDisabled()
    })
  })

  it("quotes the service name in the copied GWLB command", () => {
    const text = partsToText(
      buildCreateGwlbEndpointCommands({
        vpcId: "vpc-1",
        serviceName: "com.amazonaws.vpce.x;y",
        subnetId: "subnet-1",
      }),
    )

    expect(text).toContain("--service-name 'com.amazonaws.vpce.x;y'")
  })
})
