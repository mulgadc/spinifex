import type { Page } from "@playwright/test"

import { type ConsoleApi, expect, test } from "./console"

const S3_NAMESPACE = "http://s3.amazonaws.com/doc/2006-03-01/"

// Two folders and 1,200 objects at the root: twelve pages at the browser's
// page size, which is what pagination has to prove itself against.
const ENTRIES = [
  "2025/",
  "2026/",
  ...Array.from(
    { length: 1200 },
    (_, index) => `img-${String(index).padStart(4, "0")}.jpg`,
  ),
]

// ListObjectsV2 as S3 answers it: folders and keys share MaxKeys, and the
// continuation token is opaque, here the index the next page starts at.
function listObjects(params: URLSearchParams) {
  const prefix = params.get("prefix") ?? ""
  const maxKeys = Number(params.get("max-keys") ?? "1000")
  const start = Number(params.get("continuation-token") ?? "0")
  const matching = ENTRIES.filter((entry) => entry.startsWith(prefix))
  const page = matching.slice(start, start + maxKeys)
  const truncated = start + maxKeys < matching.length

  const folders = page.flatMap((entry) =>
    entry.endsWith("/")
      ? [`<CommonPrefixes><Prefix>${entry}</Prefix></CommonPrefixes>`]
      : [],
  )

  const objects = page.flatMap((key) =>
    key.endsWith("/")
      ? []
      : [
          `<Contents><Key>${key}</Key><LastModified>2026-10-30T09:00:00.000Z</LastModified><ETag>"e2e"</ETag><Size>48213</Size><StorageClass>STANDARD</StorageClass></Contents>`,
        ],
  )

  return {
    body: `<ListBucketResult xmlns="${S3_NAMESPACE}"><Name>photos</Name><Prefix>${prefix}</Prefix><KeyCount>${page.length}</KeyCount><MaxKeys>${maxKeys}</MaxKeys><Delimiter>/</Delimiter><IsTruncated>${truncated}</IsTruncated>${truncated ? `<NextContinuationToken>${start + maxKeys}</NextContinuationToken>` : ""}${folders.join("")}${objects.join("")}</ListBucketResult>`,
  }
}

// Built in the page, as the e2e project has no Node types for a Buffer.
async function chooseFile(page: Page, name: string) {
  await page
    .getByLabel("Choose files to upload")
    .evaluate((input: HTMLInputElement, fileName) => {
      const files = new DataTransfer()
      files.items.add(
        new File(["e2e ".repeat(64 * 1024)], fileName, { type: "text/plain" }),
      )
      input.files = files.files
      input.dispatchEvent(new Event("change", { bubbles: true }))
    }, name)
}

function photosBucket(api: ConsoleApi) {
  api.handle("GET /proxy/s3/", () => ({
    body: `<ListAllMyBucketsResult xmlns="${S3_NAMESPACE}"><Owner><ID>e2e</ID></Owner><Buckets><Bucket><Name>photos</Name><CreationDate>2026-10-01T00:00:00.000Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`,
  }))
  api.handle("GET /proxy/s3/photos", listObjects)
}

test.describe("buckets", () => {
  test("opens a bucket from its row", async ({ api, page }) => {
    photosBucket(api)
    await page.goto("/s3/ls")

    await page
      .getByRole("row", { name: /photos/u })
      .getByRole("cell")
      .nth(2)
      .click()

    await expect(page).toHaveURL(/\/s3\/ls\/photos$/u)
    await expect(page.getByRole("heading", { name: "photos" })).toBeVisible()
  })
})

test.describe("object browser", () => {
  test("pages through more than a thousand objects", async ({ api, page }) => {
    photosBucket(api)
    await page.goto("/s3/ls/photos")

    const pages = page.getByRole("navigation", { name: "Pages" })
    await expect(pages).toContainText("Page 1 · 100 items")
    await expect(page.getByRole("link", { name: "2025/" })).toBeVisible()

    for (const shown of ["Page 2 ·", "Page 3 ·"]) {
      // oxlint-disable-next-line no-await-in-loop -- each page needs the last one's token
      await pages.getByRole("button", { name: "Next" }).click()
      // oxlint-disable-next-line no-await-in-loop
      await expect(pages).toContainText(shown)
    }

    // The two folders lead page 1, so page 3 holds keys 198 to 297.
    await expect(page.getByRole("link", { name: "img-0297.jpg" })).toBeVisible()
    await expect(page.getByRole("link", { name: "2025/" })).toBeHidden()

    await pages.getByRole("button", { name: "Previous" }).click()
    await expect(pages).toContainText("Page 2 ·")
    await expect(page.getByRole("link", { name: "img-0197.jpg" })).toBeVisible()
  })

  test("finds objects by prefix through the API", async ({ api, page }) => {
    photosBucket(api)
    await page.goto("/s3/ls/photos")

    await page.getByLabel("Find objects by prefix").fill("img-11")

    const pages = page.getByRole("navigation", { name: "Pages" })
    await expect(pages).toContainText("Page 1 · 100 items")
    await expect(page.getByRole("link", { name: "img-1100.jpg" })).toBeVisible()
    await expect(page.getByRole("link", { name: "img-0000.jpg" })).toBeHidden()
    await expect(pages.getByRole("button", { name: "Next" })).toHaveCount(0)
  })

  test("opens an object's details beside the list", async ({ api, page }) => {
    photosBucket(api)
    api.handle("HEAD /proxy/s3/photos/img-0003.jpg", () => ({
      body: "",
      contentType: "image/jpeg",
      headers: {
        "content-length": "48213",
        etag: '"e2e"',
        "last-modified": "Fri, 30 Oct 2026 09:00:00 GMT",
        "x-amz-meta-camera": "e2e-cam",
      },
    }))
    await page.goto("/s3/ls/photos")

    await page
      .getByRole("row", { name: /img-0003\.jpg/u })
      .getByRole("cell")
      .nth(3)
      .click()

    const panel = page.getByRole("region", { name: "Object details" })
    await expect(
      panel.getByRole("heading", { name: "img-0003.jpg" }),
    ).toBeVisible()
    await expect(panel.getByText("s3://photos/img-0003.jpg")).toBeVisible()
    await expect(panel.getByText("e2e-cam")).toBeVisible()
    await expect(panel.getByRole("button", { name: "Download" })).toBeVisible()
  })

  test("deletes the selected objects in one request", async ({ api, page }) => {
    photosBucket(api)
    const deleted: string[] = []
    api.handle("POST /proxy/s3/photos", () => ({
      body: `<DeleteResult xmlns="${S3_NAMESPACE}"/>`,
    }))
    await page.route("**/proxy/s3/photos?delete*", async (route) => {
      deleted.push(route.request().postData() ?? "")
      await route.fallback()
    })
    await page.goto("/s3/ls/photos")

    for (const key of ["img-0001.jpg", "img-0002.jpg"]) {
      // oxlint-disable-next-line no-await-in-loop -- one checkbox after another
      await page
        .getByRole("row", { name: new RegExp(key, "u") })
        .getByRole("checkbox")
        .check()
    }

    const bar = page.getByRole("toolbar", { name: "Selection actions" })
    await expect(bar).toContainText("2 selected")
    await bar.getByRole("button", { name: "Delete" }).click()

    const dialog = page.getByRole("alertdialog")
    await dialog.getByLabel(/^To confirm, type/u).fill("delete")
    await dialog.getByRole("button", { name: "Delete 2" }).click()

    await expect(dialog).toBeHidden()
    expect(deleted).toHaveLength(1)
    expect(deleted[0]).toContain("<Key>img-0001.jpg</Key>")
    expect(deleted[0]).toContain("<Key>img-0002.jpg</Key>")
  })

  test("shows a slow upload's progress, then its result", async ({
    api,
    page,
  }) => {
    photosBucket(api)
    api.handle("PUT /proxy/s3/photos/notes.txt", () => ({
      body: "",
      headers: { etag: '"e2e"' },
    }))

    // The PUT is held until the test lets it go, so the upload stays running.
    let released = false
    await page.route("**/proxy/s3/photos/notes.txt*", async (route) => {
      await expect.poll(() => released, { timeout: 30_000 }).toBeTruthy()
      await route.fallback()
    })
    await page.goto("/s3/ls/photos")

    await chooseFile(page, "notes.txt")

    const button = page.getByRole("button", { name: /^Uploading, \d+% done/u })
    await expect(button).toBeVisible()

    // Small, so the dialog waits to see whether it finishes quickly.
    const dialog = page.getByRole("dialog")
    await expect(dialog).toBeHidden()
    await expect(dialog.getByText("Uploading 1 file")).toBeVisible()
    await expect(dialog.getByText("s3://photos/")).toBeVisible()

    await dialog.getByRole("button", { name: "Hide" }).click()
    await expect(dialog).toBeHidden()
    await button.click()
    await expect(dialog).toBeVisible()

    released = true
    await expect(dialog.getByText("Uploaded 1 file")).toBeVisible()
    await expect(dialog.getByText("100%")).toBeVisible()

    // The footer's Close, not the corner one every dialog has.
    await dialog
      .locator("[data-slot=dialog-footer]")
      .getByRole("button", { name: "Close" })
      .click()
    await expect(dialog).toBeHidden()
    await expect(page.getByRole("button", { name: "Upload" })).toBeVisible()
  })

  test("cancels an upload that has not finished", async ({ api, page }) => {
    photosBucket(api)
    await page.route("**/proxy/s3/photos/held.txt*", async (route) => {
      // Never answered: the upload can only end by being cancelled.
      await expect.poll(() => route.request().failure()).toBeTruthy()
    })
    await page.goto("/s3/ls/photos")
    await chooseFile(page, "held.txt")

    await page.getByRole("button", { name: /^Uploading, \d+% done/u }).click()

    const dialog = page.getByRole("dialog")
    await expect(dialog.getByRole("button", { name: "Hide" })).toBeFocused()
    await dialog.getByRole("button", { name: "Cancel all" }).click()

    await expect(dialog.getByText("Upload cancelled")).toBeVisible()
    await expect(dialog.getByRole("progressbar")).toHaveCount(0)
    await expect(dialog.getByText("Cancelled", { exact: true })).toBeVisible()
  })
})

interface BucketSettings {
  // The bodies of the PUTs the page sent.
  tagging: string[]
  versioning: string[]
  tags: string
  status: string
  // The CORSRule elements of the stored configuration, or null for none.
  cors: string | null
}

// A bucket's settings sub-resources, answered as predastore answers a new
// bucket with one tag: an empty LocationConstraint and no versioning Status.
function bucketSettings(api: ConsoleApi) {
  const state: BucketSettings = {
    tagging: [],
    versioning: [],
    tags: "<Tag><Key>env</Key><Value>prod</Value></Tag>",
    status: "",
    cors: null,
  }

  api.handle("GET /proxy/s3/photos", (params) => {
    if (params.has("location")) {
      return {
        body: `<LocationConstraint xmlns="${S3_NAMESPACE}"></LocationConstraint>`,
      }
    }

    if (params.has("versioning")) {
      return {
        body: `<VersioningConfiguration xmlns="${S3_NAMESPACE}">${state.status && `<Status>${state.status}</Status>`}</VersioningConfiguration>`,
      }
    }

    if (params.has("cors")) {
      return state.cors === null
        ? {
            status: 404,
            body: "<Error><Code>NoSuchCORSConfiguration</Code><Message>The CORS configuration does not exist</Message><BucketName>photos</BucketName></Error>",
          }
        : {
            body: `<CORSConfiguration xmlns="${S3_NAMESPACE}">${state.cors}</CORSConfiguration>`,
          }
    }

    if (params.has("tagging")) {
      return {
        body: `<Tagging xmlns="${S3_NAMESPACE}"><TagSet>${state.tags}</TagSet></Tagging>`,
      }
    }

    return listObjects(params)
  })

  return state
}

test.describe("bucket properties", () => {
  test("opens from the object browser and shows a new bucket's settings", async ({
    api,
    page,
  }) => {
    photosBucket(api)
    bucketSettings(api)
    await page.goto("/s3/ls/photos")

    const tabs = page.getByRole("navigation", { name: "Bucket" })
    await expect(tabs.getByRole("link", { name: "Objects" })).toHaveAttribute(
      "aria-current",
      "page",
    )
    await tabs.getByRole("link", { name: "Properties" }).click()

    await expect(page).toHaveURL(/\/s3\/buckets\/photos\/properties$/u)
    await expect(
      tabs.getByRole("link", { name: "Properties" }),
    ).toHaveAttribute("aria-current", "page")
    await expect(page.getByText("us-east-1")).toBeVisible()
    await expect(page.getByText("Disabled")).toBeVisible()
    await expect(page.getByText("prod")).toBeVisible()

    await tabs.getByRole("link", { name: "Objects" }).click()
    await expect(page).toHaveURL(/\/s3\/ls\/photos$/u)
  })

  test("adds a tag to the set the bucket has", async ({ api, page }) => {
    photosBucket(api)
    const state = bucketSettings(api)
    api.handle("PUT /proxy/s3/photos", (params) => {
      expect(params.has("tagging")).toBeTruthy()

      return { body: "", status: 204 }
    })
    await page.route("**/proxy/s3/photos?tagging*", async (route) => {
      if (route.request().method() === "PUT") {
        state.tagging.push(route.request().postData() ?? "")
      }

      await route.fallback()
    })
    await page.goto("/s3/buckets/photos/properties")

    await page.getByRole("button", { name: "Add tag" }).click()
    await page.getByPlaceholder("Key").fill("team")
    await page.getByLabel("Tag value").fill("web")
    await page.getByRole("button", { name: "Save tag new tag" }).click()

    await expect.poll(() => state.tagging).toHaveLength(1)
    expect(state.tagging[0]).toContain("<Key>env</Key><Value>prod</Value>")
    expect(state.tagging[0]).toContain("<Key>team</Key><Value>web</Value>")
  })

  test("enables versioning after the warning", async ({ api, page }) => {
    photosBucket(api)
    const state = bucketSettings(api)
    api.handle("PUT /proxy/s3/photos", () => {
      state.status = "Enabled"

      return { body: "" }
    })
    await page.route("**/proxy/s3/photos?versioning*", async (route) => {
      if (route.request().method() === "PUT") {
        state.versioning.push(route.request().postData() ?? "")
      }

      await route.fallback()
    })
    await page.goto("/s3/buckets/photos/properties")

    await page.getByRole("button", { name: "Edit bucket versioning" }).click()
    await page.getByRole("radio", { name: "Enable" }).click()
    await expect(page.getByText(/cannot turn it off/u)).toBeVisible()
    await page.getByRole("button", { name: "Save" }).click()

    await expect(page.getByText("Enabled")).toBeVisible()
    expect(state.versioning).toHaveLength(1)
    expect(state.versioning[0]).toContain("<Status>Enabled</Status>")
    expect(state.versioning[0]).not.toContain("MfaDelete")
  })
})

// The second example in the S3 user guide's "Elements of a CORS configuration".
const AWS_CORS_EXAMPLE = `[
  {
    "AllowedHeaders": ["*"],
    "AllowedMethods": ["PUT", "POST", "DELETE"],
    "AllowedOrigins": ["http://www.example.com"],
    "ExposeHeaders": ["x-amz-server-side-encryption", "x-amz-request-id", "x-amz-id-2"],
    "MaxAgeSeconds": 3000
  }
]`

test.describe("bucket CORS", () => {
  test("saves the AWS example with a checksum and shows the rules", async ({
    api,
    page,
  }) => {
    photosBucket(api)
    const state = bucketSettings(api)
    const puts: { body: string; checksum: string | undefined }[] = []
    api.handle("PUT /proxy/s3/photos", (params) => {
      expect(params.has("cors")).toBeTruthy()
      state.cors =
        "<CORSRule><AllowedOrigin>http://www.example.com</AllowedOrigin><AllowedMethod>PUT</AllowedMethod></CORSRule>"

      return { body: "" }
    })
    await page.route("**/proxy/s3/photos?cors*", async (route) => {
      if (route.request().method() === "PUT") {
        puts.push({
          body: route.request().postData() ?? "",
          checksum: route.request().headers()["x-amz-checksum-crc32"],
        })
      }

      await route.fallback()
    })
    await page.goto("/s3/buckets/photos/properties")

    await expect(
      page.getByText("No CORS configuration is set on this bucket."),
    ).toBeVisible()
    await page.getByRole("button", { name: "Edit CORS configuration" }).click()
    await page
      .getByLabel("CORS configuration", { exact: true })
      .fill(AWS_CORS_EXAMPLE)
    await page.getByRole("button", { name: "Save changes" }).click()

    await expect(
      page.getByLabel("CORS configuration", { exact: true }),
    ).toBeHidden()
    await expect(page.getByText(/http:\/\/www\.example\.com/u)).toBeVisible()
    expect(puts).toHaveLength(1)
    expect(puts[0]?.checksum).toBeTruthy()
    const body = puts[0]?.body ?? ""
    expect(body.match(/<CORSRule>/gu)).toHaveLength(1)
    expect(body.match(/<Allowed\w+>[^<]*<\/Allowed\w+>/gu)).toStrictEqual([
      "<AllowedMethod>PUT</AllowedMethod>",
      "<AllowedMethod>POST</AllowedMethod>",
      "<AllowedMethod>DELETE</AllowedMethod>",
      "<AllowedOrigin>http://www.example.com</AllowedOrigin>",
      "<AllowedHeader>*</AllowedHeader>",
    ])
    expect(body.match(/<ExposeHeader>[^<]*<\/ExposeHeader>/gu)).toStrictEqual([
      "<ExposeHeader>x-amz-server-side-encryption</ExposeHeader>",
      "<ExposeHeader>x-amz-request-id</ExposeHeader>",
      "<ExposeHeader>x-amz-id-2</ExposeHeader>",
    ])
    expect(body).toContain("<MaxAgeSeconds>3000</MaxAgeSeconds>")
  })

  test("shows predastore's refusal beside Save", async ({ api, page }) => {
    photosBucket(api)
    bucketSettings(api)
    api.handle("PUT /proxy/s3/photos", () => ({
      status: 400,
      body: "<Error><Code>MalformedXML</Code><Message>The XML you provided was not well-formed or did not validate against our published schema</Message></Error>",
    }))
    await page.goto("/s3/buckets/photos/properties")

    await page.getByRole("button", { name: "Edit CORS configuration" }).click()
    await page.getByLabel("CORS configuration", { exact: true }).fill("[]")
    await page.getByRole("button", { name: "Save changes" }).click()

    await expect(page.getByText(/not well-formed/u)).toBeVisible()
    await expect(
      page.getByLabel("CORS configuration", { exact: true }),
    ).toHaveValue("[]")
  })

  test("deletes the configuration after the confirmation", async ({
    api,
    page,
  }) => {
    photosBucket(api)
    const state = bucketSettings(api)
    state.cors =
      "<CORSRule><AllowedOrigin>https://app.example.com</AllowedOrigin><AllowedMethod>GET</AllowedMethod></CORSRule>"
    const deletes: string[] = []
    api.handle("DELETE /proxy/s3/photos", (params) => {
      deletes.push(params.toString())
      state.cors = null

      return { status: 204, body: "" }
    })
    await page.goto("/s3/buckets/photos/properties")

    await expect(page.getByText(/https:\/\/app\.example\.com/u)).toBeVisible()
    await page
      .getByRole("button", { name: "Delete CORS configuration" })
      .click()
    await page
      .getByRole("alertdialog")
      .getByRole("button", { name: "Delete" })
      .click()

    await expect(
      page.getByText("No CORS configuration is set on this bucket."),
    ).toBeVisible()
    expect(deletes).toStrictEqual(["cors="])
  })
})
