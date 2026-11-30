import { screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import type { ReactElement } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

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

import { ConnectPage } from "./connect-page"
import { DiscoverPage } from "./discover-page"
import { ResultPage } from "./result-page"
import { RunPage } from "./run-page"

// Longer than any copy, plan and apply of the fixture.
const WHOLE_RUN_MS = 3_600_000

let clock = 0
let client: MockMigrationClient

function renderPage(page: ReactElement) {
  return renderWithClient(
    <MigrationClientContext value={client}>{page}</MigrationClientContext>,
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
    it("waits for the stack with no code to paste, then shows the account", async () => {
      const user = userEvent.setup()
      const view = renderPage(<ConnectPage />)

      await user.click(await screen.findByTestId("connect-aws"))

      await expect(
        screen.findByText(/Waiting for the stack/u),
      ).resolves.toBeInTheDocument()
      expect(screen.queryByLabelText("Connection code")).not.toBeInTheDocument()
      expect(screen.queryByLabelText(/account id/iu)).not.toBeInTheDocument()

      view.unmount()

      const { Connections } = await client.DescribeConnections({})
      const [pending] = Connections

      if (!pending) {
        throw new Error("Connect made no connection")
      }

      client.stackCreated(pending.ConnectionId)
      clock += STACK_CREATE_MS + VERIFY_MS
      renderPage(<ConnectPage />)

      const card = await screen.findByTestId("connected")

      expect(card).toHaveTextContent(
        `${SPIKE_FIXTURE.Source.AwsAccountId.replaceAll(/(?<group>\d{4})(?=\d)/gu, "$<group>-")}, ${SPIKE_FIXTURE.Source.Region}`,
      )
    })

    it("keeps the pasted code as a fallback that refuses a damaged code", async () => {
      const user = userEvent.setup()

      await client.CreateConnection({ Name: "spinny-shop", ClientToken: "c" })
      renderPage(<ConnectPage />)

      await user.click(
        await screen.findByRole("button", {
          name: /Paste a connection code/u,
        }),
      )
      await user.type(
        screen.getByLabelText("Connection code"),
        "spxmig1.damaged",
      )
      await user.click(screen.getByRole("button", { name: "Verify code" }))

      await expect(
        screen.findByText("The code was not accepted"),
      ).resolves.toBeInTheDocument()
      expect(screen.queryByTestId("connected")).not.toBeInTheDocument()
    })

    it("accepts the sample code through the fallback", async () => {
      const user = userEvent.setup()

      const { Connection } = await client.CreateConnection({
        Name: "spinny-shop",
        ClientToken: "c",
      })

      renderPage(<ConnectPage />)
      await user.click(
        await screen.findByRole("button", {
          name: /Paste a connection code/u,
        }),
      )
      await user.type(
        screen.getByLabelText("Connection code"),
        sampleConnectionCode(Connection.ConnectionId),
      )
      await user.click(screen.getByRole("button", { name: "Verify code" }))

      await expect(
        screen.findByTestId("connected"),
      ).resolves.toBeInTheDocument()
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
