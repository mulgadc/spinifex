import type {
  PutBucketTaggingCommandInput,
  PutBucketVersioningCommandInput,
} from "@aws-sdk/client-s3"
import { screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const sdk = await vi.hoisted(async () => {
  const { createFakeSdk } = await import("@/test/fake-sdk")

  return createFakeSdk()
})

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(sdk.send)
})

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

import { BucketPropertiesPage } from "./bucket-properties-page"

function s3Error(name: string, message: string) {
  const error = new Error(message)
  error.name = name

  return error
}

function versioning(status?: "Enabled" | "Suspended") {
  sdk.setHandler("GetBucketVersioningCommand", () =>
    status ? { Status: status } : {},
  )
}

function renderPage() {
  return renderWithClient(
    <BucketPropertiesPage bucket="photos" />,
    createTestQueryClient(),
  )
}

async function openVersioningForm() {
  renderPage()
  await userEvent.click(
    await screen.findByRole("button", { name: "Edit bucket versioning" }),
  )
}

const CANNOT_TURN_OFF = /cannot turn it off/u
const NULL_VERSION = /replaces or removes its null version/u

describe("BucketPropertiesPage", () => {
  beforeEach(() => {
    sdk.reset()
    sdk.send.mockClear()
    sdk.setHandler("GetBucketLocationCommand", () => ({}))
    sdk.setHandler("GetBucketTaggingCommand", () => {
      throw s3Error("NoSuchTagSet", "The TagSet does not exist")
    })
    versioning()
  })

  it("links the bucket's Objects and Properties tabs", () => {
    renderPage()

    const tabs = screen.getByRole("navigation", { name: "Bucket" })

    expect(within(tabs).getByRole("link", { name: "Objects" })).toHaveAttribute(
      "href",
      "/s3/ls/photos",
    )
    expect(
      within(tabs).getByRole("link", { name: "Properties" }),
    ).toHaveAttribute("href", "/s3/buckets/photos/properties")
  })

  it("shows the Region and a never-versioned bucket as Disabled", async () => {
    renderPage()

    await expect(screen.findByText("us-east-1")).resolves.toBeInTheDocument()
    await expect(screen.findByText("Disabled")).resolves.toBeInTheDocument()
    expect(screen.getByText("No tags.")).toBeInTheDocument()
  })

  it("warns that enabling versioning cannot be undone", async () => {
    await openVersioningForm()
    await userEvent.click(screen.getByRole("radio", { name: "Enable" }))

    expect(screen.getByText(CANNOT_TURN_OFF)).toBeInTheDocument()
  })

  it("shows the CLI command only once a state is chosen", async () => {
    await openVersioningForm()

    expect(screen.queryByRole("button", { name: "AWS CLI" })).toBeNull()

    await userEvent.click(screen.getByRole("radio", { name: "Enable" }))

    expect(screen.getByRole("button", { name: "AWS CLI" })).toBeInTheDocument()
  })

  it("warns that suspending exposes null versions", async () => {
    versioning("Enabled")
    await openVersioningForm()
    await userEvent.click(screen.getByRole("radio", { name: "Suspend" }))

    expect(screen.getByText(NULL_VERSION)).toBeInTheDocument()
  })

  it("re-enables a suspended bucket without the cannot-turn-off warning", async () => {
    versioning("Suspended")
    await openVersioningForm()
    await userEvent.click(screen.getByRole("radio", { name: "Enable" }))

    expect(screen.queryByText(CANNOT_TURN_OFF)).not.toBeInTheDocument()
  })

  it("sends the chosen state and shows it after saving", async () => {
    const put = vi.fn((input: PutBucketVersioningCommandInput) => {
      versioning(input.VersioningConfiguration?.Status)

      return {}
    })

    sdk.setHandler("PutBucketVersioningCommand", put)

    await openVersioningForm()
    await userEvent.click(screen.getByRole("radio", { name: "Enable" }))
    await userEvent.click(screen.getByRole("button", { name: "Save" }))

    await expect(screen.findByText("Enabled")).resolves.toBeInTheDocument()
    expect(put).toHaveBeenCalledWith({
      Bucket: "photos",
      VersioningConfiguration: { Status: "Enabled" },
    })
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull()
  })

  it("keeps the form and the state when the change is refused", async () => {
    sdk.setHandler("PutBucketVersioningCommand", () => {
      throw s3Error("AccessDenied", "Access Denied")
    })

    await openVersioningForm()
    await userEvent.click(screen.getByRole("radio", { name: "Enable" }))
    await userEvent.click(screen.getByRole("button", { name: "Save" }))

    await expect(
      screen.findByText(/Access Denied/u),
    ).resolves.toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Save" })).toBeInTheDocument()
    expect(screen.getByText("Disabled")).toBeInTheDocument()
  })

  it("shows a refused tag read in Tags and still shows the Region", async () => {
    sdk.setHandler("GetBucketTaggingCommand", () => {
      throw s3Error("AccessDenied", "Access Denied")
    })

    renderPage()

    await expect(
      screen.findByText(/Access Denied/u),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("us-east-1")).toBeInTheDocument()
  })

  it("shows predastore's InvalidTag refusal on the edited row", async () => {
    const message = `Tag key ${"é".repeat(65)} is longer than 128 characters`

    sdk.setHandler(
      "PutBucketTaggingCommand",
      (_: PutBucketTaggingCommandInput) => {
        throw s3Error("InvalidTag", message)
      },
    )

    renderPage()
    await userEvent.click(
      await screen.findByRole("button", { name: /add tag/iu }),
    )
    await userEvent.type(screen.getByLabelText(/key/iu), "é".repeat(65))
    await userEvent.click(screen.getByRole("button", { name: /save/iu }))

    await expect(screen.findByText(message)).resolves.toBeInTheDocument()
    expect(screen.getByLabelText(/key/iu)).toHaveValue("é".repeat(65))
  })
})
