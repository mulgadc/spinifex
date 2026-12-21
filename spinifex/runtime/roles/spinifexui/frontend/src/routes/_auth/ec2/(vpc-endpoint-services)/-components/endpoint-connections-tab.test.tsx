import { screen, waitFor, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const { sdk, CONNECTIONS } = vi.hoisted(() => {
  const rows = [
    {
      VpcEndpointId: "vpce-1",
      VpcEndpointState: "PendingAcceptance" as const,
      VpcEndpointOwner: "111111111111",
    },
    {
      VpcEndpointId: "vpce-2",
      VpcEndpointState: "Available" as const,
      VpcEndpointOwner: "222222222222",
    },
  ]

  interface SdkCommand {
    readonly constructor: { name: string }
    readonly input: object
  }

  return {
    CONNECTIONS: rows,
    sdk: {
      send: vi.fn<(command: SdkCommand) => Promise<unknown>>(
        async (command) => {
          // A refresh after the change reads the same two connections.
          if (
            command.constructor.name === "DescribeVpcEndpointConnectionsCommand"
          ) {
            return await Promise.resolve({
              VpcEndpointConnections: rows,
            })
          }

          return await Promise.resolve({
            Unsuccessful: [
              {
                ResourceId: "vpce-2",
                Error: {
                  Code: "InvalidStateTransition",
                  Message:
                    "The VPC endpoint connection vpce-2 cannot change to pending from its current state.",
                },
              },
            ],
          })
        },
      ),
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

import { ec2VpcEndpointConnectionsQueryOptions } from "@/queries/ec2"

import { EndpointConnectionsTab } from "./endpoint-connections-tab"

function setup() {
  sdk.send.mockClear()
  const queryClient = createTestQueryClient()
  queryClient.setQueryData(
    ec2VpcEndpointConnectionsQueryOptions("vpce-svc-1").queryKey,
    {
      $metadata: {},
      VpcEndpointConnections: CONNECTIONS,
    },
  )
  renderWithClient(
    <EndpointConnectionsTab serviceId="vpce-svc-1" />,
    queryClient,
  )
}

function sent(name: string) {
  return sdk.send.mock.calls
    .filter(([command]) => command.constructor.name === name)
    .map(([command]) => command.input)
}

describe("EndpointConnectionsTab", () => {
  it("accepts the selection and keeps each refusal against its endpoint", async () => {
    const user = userEvent.setup()
    setup()

    await user.click(screen.getByRole("checkbox", { name: "Select vpce-1" }))
    await user.click(screen.getByRole("checkbox", { name: "Select vpce-2" }))
    await user.click(screen.getByRole("button", { name: "Accept" }))

    const refused = await screen.findByRole("list", {
      name: "Connections not accepted",
    })

    expect(
      within(refused).getByText(
        "The VPC endpoint connection vpce-2 cannot change to pending from its current state.",
      ),
    ).toBeInTheDocument()
    expect(sent("AcceptVpcEndpointConnectionsCommand")).toStrictEqual([
      { ServiceId: "vpce-svc-1", VpcEndpointIds: ["vpce-1", "vpce-2"] },
    ])
    // The accepted endpoint leaves the selection; the refused one stays.
    expect(
      screen.getByRole("checkbox", { name: "Select vpce-1" }),
    ).not.toBeChecked()
    expect(
      screen.getByRole("checkbox", { name: "Select vpce-2" }),
    ).toBeChecked()
  })

  it("rejects the selection after a confirmation", async () => {
    const user = userEvent.setup()
    setup()
    sdk.send.mockResolvedValueOnce({ Unsuccessful: [] })

    await user.click(screen.getByRole("checkbox", { name: "Select vpce-2" }))
    await user.click(screen.getByRole("button", { name: "Reject" }))

    const dialog = screen.getByRole("alertdialog")

    await user.click(within(dialog).getByRole("button", { name: "Reject 1" }))

    await waitFor(() => {
      expect(sent("RejectVpcEndpointConnectionsCommand")).toStrictEqual([
        { ServiceId: "vpce-svc-1", VpcEndpointIds: ["vpce-2"] },
      ])
    })
  })
})
