import { screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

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
        Return: true,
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

import {
  AllowPrincipalForm,
  buildAllowPrincipalCommands,
} from "./allow-principal-form"
import { ManageLoadBalancersForm } from "./manage-load-balancers-form"
import { ModifyAcceptanceForm } from "./modify-acceptance-form"

const ARN_A =
  "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:loadbalancer/gwy/a/0000000000000001"
const ARN_B =
  "arn:aws:elasticloadbalancing:ap-southeast-2:123456789012:loadbalancer/gwy/b/0000000000000002"

function sent(name: string) {
  return sdk.send.mock.calls
    .filter(([command]) => command.constructor.name === name)
    .map(([command]) => command.input)
}

describe("AllowPrincipalForm", () => {
  it("adds one principal to the service's permissions", async () => {
    sdk.send.mockClear()
    const user = userEvent.setup()
    const onClose = vi.fn()
    renderWithClient(
      <AllowPrincipalForm onClose={onClose} serviceId="vpce-svc-1" />,
      createTestQueryClient(),
    )

    await user.type(
      screen.getByLabelText("Principal ARN"),
      "arn:aws:iam::222222222222:root",
    )
    await user.click(screen.getByRole("button", { name: "Allow principal" }))

    await waitFor(() => {
      expect(onClose).toHaveBeenCalled()
    })
    expect(sent("ModifyVpcEndpointServicePermissionsCommand")).toStrictEqual([
      {
        ServiceId: "vpce-svc-1",
        AddAllowedPrincipals: ["arn:aws:iam::222222222222:root"],
        RemoveAllowedPrincipals: undefined,
      },
    ])
  })

  it("refuses a value that EC2 does not take as a principal", async () => {
    sdk.send.mockClear()
    const user = userEvent.setup()
    renderWithClient(
      <AllowPrincipalForm onClose={vi.fn()} serviceId="vpce-svc-1" />,
      createTestQueryClient(),
    )

    await user.type(screen.getByLabelText("Principal ARN"), "222222222222")
    await user.click(screen.getByRole("button", { name: "Allow principal" }))

    await expect(
      screen.findByText(
        "Enter an ARN, such as arn:aws:iam::123456789012:root, or *",
      ),
    ).resolves.toBeInTheDocument()
    expect(sent("ModifyVpcEndpointServicePermissionsCommand")).toStrictEqual([])
  })

  it("quotes the principal so the shell passes * through", () => {
    expect(partsToText(buildAllowPrincipalCommands("vpce-svc-1", "*"))).toBe(
      `AWS_PROFILE=spinifex aws ec2 modify-vpc-endpoint-service-permissions \\
  --service-id vpce-svc-1 \\
  --add-allowed-principals '*'`,
    )
  })
})

describe("ModifyAcceptanceForm", () => {
  it("turns acceptance off", async () => {
    sdk.send.mockClear()
    const user = userEvent.setup()
    renderWithClient(
      <ModifyAcceptanceForm
        onClose={vi.fn()}
        service={{ ServiceId: "vpce-svc-1", AcceptanceRequired: true }}
      />,
      createTestQueryClient(),
    )

    await user.click(
      screen.getByRole("switch", { name: "Acceptance required" }),
    )
    await user.click(screen.getByRole("button", { name: "Save" }))

    await waitFor(() => {
      expect(
        sent("ModifyVpcEndpointServiceConfigurationCommand"),
      ).toStrictEqual([
        {
          ServiceId: "vpce-svc-1",
          AcceptanceRequired: false,
          AddGatewayLoadBalancerArns: undefined,
          RemoveGatewayLoadBalancerArns: undefined,
        },
      ])
    })
  })
})

describe("ManageLoadBalancersForm", () => {
  it("sends only the load balancers added and removed", async () => {
    sdk.send.mockClear()
    const user = userEvent.setup()
    const queryClient = createTestQueryClient()
    queryClient.setQueryData(elbv2LoadBalancersQueryOptions.queryKey, {
      $metadata: {},
      LoadBalancers: [
        {
          LoadBalancerArn: ARN_A,
          LoadBalancerName: "a",
          Type: "gateway",
          State: { Code: "active" },
        },
        {
          LoadBalancerArn: ARN_B,
          LoadBalancerName: "b",
          Type: "gateway",
          State: { Code: "active" },
        },
      ],
    })
    renderWithClient(
      <ManageLoadBalancersForm
        onClose={vi.fn()}
        service={{ ServiceId: "vpce-svc-1", GatewayLoadBalancerArns: [ARN_A] }}
      />,
      queryClient,
    )

    await user.click(screen.getByRole("switch", { name: "Load balancer b" }))
    await user.click(screen.getByRole("switch", { name: "Load balancer a" }))
    await user.click(
      screen.getByRole("button", { name: "Save load balancers" }),
    )

    await waitFor(() => {
      expect(
        sent("ModifyVpcEndpointServiceConfigurationCommand"),
      ).toStrictEqual([
        {
          ServiceId: "vpce-svc-1",
          AcceptanceRequired: undefined,
          AddGatewayLoadBalancerArns: [ARN_B],
          RemoveGatewayLoadBalancerArns: [ARN_A],
        },
      ])
    })
  })
})
