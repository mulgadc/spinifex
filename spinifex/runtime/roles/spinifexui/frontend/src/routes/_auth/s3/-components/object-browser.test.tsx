import { screen, waitFor, within } from "@testing-library/react"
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

import { BROWSER_DEFAULTS, type BrowserSearch } from "./browser-search"
import { ObjectBrowser } from "./object-browser"

const modified = new Date("2026-12-01T00:00:00Z")

// A page as predastore sends it: one older version and a delete marker of
// a.txt, a null version of b.txt, and a sub-folder.
function versionsPage() {
  sdk.setHandler("ListObjectVersionsCommand", () => ({
    CommonPrefixes: [{ Prefix: "docs/" }],
    Versions: [
      {
        Key: "a.txt",
        VersionId: "v1",
        IsLatest: false,
        LastModified: modified,
        Size: 5,
      },
      {
        Key: "b.txt",
        VersionId: "null",
        IsLatest: true,
        LastModified: modified,
        Size: 7,
      },
    ],
    DeleteMarkers: [
      { Key: "a.txt", VersionId: "m1", IsLatest: true, LastModified: modified },
    ],
  }))
}

function renderBrowser(search: Partial<BrowserSearch> = {}) {
  const onSearchChange = vi.fn()

  renderWithClient(
    <ObjectBrowser
      bucket="photos"
      folder=""
      onSearchChange={onSearchChange}
      search={{ ...BROWSER_DEFAULTS, versions: true, ...search }}
    />,
    createTestQueryClient(),
  )

  return onSearchChange
}

async function select(name: string) {
  await userEvent.click(
    await screen.findByRole("checkbox", { name: `Select ${name}` }),
  )
}

describe("ObjectBrowser with versions shown", () => {
  beforeEach(() => {
    sdk.reset()
    versionsPage()
  })

  it("lists each version and delete marker with its version ID", async () => {
    renderBrowser()

    const marker = await screen.findByRole("row", { name: /m1/ })
    expect(within(marker).getByText("Delete marker")).toBeInTheDocument()
    expect(within(marker).getByText("current")).toBeInTheDocument()
    expect(screen.getByRole("row", { name: /v1/ })).toBeInTheDocument()
  })

  it("offers Download for one version, and not for a delete marker or two rows", async () => {
    renderBrowser()

    await select("a.txt version v1")
    expect(screen.getByRole("button", { name: "Download" })).toBeInTheDocument()

    await select("a.txt version m1")
    expect(screen.queryByRole("button", { name: "Download" })).toBeNull()

    await select("a.txt version v1")
    expect(screen.queryByRole("button", { name: "Download" })).toBeNull()
  })

  it("gives no checkbox to a folder or a null version", async () => {
    renderBrowser()

    await screen.findByRole("row", { name: /m1/ })
    expect(screen.queryByRole("checkbox", { name: "Select docs/" })).toBeNull()
    expect(
      screen.queryByRole("checkbox", { name: "Select b.txt version null" }),
    ).toBeNull()
  })

  it("deletes only after the phrase is typed, naming the version", async () => {
    // SAFETY: this handler only receives DeleteObjectsCommand input.
    sdk.setHandler("DeleteObjectsCommand", (input) => ({
      Deleted: (
        input as { Delete: { Objects: { Key: string; VersionId: string }[] } }
      ).Delete.Objects,
    }))
    renderBrowser()

    await select("a.txt version v1")
    await userEvent.click(screen.getByRole("button", { name: "Delete" }))

    const dialog = await screen.findByRole("alertdialog")
    const confirm = within(dialog).getByRole("button", { name: "Delete 1" })
    expect(confirm).toBeDisabled()

    await userEvent.type(
      within(dialog).getByRole("textbox"),
      "permanently delete",
    )
    expect(confirm).toBeEnabled()
    await userEvent.click(confirm)

    // The dialog closes once every version is reported deleted.
    await waitFor(() => {
      expect(screen.queryByRole("alertdialog")).toBeNull()
    })

    const deletes = sdk.send.mock.calls.flatMap(([command]) =>
      command.constructor.name === "DeleteObjectsCommand"
        ? [command.input]
        : [],
    )

    expect(deletes).toStrictEqual([
      {
        Bucket: "photos",
        Delete: { Objects: [{ Key: "a.txt", VersionId: "v1" }], Quiet: false },
      },
    ])
  })

  it("shows a refused listing where the table was", async () => {
    sdk.setHandler("ListObjectVersionsCommand", () => {
      throw new Error("Access Denied")
    })
    renderBrowser()

    await expect(
      screen.findByText("Failed to list versions"),
    ).resolves.toBeInTheDocument()
    expect(screen.queryByRole("table")).toBeNull()
  })

  it("drops a selection made with versions hidden when they are shown", async () => {
    // This object key is also the row ID of the null version of b.txt.
    sdk.setHandler("ListObjectsV2Command", () => ({
      Contents: [
        { Key: "b.txt version null", Size: 1, LastModified: modified },
      ],
    }))
    const props = { bucket: "photos", folder: "", onSearchChange: vi.fn() }
    const shown = { ...BROWSER_DEFAULTS, versions: true }

    const { rerender } = renderWithClient(
      <ObjectBrowser {...props} search={shown} />,
      createTestQueryClient(),
    )

    // The versions page is cached, so showing it again has its rows at once.
    await screen.findByRole("row", { name: /m1/ })

    rerender(<ObjectBrowser {...props} search={BROWSER_DEFAULTS} />)
    await select("b.txt version null")
    expect(screen.getByRole("button", { name: "Delete" })).toBeInTheDocument()

    rerender(<ObjectBrowser {...props} search={shown} />)

    await screen.findByRole("row", { name: /m1/ })
    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull()
  })

  it("turns versions off through the URL, closing any panel", async () => {
    const onSearchChange = renderBrowser()

    await userEvent.click(
      await screen.findByRole("switch", { name: "Show versions" }),
    )

    expect(onSearchChange).toHaveBeenCalledWith(
      expect.objectContaining({ versions: false, selected: "" }),
    )
  })
})
