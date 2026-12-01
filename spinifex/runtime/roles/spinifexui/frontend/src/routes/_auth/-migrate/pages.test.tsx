import { screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import type { ReactElement } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

import { ThemeProvider } from "@/components/theme-provider"
import {
  CHECK_MS,
  createMockMigrationClient,
  DISCOVERY_MS,
  type MockMigrationClient,
  sampleConnectionCode,
  STACK_CREATE_MS,
  VERIFY_MS,
} from "@/lib/migration/mock-client"
import { MigrationClientContext } from "@/lib/migration/queries"
import { SPIKE_FIXTURE } from "@/lib/migration/spike-fixture"
import { createTestQueryClient, renderWithClient } from "@/test/render"

import { CONNECT_INSTRUCTIONS, ConnectPage, ROLES_NOTE } from "./connect-page"
import { DiscoverPage } from "./discover-page"
import { ResultPage } from "./result-page"
import { RunPage } from "./run-page"

// Longer than any copy, plan and apply of the fixture.
const WHOLE_RUN_MS = 3_600_000

let clock = 0
let client: MockMigrationClient

function renderPage(page: ReactElement) {
  return renderWithClient(
    <ThemeProvider>
      <MigrationClientContext value={client}>{page}</MigrationClientContext>
    </ThemeProvider>,
    createTestQueryClient(),
  )
}

async function connected(): Promise<string> {
  const { Connection } = await client.CreateConnection({
    Name: "spinny-shop",
    ClientToken: "conn",
  })

  client.stackCreated(Connection.ConnectionId)
  clock += STACK_CREATE_MS + VERIFY_MS

  return Connection.ConnectionId
}

async function assessed(): Promise<string> {
  const connectionId = await connected()

  const { AssessmentId } = await client.StartAssessment({
    ConnectionId: connectionId,
    Regions: ["ap-southeast-2"],
    ClientToken: "asmt",
  })

  clock += DISCOVERY_MS + CHECK_MS

  return AssessmentId
}

describe("migration pages", () => {
  beforeEach(() => {
    sessionStorage.clear()
    clock = 1_000_000
    client = createMockMigrationClient({ now: () => clock })
    vi.spyOn(window, "open").mockReturnValue(null)
  })

  describe("ConnectPage", () => {
    it("downloads the template, opens the AWS console and asks for the code", async () => {
      const user = userEvent.setup()

      const tab: Pick<Window, "close" | "opener"> & {
        location: { href: string }
      } = { location: { href: "" }, opener: {}, close: vi.fn() }

      vi.spyOn(window, "open").mockReturnValue(
        // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: the page uses only these fields
        tab as Window,
      )

      const createUrl = vi
        .spyOn(URL, "createObjectURL")
        .mockReturnValue("blob:template")

      vi.spyOn(URL, "revokeObjectURL").mockImplementation(vi.fn())

      const click = vi
        .spyOn(HTMLAnchorElement.prototype, "click")
        .mockImplementation(vi.fn())

      renderPage(<ConnectPage />)
      await expect(screen.findByText(ROLES_NOTE)).resolves.toBeVisible()
      await user.click(await screen.findByTestId("connect-aws"))

      await expect(
        screen.findByText(CONNECT_INSTRUCTIONS),
      ).resolves.toBeInTheDocument()

      const { Connections } = await client.DescribeConnections({})
      const [pending] = Connections

      if (!pending) {
        throw new Error("Connect made no connection")
      }

      expect(click).toHaveBeenCalledOnce()
      expect(click.mock.contexts[0]).toHaveProperty(
        "download",
        `spinifex-migration-connect-${pending.ConnectionId}.yaml`,
      )
      expect(createUrl).toHaveBeenCalledOnce()
      expect(tab.location.href).toBe(pending.CreateStackUrl)
      expect(tab.opener).toBeNull()
      expect(screen.getByLabelText("Connection code")).toBeInTheDocument()
    })

    it("shows the reason when the code is refused", async () => {
      const user = userEvent.setup()

      await client.CreateConnection({ Name: "spinny-shop", ClientToken: "c" })
      renderPage(<ConnectPage />)

      await user.type(
        await screen.findByLabelText("Connection code"),
        "spxmig1.damaged",
      )
      await user.click(screen.getByRole("button", { name: "Verify code" }))

      await expect(
        screen.findByText("The code was not accepted"),
      ).resolves.toBeInTheDocument()
      expect(screen.getByText(/the connection code is damaged/u)).toBeVisible()
      expect(screen.queryByTestId("connected")).not.toBeInTheDocument()
    })

    it("turns green with the account of the code", async () => {
      const user = userEvent.setup()

      const { Connection } = await client.CreateConnection({
        Name: "spinny-shop",
        ClientToken: "c",
      })

      renderPage(<ConnectPage />)
      await user.type(
        await screen.findByLabelText("Connection code"),
        sampleConnectionCode(Connection.ConnectionId),
      )
      await user.click(screen.getByRole("button", { name: "Verify code" }))

      const card = await screen.findByTestId("connected")

      expect(card).toHaveTextContent(
        `${SPIKE_FIXTURE.Source.AwsAccountId.replaceAll(/(?<group>\d{4})(?=\d)/gu, "$<group>-")}, ${SPIKE_FIXTURE.Source.Region}`,
      )
      expect(screen.getByTestId("live-badge")).toBeInTheDocument()

      const roles = screen.getByTestId("verified-roles")

      expect(roles).toHaveTextContent(/Discovery role verified by AWS/u)
      expect(roles).toHaveTextContent(/Data copy role verified by AWS/u)
      expect(roles).toHaveTextContent(
        `SpinifexMigrationData-${Connection.ConnectionId}`,
      )
      expect(screen.getByText(/Discover reads this account/u)).toBeVisible()
    })

    it("asks to update the stack when the connection has no data-copy role", async () => {
      const id = await connected()
      const { Connections } = await client.DescribeConnections({})
      const [connection] = Connections

      if (!connection) {
        throw new Error("no connection")
      }

      client.adoptConnection({ ...connection, DataRoleArn: undefined })
      renderPage(<ConnectPage />)

      const panel = await screen.findByTestId("data-role-update")

      expect(panel).toHaveTextContent(/no data-copy role yet/u)
      expect(within(panel).getByLabelText("Connection code")).toBeVisible()
      expect(screen.queryByTestId("verified-roles")).not.toBeInTheDocument()
      expect(id).toBe(connection.ConnectionId)
    })
  })

  describe("DiscoverPage", () => {
    it("shows the map with a badge on each resource and the verdict", async () => {
      await assessed()
      renderPage(<DiscoverPage />)

      const verdict = await screen.findByTestId("verdict")

      expect(verdict).toHaveTextContent(
        /\d+ of \d+ resources can be created\. Ready to migrate\./u,
      )

      const map = await screen.findByTestId("resource-map")

      expect(within(map).getAllByText("spinny-vpc").length).toBeGreaterThan(0)
      expect(
        within(map).getAllByText("Supported with differences").length,
      ).toBeGreaterThan(0)
    })
  })

  describe("RunPage", () => {
    it("copies, attaches the data volume and lists what it created", async () => {
      const id = await assessed()

      await client.StartMigration({ AssessmentId: id, ClientToken: "m" })
      clock += WHOLE_RUN_MS
      renderPage(<RunPage />)

      const ebs = await screen.findByTestId("ebs-card")
      const data = SPIKE_FIXTURE.Volumes.find((v) => !v.Root)

      if (!data) {
        throw new Error("the fixture has no data volume")
      }

      expect(
        within(ebs).getByText(
          `Attached to ${data.InstanceName} (${data.Device})`,
        ),
      ).toBeInTheDocument()
      expect(screen.getByTestId("plan-summary")).toHaveTextContent(/to add/u)
      expect(
        screen.getByText(/Matched by Terraform resource address/u),
      ).toBeInTheDocument()
      expect(screen.queryByText(/terraform apply/u)).not.toBeInTheDocument()
    })
  })

  describe("RunPage without a data-copy role", () => {
    it("offers the updated template instead of the raw error", async () => {
      const user = userEvent.setup()

      await assessed()

      const { Connections } = await client.DescribeConnections({})
      const [connection] = Connections

      if (!connection) {
        throw new Error("no connection")
      }

      client.adoptConnection({ ...connection, DataRoleArn: undefined })

      vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:template")
      vi.spyOn(URL, "revokeObjectURL").mockImplementation(vi.fn())

      const click = vi
        .spyOn(HTMLAnchorElement.prototype, "click")
        .mockImplementation(vi.fn())

      renderPage(<RunPage />)

      await expect(
        screen.findByTestId("data-role-update"),
      ).resolves.toBeInTheDocument()
      expect(screen.queryByTestId("start-migration")).not.toBeInTheDocument()
      expect(screen.queryByText(/DataRoleMissing/u)).not.toBeInTheDocument()

      await user.click(
        screen.getByRole("button", { name: /Download updated template/u }),
      )

      await vi.waitFor(() => {
        expect(click).toHaveBeenCalledOnce()
      })
      expect(click.mock.contexts[0]).toHaveProperty(
        "download",
        connection.TemplateFileName,
      )
    })
  })

  describe("ResultPage", () => {
    it("shows the endpoint and the cutover checklist", async () => {
      const id = await assessed()

      await client.StartMigration({ AssessmentId: id, ClientToken: "m" })
      clock += WHOLE_RUN_MS
      renderPage(<ResultPage />)

      await expect(screen.findByTestId("endpoint")).resolves.toBeInTheDocument()

      const checklist = screen.getByTestId("cutover-card")

      expect(
        within(checklist).getByText(/Final data sync/u),
      ).toBeInTheDocument()
      expect(within(checklist).getByText(/Switch DNS/u)).toBeInTheDocument()
      expect(within(checklist).getByText(/Retire AWS/u)).toBeInTheDocument()
    })
  })
})
