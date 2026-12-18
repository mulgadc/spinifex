import { screen, waitFor, within } from "@testing-library/react"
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
        Unsuccessful: [
          {
            ResourceId: "vpce-svc-2",
            Error: {
              Code: "ExistingVpcEndpointConnections",
              Message: "Service has existing active VPC Endpoint connections!",
            },
          },
        ],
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

import { CLOSED_PANEL } from "@/lib/panel-search"

import { VpcEndpointServicesPage } from "./vpc-endpoint-services-page"

const ROWS = [
  {
    ServiceId: "vpce-svc-1",
    ServiceState: "Available" as const,
    Tags: [{ Key: "Name", Value: "inspection" }],
  },
  { ServiceId: "vpce-svc-2", ServiceState: "Available" as const },
]

describe("VpcEndpointServicesPage", () => {
  it("deletes the selection in one call and keeps each refusal against its service", async () => {
    const user = userEvent.setup()
    renderWithClient(
      <VpcEndpointServicesPage
        onSearchChange={vi.fn()}
        search={CLOSED_PANEL}
        services={ROWS}
      />,
      createTestQueryClient(),
    )

    await user.click(
      screen.getByRole("checkbox", { name: "Select vpce-svc-1" }),
    )
    await user.click(
      screen.getByRole("checkbox", { name: "Select vpce-svc-2" }),
    )
    await user.click(
      within(
        screen.getByRole("toolbar", { name: "Selection actions" }),
      ).getByRole("button", { name: "Delete" }),
    )

    const dialog = screen.getByRole("alertdialog")

    expect(
      within(dialog).getByText("inspection (vpce-svc-1)"),
    ).toBeInTheDocument()

    await user.click(within(dialog).getByRole("button", { name: "Delete 2" }))

    await expect(
      within(dialog).findByText(
        "Service has existing active VPC Endpoint connections!",
      ),
    ).resolves.toBeInTheDocument()
    await waitFor(() => {
      expect(
        within(dialog).getByRole("button", { name: "Retry 1" }),
      ).toBeInTheDocument()
    })
    expect(
      sdk.send.mock.calls
        .filter(
          ([command]) =>
            command.constructor.name ===
            "DeleteVpcEndpointServiceConfigurationsCommand",
        )
        .map(([command]) => command.input),
    ).toStrictEqual([{ ServiceIds: ["vpce-svc-1", "vpce-svc-2"] }])
  })
})
