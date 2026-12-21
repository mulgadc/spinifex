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
  plannedResources,
  sampleConnectionCode,
  STACK_CREATE_MS,
  VERIFY_MS,
} from "@/lib/migration/mock-client.test-utils"
import { MigrationClientContext, migrationKeys } from "@/lib/migration/queries"
import { SAMPLE_FIXTURE } from "@/lib/migration/sample-fixture.test-utils"
import { SignedFetchError } from "@/lib/signed-fetch"
import { createTestQueryClient, renderWithClient } from "@/test/render"

import { CONNECT_INSTRUCTIONS, ConnectPage, ROLES_NOTE } from "./connect-page"
import { DiscoverPage } from "./discover-page"
import { ResultPage } from "./result-page"
import { RunPage } from "./run-page"

// Longer than any copy, plan and apply of the fixture.
const WHOLE_RUN_MS = 3_600_000

let clock = 0
let client: MockMigrationClient

function renderPage(page: ReactElement, queryClient = createTestQueryClient()) {
  return renderWithClient(
    <ThemeProvider>
      <MigrationClientContext value={client}>{page}</MigrationClientContext>
    </ThemeProvider>,
    queryClient,
  )
}

async function connected(): Promise<string> {
  const { Connection } = await client.CreateConnection({
    Name: "shop",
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

  it("marks the area as beta beside the page title", async () => {
    renderPage(<ConnectPage />)

    const title = await screen.findByRole("heading", {
      name: "Migrate from AWS",
    })

    expect(
      within(title.parentElement ?? title).getByTestId("beta-badge"),
    ).toHaveTextContent("Beta")
  })

  describe("ConnectPage", () => {
    it("makes the connection and opens quick create only after a region is chosen", async () => {
      const user = userEvent.setup()

      renderPage(<ConnectPage />)
      await expect(screen.findByText(ROLES_NOTE)).resolves.toBeVisible()
      await user.click(await screen.findByTestId("connect-aws"))

      const open = await screen.findByTestId("open-quick-create")

      expect(open).toBeDisabled()
      expect(screen.getByLabelText("Connection code")).toBeInTheDocument()

      await user.click(screen.getByRole("combobox", { name: "AWS region" }))
      await user.click(await screen.findByText("Sydney (ap-southeast-2)"))
      await vi.waitFor(() => {
        expect(open).toBeEnabled()
      })
      expect(window.open).not.toHaveBeenCalled()

      await user.click(open)

      const [url, target, features] =
        vi.mocked(window.open).mock.calls.at(0) ?? []

      const link = new URL(String(url))

      expect(link.host).toBe("ap-southeast-2.console.aws.amazon.com")
      expect(link.hash).toContain("#/stacks/quickcreate?")
      expect(link.hash).toContain("param_CaCertificateBody=")
      expect([target, features]).toStrictEqual([
        "_blank",
        "noopener,noreferrer",
      ])
    })

    it("keeps the console steps in the fallback", async () => {
      const user = userEvent.setup()

      await client.CreateConnection({ Name: "shop", ClientToken: "c" })
      renderPage(<ConnectPage />)
      await user.click(
        await screen.findByText("Use the CloudFormation console instead"),
      )

      await expect(
        screen.findByText(CONNECT_INSTRUCTIONS),
      ).resolves.toBeVisible()
    })

    it("shows the reason when the code is refused", async () => {
      const user = userEvent.setup()

      await client.CreateConnection({ Name: "shop", ClientToken: "c" })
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
        Name: "shop",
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
        `${SAMPLE_FIXTURE.Source.AwsAccountId.replaceAll(/(?<group>\d{4})(?=\d)/gu, "$<group>-")}, ${SAMPLE_FIXTURE.Source.Region}`,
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

      expect(within(map).getAllByText("shop-vpc").length).toBeGreaterThan(0)
      expect(
        within(map).getAllByText("Supported with differences").length,
      ).toBeGreaterThan(0)
    })
  })

  describe("RunPage", () => {
    it("copies, attaches the data volume and lists what it created", async () => {
      const id = await assessed()

      await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })
      clock += WHOLE_RUN_MS
      renderPage(<RunPage />)

      const ebs = await screen.findByTestId("ebs-card")
      const data = SAMPLE_FIXTURE.Volumes.find((v) => !v.Root)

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

      const planned = plannedResources(SAMPLE_FIXTURE)
      const apply = screen.getByTestId("apply-card")

      expect(apply.querySelectorAll("[data-applied]")).toHaveLength(
        planned.length,
      )
    })

    it("reads a results page again only for a new snapshot", async () => {
      const id = await assessed()

      await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })
      clock += WHOLE_RUN_MS

      const results = vi.spyOn(client, "GetMigrationResults")
      const describeRuns = vi.spyOn(client, "DescribeMigrations")
      const queryClient = createTestQueryClient()

      renderPage(<RunPage />, queryClient)
      await screen.findByTestId("ebs-card")
      await vi.waitFor(() => {
        expect(results).toHaveBeenCalledOnce()
      })

      const polls = describeRuns.mock.calls.length

      await queryClient.refetchQueries({
        queryKey: migrationKeys.migrations,
        exact: true,
      })
      expect(describeRuns.mock.calls.length).toBeGreaterThan(polls)
      expect(results).toHaveBeenCalledOnce()
    })

    it("shows one results page at a time", async () => {
      const user = userEvent.setup()

      client = createMockMigrationClient({
        now: () => clock,
        resultsPageSize: 3,
      })

      const id = await assessed()

      await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })
      clock += WHOLE_RUN_MS

      const results = vi.spyOn(client, "GetMigrationResults")

      renderPage(<RunPage />)

      const pager = await screen.findByTestId("results-pager")

      expect(pager).toHaveTextContent(/Page 1 of/u)
      await user.click(within(pager).getByRole("button", { name: "Next" }))
      await vi.waitFor(() => {
        expect(pager).toHaveTextContent(/Page 2 of/u)
      })
      expect(results.mock.calls.at(-1)?.[0].NextToken).toMatch(/^\d+\.1$/u)
    })
  })

  describe("RunPage start form", () => {
    const ROLE = "arn:aws:iam::123456789012:role/migration"

    it("blocks the start and sends nothing when the ARN is blank", async () => {
      const user = userEvent.setup()

      await assessed()

      const start = vi.spyOn(client, "StartMigration")

      renderPage(<RunPage />)
      await user.type(await screen.findByLabelText(/Service role ARN/u), "   ")
      await user.click(screen.getByTestId("start-migration"))
      await expect(
        screen.findByText("Enter the service role ARN."),
      ).resolves.toBeInTheDocument()
      expect(start).not.toHaveBeenCalled()
    })

    it("sends the trimmed role ARN and shows the started job", async () => {
      const user = userEvent.setup()

      await assessed()

      const start = vi.spyOn(client, "StartMigration")

      renderPage(<RunPage />)
      await user.type(
        await screen.findByLabelText(/Service role ARN/u),
        `  ${ROLE}  `,
      )
      await user.click(screen.getByTestId("start-migration"))
      await expect(
        screen.findByTestId("run-status"),
      ).resolves.toBeInTheDocument()
      expect(start.mock.calls[0]?.[0].ServiceRoleArn).toBe(ROLE)
    })

    it("repeats a refused start with the same request and token", async () => {
      const user = userEvent.setup()

      await assessed()

      const start = vi
        .spyOn(client, "StartMigration")
        .mockRejectedValue(
          new SignedFetchError(
            "ServiceRoleArn is required.",
            "ValidationException",
            400,
          ),
        )

      renderPage(<RunPage />)
      await user.type(await screen.findByLabelText(/Service role ARN/u), ROLE)
      await user.click(screen.getByTestId("start-migration"))
      await expect(
        screen.findByText("ValidationException: ServiceRoleArn is required."),
      ).resolves.toBeInTheDocument()

      await user.click(screen.getByTestId("start-migration"))
      await vi.waitFor(() => {
        expect(start).toHaveBeenCalledTimes(2)
      })
      expect(start.mock.calls[1]?.[0]).toStrictEqual(start.mock.calls[0]?.[0])

      // A new role is a new request, so it gets a new token.
      await user.type(screen.getByLabelText(/Service role ARN/u), "-b")
      await user.click(screen.getByTestId("start-migration"))
      await vi.waitFor(() => {
        expect(start).toHaveBeenCalledTimes(3)
      })
      expect(start.mock.calls[2]?.[0].ServiceRoleArn).toBe(`${ROLE}-b`)
      expect(start.mock.calls[2]?.[0].ClientToken).not.toBe(
        start.mock.calls[0]?.[0].ClientToken,
      )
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
    it("shows the endpoint and that the cutover is not available yet", async () => {
      const id = await assessed()

      await client.StartMigration({
        AssessmentId: id,
        ClientToken: "m",
        ServiceRoleArn: "arn:aws:iam::123456789012:role/migration",
      })
      clock += WHOLE_RUN_MS
      renderPage(<ResultPage />)

      await expect(screen.findByTestId("endpoint")).resolves.toBeInTheDocument()

      const instances = plannedResources(SAMPLE_FIXTURE).filter(
        (r) => r.Kind === "instance",
      ).length

      expect(screen.getByTestId("workload-card")).toHaveTextContent(
        `${instances} instances running`,
      )

      const card = screen.getByTestId("cutover-card")

      expect(
        within(card).getByText(/Cutover is not available yet/u),
      ).toBeInTheDocument()
      expect(screen.queryByText(/Mark done/u)).not.toBeInTheDocument()
    })
  })
})
