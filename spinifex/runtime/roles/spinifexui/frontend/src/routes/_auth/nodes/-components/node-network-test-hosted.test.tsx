import { screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { useState } from "react"
import { afterEach, describe, expect, it, vi } from "vitest"
import { z } from "zod"

import type { NetworkTest, NodeFacts } from "@/queries/nodes"
import { createTestQueryClient, renderWithClient } from "@/test/render"

import { NodeNetworkTest } from "./node-network-test"

vi.mock("@/lib/hosted-session", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/hosted-session")>()),
  getHostedSession: () => ({
    account: "000000000001",
    arn: "arn:aws:sts::000000000001:assumed-role/operator/session",
    expiration: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
  }),
}))

// SAFETY: NodeNetworkTest reads only planes, so the other NodeFacts fields are left out.
const facts = {
  node: "node2",
  planes: [
    { plane: "lan", address: "10.10.8.5", prefix: 24, nics: ["enp8s0"] },
  ],
} as NodeFacts

function networkTest(status: NetworkTest["status"]): NetworkTest {
  return {
    testId: "nt-1",
    plane: "lan",
    status,
    durationSeconds: 10,
    streams: 4,
    startedAt: new Date(0).toISOString(),
    runs: [
      {
        from: "node2",
        to: "node1",
        status: status === "complete" ? "complete" : "running",
        bits_per_second: 9_400_000_000,
        bytes: 0,
        seconds: 10,
        streams: 4,
      },
    ],
  }
}

const refusal = (code: string, status: number) =>
  new Response(
    `<ErrorResponse><Error><Code>${code}</Code></Error></ErrorResponse>`,
    { status },
  )

// The form each hosted request sent, in order.
const sent: string[] = []

// A gateway with the bounded history: the started test joins the history.
function boundedGateway() {
  let started = false

  return async (_url: string, init: RequestInit): Promise<Response> => {
    const body = z.string().parse(init.body)

    sent.push(body)

    if (body.startsWith("Action=StartNetworkTest")) {
      started = true

      return Response.json(networkTest("running"))
    }

    return Response.json({ tests: started ? [networkTest("complete")] : [] })
  }
}

// An older gateway looks the selector up as one test and finds none.
async function olderGateway(
  _url: string,
  init: RequestInit,
): Promise<Response> {
  const body = z.string().parse(init.body)

  sent.push(body)

  if (body.startsWith("Action=StartNetworkTest")) {
    return Response.json(networkTest("running"))
  }

  if (body === "Action=DescribeNetworkTests&TestId=recent") {
    return refusal("ResourceNotFound", 400)
  }

  return Response.json({ tests: [networkTest("complete")] })
}

const RECENT = "Action=DescribeNetworkTests&TestId=recent"

// A bounded gateway that is then rolled back to an older one. Its history
// holds an earlier failed test; the started test runs for two status reads.
function rolledBackGateway() {
  const gateway = { older: false }
  let statusReads = 0

  const fetcher = async (
    _url: string,
    init: RequestInit,
  ): Promise<Response> => {
    const body = z.string().parse(init.body)

    sent.push(body)

    if (body.startsWith("Action=StartNetworkTest")) {
      return Response.json(networkTest("running"))
    }

    if (body === RECENT) {
      return gateway.older
        ? refusal("ResourceNotFound", 400)
        : Response.json({
            tests: [
              {
                ...networkTest("failed"),
                testId: "nt-0",
                error: "The earlier test failed.",
              },
            ],
          })
    }

    statusReads += 1

    return Response.json({
      tests: [networkTest(statusReads > 2 ? "complete" : "running")],
    })
  }

  return { gateway, fetcher }
}

// Holds the started test like the node panel, and mounts the tab on demand.
function Panel({ initial = null }: { initial?: string | null }) {
  const [startedId, setStartedId] = useState<string | null>(initial)
  const [open, setOpen] = useState(true)

  return (
    <>
      <button
        onClick={() => {
          setOpen(!open)
        }}
        type="button"
      >
        Switch tab
      </button>
      {open && (
        <NodeNetworkTest
          facts={facts}
          node="node2"
          onStarted={setStartedId}
          peers={["node1", "node2"]}
          startedId={startedId}
        />
      )}
    </>
  )
}

const reads = () =>
  sent.filter((b) => b.startsWith("Action=DescribeNetworkTests"))

describe("NodeNetworkTest with a hosted sign-in", () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    sent.length = 0
  })

  it("reads the bounded history, which then holds the started test", async () => {
    vi.stubGlobal("fetch", vi.fn(boundedGateway()))

    renderWithClient(<Panel />, createTestQueryClient())

    await waitFor(() => {
      expect(reads()).toStrictEqual([RECENT])
    })

    await userEvent.click(screen.getByRole("button", { name: "Run test" }))
    await screen.findByText("completed")

    expect(
      sent.filter((b) => b.startsWith("Action=StartNetworkTest")),
    ).toHaveLength(1)
    expect(reads().every((b) => b === RECENT)).toBeTruthy()
  })

  it("keeps the history when the panel switches tabs", async () => {
    vi.stubGlobal("fetch", vi.fn(boundedGateway()))

    renderWithClient(<Panel />, createTestQueryClient())

    await userEvent.click(screen.getByRole("button", { name: "Run test" }))
    await screen.findByText("node2 → node1")

    await userEvent.click(screen.getByRole("button", { name: "Switch tab" }))

    expect(screen.queryByText("node2 → node1")).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole("button", { name: "Switch tab" }))
    await screen.findByText("node2 → node1")

    // No read lists the history without the selector.
    expect(reads().every((b) => b === RECENT)).toBeTruthy()
  })

  it("reads only the started test from a gateway that refuses the history", async () => {
    vi.stubGlobal("fetch", vi.fn(olderGateway))

    renderWithClient(<Panel />, createTestQueryClient())

    await screen.findByText("The test history did not load.")

    await userEvent.click(screen.getByRole("button", { name: "Run test" }))
    await screen.findByText("node2 → node1")
    await waitFor(
      () => {
        expect(reads()).toContain("Action=DescribeNetworkTests&TestId=nt-1")
      },
      { timeout: 3000 },
    )

    // Every read names a test; no read lists the history.
    expect(reads().every((b) => b.includes("&TestId="))).toBeTruthy()
  })

  it("follows the started test after a rollback refuses the loaded history", async () => {
    const { gateway, fetcher } = rolledBackGateway()

    vi.stubGlobal("fetch", vi.fn(fetcher))

    renderWithClient(<Panel />, createTestQueryClient())

    await screen.findByText("The earlier test failed.")

    gateway.older = true
    await userEvent.click(screen.getByRole("button", { name: "Run test" }))

    await screen.findByText("The test history did not load.")
    await screen.findByText("A test is running…")

    expect(
      screen.queryByText("The earlier test failed."),
    ).not.toBeInTheDocument()

    await screen.findByText("completed", undefined, { timeout: 5000 })

    expect(reads()).toContain("Action=DescribeNetworkTests&TestId=nt-1")
    // No hosted read lists the history without a selector.
    expect(reads().every((b) => b.includes("&TestId="))).toBeTruthy()
  })

  it("shows a failed status read", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(refusal("InternalError", 500)),
    )

    renderWithClient(<Panel initial="nt-1" />, createTestQueryClient())

    await expect(
      screen.findByText("The test status did not load."),
    ).resolves.toBeInTheDocument()
    expect(
      screen.getByText("The test history did not load."),
    ).toBeInTheDocument()
  })
})
