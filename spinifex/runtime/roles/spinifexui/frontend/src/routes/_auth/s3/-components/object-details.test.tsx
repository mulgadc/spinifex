import {
  type HeadObjectCommandOutput,
  S3ServiceException,
} from "@aws-sdk/client-s3"
import type { QueryClient } from "@tanstack/react-query"
import { screen, waitFor, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const { sdk, navigate } = await vi.hoisted(async () => {
  const { createFakeSdk } = await import("@/test/fake-sdk")

  return { sdk: createFakeSdk(), navigate: vi.fn() }
})

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(sdk.send)
})

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal, { navigate })
})

import { partsToText } from "@/components/cli-command-panel"

import { buildCopyObjectCommands } from "./copy-object-form"
import { ObjectDetails } from "./object-details"

const KEY = "docs/a b.txt"

function head(output: Partial<HeadObjectCommandOutput>) {
  sdk.setHandler("HeadObjectCommand", () => ({
    ContentLength: 5,
    ETag: '"abc"',
    ...output,
  }))
}

function versioning(status: "Enabled" | "Suspended" | undefined | Error) {
  sdk.setHandler("GetBucketVersioningCommand", () => {
    if (status instanceof Error) {
      throw status
    }

    return { Status: status }
  })
}

function s3Error(name: string, httpStatusCode: number) {
  return new S3ServiceException({
    name,
    $fault: httpStatusCode < 500 ? "client" : "server",
    $metadata: { httpStatusCode },
    message: `${name} from the test`,
  })
}

function renderSettings(queryClient = createTestQueryClient()) {
  renderWithClient(
    <ObjectDetails
      bucket="photos"
      objectKey={KEY}
      onClose={vi.fn()}
      onTabChange={vi.fn()}
      tab="settings"
    />,
    queryClient,
  )

  return queryClient
}

async function openCopyForm(queryClient?: QueryClient) {
  const user = userEvent.setup()
  const client = renderSettings(queryClient)

  const button = await screen.findByRole("button", { name: "Copy object" })

  await waitFor(() => {
    expect(button).toBeEnabled()
  })
  await user.click(button)

  return {
    user,
    client,
    form: await screen.findByRole("region", { name: "Copy object" }),
  }
}

function resetSdk() {
  sdk.reset()
  sdk.send.mockClear()
  navigate.mockClear()
  sdk.setHandler("ListBucketsCommand", () => ({
    Buckets: [{ Name: "photos" }, { Name: "archive" }],
  }))
  versioning("Enabled")
  head({})
}

describe("Copy object in the object panel", () => {
  beforeEach(resetSdk)

  it("is disabled with a reason one byte over 1 GiB", async () => {
    head({ ContentLength: 1_073_741_825 })
    renderSettings()

    await expect(
      screen.findByText(/console copies objects up to 1 GiB/u),
    ).resolves.toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Copy object" })).toBeDisabled()
  })

  it("is enabled for an object of exactly 1 GiB", async () => {
    head({ ContentLength: 1_073_741_824 })
    renderSettings()

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Copy object" })).toBeEnabled()
    })
  })

  it("is disabled with a reason when HeadObject gives no ETag", async () => {
    head({ ETag: undefined })
    renderSettings()

    await expect(
      screen.findByText(/S3 gave no ETag for this object/u),
    ).resolves.toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Copy object" })).toBeDisabled()
  })

  it("is disabled while HeadObject is pending", () => {
    // oxlint-disable-next-line promise/avoid-new -- a query that never resolves is the only way to hold the panel in its loading state
    sdk.setHandler("HeadObjectCommand", async () => await new Promise(() => {}))
    renderSettings()

    expect(screen.getByRole("button", { name: "Copy object" })).toBeDisabled()
  })
})

describe("CopyObjectForm", () => {
  beforeEach(resetSdk)

  it("refuses the source itself, an empty key and a key ending in a slash", async () => {
    const { user, form } = await openCopyForm()
    const submit = within(form).getByRole("button", { name: "Copy" })
    const key = within(form).getByLabelText("Destination key")

    expect(submit).toBeDisabled()
    expect(
      within(form).getByText(/The copy cannot replace its source/u),
    ).toBeInTheDocument()

    await user.clear(key)

    expect(submit).toBeDisabled()
    expect(
      within(form).getByText("Enter the key for the copy."),
    ).toBeInTheDocument()

    await user.type(key, "docs/")

    expect(submit).toBeDisabled()
    expect(within(form).getByText(/does not end in/u)).toBeInTheDocument()

    await user.type(key, "b.txt")

    expect(submit).toBeEnabled()
  })

  it.each(["reports/../copy.txt", "./copy.txt", "reports/.", ".."])(
    "refuses the dot part in %s",
    async (destination) => {
      const { user, form } = await openCopyForm()
      const key = within(form).getByLabelText("Destination key")

      await user.clear(key)
      await user.type(key, destination)

      expect(within(form).getByRole("button", { name: "Copy" })).toBeDisabled()
      expect(within(form).getByText(/no “.” or “..” part/u)).toBeInTheDocument()
    },
  )

  it("accepts dots inside a key part", async () => {
    const { user, form } = await openCopyForm()
    const key = within(form).getByLabelText("Destination key")

    await user.clear(key)
    await user.type(key, "reports/..copy/.hidden.txt")

    expect(within(form).getByRole("button", { name: "Copy" })).toBeEnabled()
  })

  it.each([
    ["Suspended", "Suspended" as const],
    ["never versioned", undefined],
  ])("warns of a replace when versioning is %s", async (_label, status) => {
    versioning(status)
    const { form } = await openCopyForm()

    await expect(
      within(form).findByText(/cannot be recovered/u),
    ).resolves.toBeInTheDocument()
  })

  it("warns when a refresh of a cached Enabled fails", async () => {
    const queryClient = createTestQueryClient()
    const versioningKey = ["s3", "buckets", "photos", "versioning"]
    queryClient.setQueryData(versioningKey, "Enabled")
    const { form } = await openCopyForm(queryClient)

    await waitFor(() => {
      expect(within(form).queryByText(/cannot be recovered/u)).toBeNull()
    })

    // A window-focus refresh, made by hand as the test client never refetches.
    versioning(s3Error("AccessDenied", 403))
    await queryClient.refetchQueries({ queryKey: versioningKey })

    expect(queryClient.getQueryState(versioningKey)?.status).toBe("error")
    await expect(
      within(form).findByText(/cannot be recovered/u),
    ).resolves.toBeInTheDocument()
  })

  it("reads versioning again over a fresh cached Enabled", async () => {
    const queryClient = createTestQueryClient()
    const versioningKey = ["s3", "buckets", "photos", "versioning"]
    queryClient.setQueryData(versioningKey, "Enabled")
    versioning("Suspended")
    const { form } = await openCopyForm(queryClient)

    await waitFor(() => {
      expect(queryClient.getQueryData(versioningKey)).toBe("Suspended")
    })
    expect(within(form).getByText(/cannot be recovered/u)).toBeInTheDocument()
  })

  it("reads versioning again for a chosen bucket with a fresh cached Enabled", async () => {
    const queryClient = createTestQueryClient()
    const archiveKey = ["s3", "buckets", "archive", "versioning"]
    queryClient.setQueryData(archiveKey, "Enabled")
    const { user, form } = await openCopyForm(queryClient)

    await waitFor(() => {
      expect(within(form).queryByText(/cannot be recovered/u)).toBeNull()
    })
    versioning("Suspended")
    await user.click(within(form).getByLabelText("Destination bucket"))
    await user.click(screen.getByRole("option", { name: "archive" }))

    await waitFor(() => {
      expect(queryClient.getQueryData(archiveKey)).toBe("Suspended")
    })
    expect(within(form).getByText(/cannot be recovered/u)).toBeInTheDocument()
  })

  // A pending read warns, so the warning leaves once Enabled arrives.
  it("drops the warning once versioning reads as enabled", async () => {
    const { form } = await openCopyForm()

    await waitFor(() => {
      expect(within(form).queryByText(/cannot be recovered/u)).toBeNull()
    })
  })

  it("gives one copy-object command with the ETag condition", () => {
    const commands = buildCopyObjectCommands("photos", KEY, '"abc"', {
      destinationBucket: "archive",
      destinationKey: "it's/a b.txt",
    })

    expect(partsToText(commands)).toBe(
      `AWS_PROFILE=spinifex aws s3api copy-object \\
  --copy-source 'photos/docs/a b.txt' \\
  --copy-source-if-match '"abc"' \\
  --bucket archive \\
  --key 'it'"'"'s/a b.txt'`,
    )
  })

  it("keeps the ETag it opened with when the HEAD refreshes", async () => {
    sdk.setHandler("CopyObjectCommand", () => ({ CopyObjectResult: {} }))
    const { user, client, form } = await openCopyForm()
    const headKey = ["s3", "buckets", "photos", "head", KEY]
    head({ ETag: '"replaced"', ContentLength: 2_000_000_000 })

    await client.refetchQueries({ queryKey: headKey })

    expect(client.getQueryData<{ ETag?: string }>(headKey)?.ETag).toBe(
      '"replaced"',
    )

    const key = within(form).getByLabelText("Destination key")
    await user.clear(key)
    await user.type(key, "docs/b.txt")
    await user.click(within(form).getByRole("button", { name: "Copy" }))

    await waitFor(() => {
      expect(navigate).toHaveBeenCalled()
    })
    expect(
      sdk.send.mock.calls.find(
        ([command]) => command.constructor.name === "CopyObjectCommand",
      )?.[0].input,
    ).toMatchObject({ CopySourceIfMatch: '"abc"' })
  })

  it("copies with the ETag and opens the copy in its folder", async () => {
    sdk.setHandler("CopyObjectCommand", () => ({ CopyObjectResult: {} }))
    const { user, form } = await openCopyForm()
    const key = within(form).getByLabelText("Destination key")

    await user.clear(key)
    await user.type(key, "copies/a b.txt")
    await user.click(within(form).getByRole("button", { name: "Copy" }))

    await waitFor(() => {
      expect(navigate).toHaveBeenCalledWith({
        to: "/s3/ls/$bucket/$",
        params: { bucket: "photos", _splat: "copies/" },
        search: { selected: "copies/a b.txt" },
      })
    })

    const copy = sdk.send.mock.calls.find(
      ([command]) => command.constructor.name === "CopyObjectCommand",
    )

    expect(copy?.[0].input).toStrictEqual({
      Bucket: "photos",
      Key: "copies/a b.txt",
      CopySource: "photos/docs/a%20b.txt",
      CopySourceIfMatch: '"abc"',
    })
  })

  it.each([
    [s3Error("PreconditionFailed", 412), /object changed after this panel/u],
    [s3Error("BadGateway", 502), /does not know if the copy is done/u],
    [new TypeError("Failed to fetch"), /does not know if the copy is done/u],
  ])("explains a %s beside the submit button", async (refusal, text) => {
    sdk.setHandler("CopyObjectCommand", () => {
      throw refusal
    })
    const { user, form } = await openCopyForm()
    const key = within(form).getByLabelText("Destination key")

    await user.clear(key)
    await user.type(key, "docs/b.txt")
    await user.click(within(form).getByRole("button", { name: "Copy" }))

    await expect(within(form).findByText(text)).resolves.toBeInTheDocument()
    expect(navigate).not.toHaveBeenCalled()
  })
})
