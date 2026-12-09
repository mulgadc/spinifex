import type {
  CORSRule,
  PutBucketCorsCommandInput,
  PutBucketTaggingCommandInput,
  PutBucketVersioningCommandInput,
} from "@aws-sdk/client-s3"
import { act, screen, within } from "@testing-library/react"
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

function cors(rules: CORSRule[] | null) {
  sdk.setHandler("GetBucketCorsCommand", () => {
    if (!rules) {
      throw s3Error(
        "NoSuchCORSConfiguration",
        "The CORS configuration does not exist",
      )
    }

    return { CORSRules: rules }
  })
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

async function openCorsForm() {
  await userEvent.click(
    await screen.findByRole("button", { name: "Edit CORS configuration" }),
  )

  return await screen.findByLabelText<HTMLTextAreaElement>("CORS configuration")
}

async function replaceDraft(editor: HTMLElement, text: string) {
  await userEvent.clear(editor)
  await userEvent.click(editor)
  await userEvent.paste(text)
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
    cors(null)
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

  describe("CORS", () => {
    const RULES: CORSRule[] = [
      { AllowedMethods: ["GET"], AllowedOrigins: ["https://app.example.com"] },
    ]

    const NO_CORS = "No CORS configuration is set on this bucket."

    it("says when a bucket has no configuration, and offers no Delete", async () => {
      renderPage()

      await expect(screen.findByText(NO_CORS)).resolves.toBeInTheDocument()
      expect(
        screen.queryByRole("button", { name: "Delete CORS configuration" }),
      ).toBeNull()
    })

    it("shows the rules as JSON and seeds the editor with them", async () => {
      cors(RULES)
      renderPage()

      await expect(
        screen.findByText(/"https:\/\/app\.example\.com"/u),
      ).resolves.toBeInTheDocument()

      const editor = await openCorsForm()

      expect(JSON.parse(editor.value)).toStrictEqual(RULES)
    })

    it("seeds the editor from a fresh read, not the rules on screen", async () => {
      cors(RULES)
      renderPage()
      await screen.findByText(/"https:\/\/app\.example\.com"/u)

      const changed = [{ AllowedMethods: ["PUT"], AllowedOrigins: ["*"] }]
      cors(changed)
      const editor = await openCorsForm()

      expect(JSON.parse(editor.value)).toStrictEqual(changed)
    })

    it("refuses an unknown key before anything is sent", async () => {
      const put = vi.fn(() => ({}))
      sdk.setHandler("PutBucketCorsCommand", put)
      renderPage()

      const editor = await openCorsForm()
      await replaceDraft(
        editor,
        '[{"AllowedOrigin": ["*"], "AllowedMethods": ["GET"]}]',
      )

      expect(
        screen.getByText(/unknown key "AllowedOrigin"/u),
      ).toBeInTheDocument()
      expect(
        screen.getByRole("button", { name: "Save changes" }),
      ).toBeDisabled()
      expect(put).not.toHaveBeenCalled()
    })

    it("saves the draft and shows the new rules", async () => {
      const put = vi.fn((input: PutBucketCorsCommandInput) => {
        cors(input.CORSConfiguration?.CORSRules ?? null)

        return {}
      })

      sdk.setHandler("PutBucketCorsCommand", put)
      renderPage()

      const editor = await openCorsForm()
      await replaceDraft(editor, JSON.stringify(RULES))
      await userEvent.click(
        screen.getByRole("button", { name: "Save changes" }),
      )

      await expect(
        screen.findByText(/"https:\/\/app\.example\.com"/u),
      ).resolves.toBeInTheDocument()
      expect(put).toHaveBeenCalledWith({
        Bucket: "photos",
        CORSConfiguration: { CORSRules: RULES },
      })
      expect(screen.queryByLabelText("CORS configuration")).toBeNull()
    })

    it("shows predastore's refusal beside Save and keeps the draft", async () => {
      const message =
        "Found unsupported HTTP method in CORS config. Unsupported method is PATCH"

      const draft = '[{"AllowedOrigins": ["*"], "AllowedMethods": ["PATCH"]}]'

      cors(RULES)
      sdk.setHandler("PutBucketCorsCommand", () => {
        throw s3Error("InvalidRequest", message)
      })
      renderPage()

      const editor = await openCorsForm()
      await replaceDraft(editor, draft)
      await userEvent.click(
        screen.getByRole("button", { name: "Save changes" }),
      )

      await expect(
        screen.findByText(new RegExp(message, "u")),
      ).resolves.toBeInTheDocument()
      expect(JSON.parse(editor.value)).toStrictEqual(JSON.parse(draft))

      await userEvent.click(screen.getByRole("button", { name: "Cancel" }))

      expect(
        screen.getByText(/"https:\/\/app\.example\.com"/u),
      ).toBeInTheDocument()
    })

    it("keeps the draft when a refresh fails while the form is open", async () => {
      const client = createTestQueryClient()

      renderWithClient(<BucketPropertiesPage bucket="photos" />, client)

      const editor = await openCorsForm()
      await replaceDraft(editor, "[{")
      sdk.setHandler("GetBucketCorsCommand", () => {
        throw s3Error("AccessDenied", "Access Denied")
      })
      // The query client tells observers on the next tick, which act must wait for.
      await act(async () => {
        await client.refetchQueries({
          queryKey: ["s3", "buckets", "photos", "cors"],
        })
        // oxlint-disable-next-line promise/avoid-new -- a timer is the only way to reach the query client's next tick
        await new Promise((resolve) => {
          setTimeout(resolve, 0)
        })
      })

      expect(screen.getByLabelText("CORS configuration")).toHaveValue("[{")

      await userEvent.click(screen.getByRole("button", { name: "Cancel" }))

      expect(
        screen.getByText(/Failed to load the CORS configuration/u),
      ).toBeInTheDocument()
    })

    it("deletes the configuration after the confirmation", async () => {
      const remove = vi.fn(() => {
        cors(null)

        return {}
      })

      cors(RULES)
      sdk.setHandler("DeleteBucketCorsCommand", remove)
      renderPage()

      await userEvent.click(
        await screen.findByRole("button", {
          name: "Delete CORS configuration",
        }),
      )
      await userEvent.click(screen.getByRole("button", { name: "Delete" }))

      await expect(screen.findByText(NO_CORS)).resolves.toBeInTheDocument()
      expect(remove).toHaveBeenCalledWith({ Bucket: "photos" })
    })

    it("shows a refused delete in the section", async () => {
      cors(RULES)
      sdk.setHandler("DeleteBucketCorsCommand", () => {
        throw s3Error("AccessDenied", "Access Denied")
      })
      renderPage()

      await userEvent.click(
        await screen.findByRole("button", {
          name: "Delete CORS configuration",
        }),
      )
      await userEvent.click(screen.getByRole("button", { name: "Delete" }))

      await expect(
        screen.findByText(/Failed to delete the CORS configuration/u),
      ).resolves.toBeInTheDocument()
      expect(
        screen.getByText(/"https:\/\/app\.example\.com"/u),
      ).toBeInTheDocument()
    })

    it("shows a refused read in the section and still shows the Region", async () => {
      sdk.setHandler("GetBucketCorsCommand", () => {
        throw s3Error("AccessDenied", "Access Denied")
      })
      renderPage()

      await expect(
        screen.findByText(/Failed to load the CORS configuration/u),
      ).resolves.toBeInTheDocument()
      expect(screen.getByText("us-east-1")).toBeInTheDocument()
    })
  })
})
