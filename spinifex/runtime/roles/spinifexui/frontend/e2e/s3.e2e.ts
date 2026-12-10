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

interface VersionEntry {
  key: string
  versionId: string
  marker?: boolean
}

// a.txt with two versions under a delete marker, then 120 one-version keys:
// enough for predastore's key-by-key paging to end page 1 inside the k- run.
const VERSION_ENTRIES: VersionEntry[] = [
  { key: "a.txt", versionId: "m1", marker: true },
  { key: "a.txt", versionId: "v2" },
  { key: "a.txt", versionId: "v1" },
  ...Array.from({ length: 120 }, (_, index) => ({
    key: `k-${String(index).padStart(3, "0")}`,
    versionId: `kv${index}`,
  })),
]

// One Version or DeleteMarker element. The first entry of a key is current.
function versionXml({ key, versionId, marker }: VersionEntry) {
  const current = VERSION_ENTRIES.find((other) => other.key === key)
  const common = `<Key>${key}</Key><VersionId>${versionId}</VersionId><IsLatest>${current?.versionId === versionId}</IsLatest><LastModified>2026-10-30T09:00:00.000Z</LastModified>`

  return marker
    ? `<DeleteMarker>${common}</DeleteMarker>`
    : `<Version>${common}<ETag>"e2e"</ETag><Size>5</Size><StorageClass>STANDARD</StorageClass></Version>`
}

// ListObjectVersions as predastore answers it: every version of a key on one
// page, newest first, and both next markers when cut short. `folders` adds the
// CommonPrefixes that AWS sends for a delimiter.
function listVersions(params: URLSearchParams, folders: string[] = []) {
  const prefix = params.get("prefix") ?? ""
  const maxKeys = Number(params.get("max-keys") ?? "1000")
  const keyMarker = params.get("key-marker") ?? ""
  const keys = new Set(VERSION_ENTRIES.map(({ key }) => key))
  const page: VersionEntry[] = []
  let truncated = false

  for (const key of keys) {
    if (!key.startsWith(prefix) || (keyMarker && key <= keyMarker)) {
      continue
    }

    const entries = VERSION_ENTRIES.filter((entry) => entry.key === key)

    if (page.length > 0 && page.length + entries.length > maxKeys) {
      truncated = true
      break
    }

    page.push(...entries)
  }

  const last = page.at(-1)

  const next =
    truncated && last
      ? `<NextKeyMarker>${last.key}</NextKeyMarker><NextVersionIdMarker>${last.versionId}</NextVersionIdMarker>`
      : ""

  const versions = page.flatMap((item) =>
    item.marker ? [] : [versionXml(item)],
  )

  const markers = page.flatMap((item) =>
    item.marker ? [versionXml(item)] : [],
  )

  const prefixes = folders.map(
    (folder) => `<CommonPrefixes><Prefix>${folder}</Prefix></CommonPrefixes>`,
  )

  return {
    body: `<ListVersionsResult xmlns="${S3_NAMESPACE}"><Name>photos</Name><Prefix>${prefix}</Prefix><KeyMarker>${keyMarker}</KeyMarker><VersionIdMarker></VersionIdMarker><MaxKeys>${maxKeys}</MaxKeys><IsTruncated>${truncated}</IsTruncated>${next}${versions.join("")}${markers.join("")}${prefixes.join("")}</ListVersionsResult>`,
  }
}

function versionedBucket(api: ConsoleApi, folders: string[] = []) {
  photosBucket(api)
  const requests: URLSearchParams[] = []

  api.handle("GET /proxy/s3/photos", (params) => {
    if (params.has("versions")) {
      requests.push(params)

      return listVersions(params, folders)
    }

    return listObjects(params)
  })

  return requests
}

async function selectVersion(page: Page, versionId: string) {
  await page
    .getByRole("checkbox", { name: new RegExp(` version ${versionId}$`, "u") })
    .check()
}

test.describe("object versions", () => {
  test("shows versions and delete markers from the switch", async ({
    api,
    page,
  }) => {
    versionedBucket(api)
    await page.goto("/s3/ls/photos")
    const entries = await page.evaluate(() => history.length)

    await page.getByRole("switch", { name: "Show versions" }).click()

    await expect(page).toHaveURL(/versions=true/u)
    // The switch replaces the history entry, so Back leaves the bucket.
    expect(await page.evaluate(() => history.length)).toBe(entries)
    const marker = page.getByRole("row", { name: /\bm1\b/u })
    await expect(marker).toContainText("Delete marker")
    await expect(marker).toContainText("current")
    await expect(page.getByRole("row", { name: /\bv2\b/u })).toBeVisible()
    await expect(page.getByRole("row", { name: /\bv1\b/u })).toBeVisible()
  })

  test("opens a versions link with only s3:ListBucketVersions", async ({
    api,
    page,
  }) => {
    versionedBucket(api)
    api.handle("GET /proxy/s3/photos", (params) =>
      params.has("versions")
        ? listVersions(params, [])
        : {
            status: 403,
            body: "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>",
          },
    )

    await page.goto("/s3/ls/photos?versions=true")

    await expect(page.getByRole("row", { name: /\bm1\b/u })).toBeVisible()
  })

  test("pages with both markers, and Previous shows the first page again", async ({
    api,
    page,
  }) => {
    const requests = versionedBucket(api)
    await page.goto("/s3/ls/photos?versions=true")
    await expect(page.getByRole("row", { name: /m1/u })).toBeVisible()

    await page.getByRole("button", { name: "Next" }).click()

    await expect(page.getByRole("row", { name: /k-097/u })).toBeVisible()
    await expect(page.getByRole("row", { name: /m1/u })).toBeHidden()
    await expect(page.getByRole("row", { name: /k-096/u })).toBeHidden()
    const next = requests.at(-1)
    expect(next?.get("key-marker")).toBe("k-096")
    expect(next?.get("version-id-marker")).toBe("kv96")

    await page.getByRole("button", { name: "Previous" }).click()
    await expect(page.getByRole("row", { name: /m1/u })).toBeVisible()
    await expect(page.getByRole("row", { name: /k-097/u })).toBeHidden()
  })

  test("downloads the selected older version", async ({ api, page }) => {
    versionedBucket(api)
    const read: string[] = []
    api.handle("GET /proxy/s3/photos/a.txt", (params) => {
      read.push(params.get("versionId") ?? "")

      return { body: "older", contentType: "text/plain" }
    })
    await page.goto("/s3/ls/photos?versions=true")

    await selectVersion(page, "v1")
    const download = page.waitForEvent("download")
    await page
      .getByRole("toolbar", { name: "Selection actions" })
      .getByRole("button", { name: "Download" })
      .click()

    const file = await download
    expect(file.suggestedFilename()).toBe("a.txt")
    expect(read).toStrictEqual(["v1"])
  })

  test("permanently deletes a delete marker after the phrase", async ({
    api,
    page,
  }) => {
    versionedBucket(api)
    const bodies: string[] = []
    api.handle("POST /proxy/s3/photos", () => ({
      body: `<DeleteResult xmlns="${S3_NAMESPACE}"><Deleted><Key>a.txt</Key><VersionId>m1</VersionId><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>m1</DeleteMarkerVersionId></Deleted></DeleteResult>`,
    }))
    await page.route("**/proxy/s3/photos?delete*", async (route) => {
      bodies.push(route.request().postData() ?? "")
      await route.fallback()
    })
    await page.goto("/s3/ls/photos?versions=true")

    await selectVersion(page, "m1")
    await page
      .getByRole("toolbar", { name: "Selection actions" })
      .getByRole("button", { name: "Delete" })
      .click()
    const dialog = page.getByRole("alertdialog")
    await expect(
      dialog.getByRole("button", { name: "Delete 1" }),
    ).toBeDisabled()
    await dialog.getByLabel(/^To confirm, type/u).fill("permanently delete")
    await dialog.getByRole("button", { name: "Delete 1" }).click()

    await expect(dialog).toBeHidden()
    expect(bodies).toHaveLength(1)
    expect(bodies[0]).toContain(
      "<Object><Key>a.txt</Key><VersionId>m1</VersionId></Object>",
    )
    expect(bodies[0]).toContain("<Quiet>false</Quiet>")
  })

  test("enters a folder that S3 groups, with versions still shown", async ({
    api,
    page,
  }) => {
    versionedBucket(api, ["docs/"])
    await page.goto("/s3/ls/photos?versions=true")

    await page.getByRole("link", { name: "docs/" }).click()

    await expect(page).toHaveURL(/\/s3\/ls\/photos\/docs\/?\?versions=true$/u)
    await expect(
      page.getByRole("switch", { name: "Show versions" }),
    ).toBeChecked()
  })
})

// Two buckets: photos as the browser lists it, and archive with versioning
// on, whose copies/ folder lists whatever the copy wrote.
function copyBuckets(api: ConsoleApi) {
  api.handle("GET /proxy/s3/", () => ({
    body: `<ListAllMyBucketsResult xmlns="${S3_NAMESPACE}"><Owner><ID>e2e</ID></Owner><Buckets><Bucket><Name>archive</Name><CreationDate>2026-10-01T00:00:00.000Z</CreationDate></Bucket><Bucket><Name>photos</Name><CreationDate>2026-10-01T00:00:00.000Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`,
  }))
  api.handle("GET /proxy/s3/photos", (params) =>
    params.has("versioning")
      ? {
          body: `<VersioningConfiguration xmlns="${S3_NAMESPACE}"></VersioningConfiguration>`,
        }
      : listObjects(params),
  )
  api.handle("GET /proxy/s3/archive", (params) =>
    params.has("versioning")
      ? {
          body: `<VersioningConfiguration xmlns="${S3_NAMESPACE}"><Status>Enabled</Status></VersioningConfiguration>`,
        }
      : {
          body: `<ListBucketResult xmlns="${S3_NAMESPACE}"><Name>archive</Name><Prefix>copies/</Prefix><KeyCount>1</KeyCount><MaxKeys>100</MaxKeys><Delimiter>/</Delimiter><IsTruncated>false</IsTruncated><Contents><Key>copies/img-0003.jpg</Key><LastModified>2026-12-10T09:00:00.000Z</LastModified><ETag>"e2e"</ETag><Size>48213</Size><StorageClass>STANDARD</StorageClass></Contents></ListBucketResult>`,
        },
  )

  for (const path of ["photos/img-0003.jpg", "archive/copies/img-0003.jpg"]) {
    api.handle(`HEAD /proxy/s3/${path}`, () => ({
      body: "",
      contentType: "image/jpeg",
      headers: {
        "content-length": "48213",
        etag: '"e2e"',
        "last-modified": "Fri, 30 Oct 2026 09:00:00 GMT",
      },
    }))
  }
}

async function copyTo(page: Page, bucket: string, key: string) {
  await page.goto("/s3/ls/photos?selected=img-0003.jpg&tab=settings")
  await page.getByRole("button", { name: "Copy object" }).click()

  const form = page.getByRole("region", { name: "Copy object" })
  await form.getByLabel("Destination bucket").click()
  await page.getByRole("option", { name: bucket, exact: true }).click()
  await form.getByLabel("Destination key").fill(key)
  await form.getByRole("button", { name: "Copy", exact: true }).click()

  return form
}

test.describe("object copy", () => {
  test("copies to another bucket with the ETag condition and opens the copy", async ({
    api,
    page,
  }) => {
    copyBuckets(api)
    const copies: Record<string, string>[] = []
    api.handle("PUT /proxy/s3/archive/copies/img-0003.jpg", () => ({
      body: `<CopyObjectResult><ETag>"e2e"</ETag><LastModified>2026-12-10T09:00:00.000Z</LastModified></CopyObjectResult>`,
    }))
    await page.route("**/proxy/s3/archive/copies/*", async (route) => {
      if (route.request().method() === "PUT") {
        copies.push(route.request().headers())
      }

      await route.fallback()
    })

    await copyTo(page, "archive", "copies/img-0003.jpg")

    await expect(page).toHaveURL(
      /\/s3\/ls\/archive\/copies\/\?selected=copies%2Fimg-0003\.jpg/u,
    )
    await expect(
      page
        .getByRole("region", { name: "Object details" })
        .getByText("s3://archive/copies/img-0003.jpg"),
    ).toBeVisible()
    expect(copies).toHaveLength(1)
    expect(copies[0]?.["x-amz-copy-source"]).toBe("photos/img-0003.jpg")
    expect(copies[0]?.["x-amz-copy-source-if-match"]).toBe('"e2e"')
  })

  test("draws the copy form over the object panel", async ({ api, page }) => {
    copyBuckets(api)
    await page.goto("/s3/ls/photos?selected=img-0003.jpg&tab=settings")
    await page.getByRole("button", { name: "Copy object" }).click()

    const form = page.getByRole("region", { name: "Copy object" })
    await form.getByLabel("Destination key").fill("copies/img-0003.jpg")
    await expect(form.getByText(/cannot be recovered/u)).toBeVisible()
    await page.evaluate(async () => await document.fonts.ready)
    await expect(page).toHaveScreenshot("copy-object-form.png")
  })

  // The proxy answers 502 when predastore misses its header deadline, and the
  // copy may be done; the SDK would otherwise retry it.
  test("sends a copy once when the proxy answers 502", async ({
    api,
    page,
  }) => {
    copyBuckets(api)
    let puts = 0
    api.handle("PUT /proxy/s3/archive/copies/img-0003.jpg", () => {
      puts += 1

      return {
        status: 502,
        body: "<Error><Code>BadGateway</Code><Message>upstream connection failed</Message></Error>",
      }
    })

    const form = await copyTo(page, "archive", "copies/img-0003.jpg")

    await expect(
      form.getByText(/does not know if the copy is done/u),
    ).toBeVisible()
    expect(puts).toBe(1)
  })

  test("shows a changed source beside Copy and stays open", async ({
    api,
    page,
  }) => {
    copyBuckets(api)
    api.handle("PUT /proxy/s3/archive/copies/img-0003.jpg", () => ({
      status: 412,
      body: "<Error><Code>PreconditionFailed</Code><Message>At least one of the pre-conditions you specified did not hold</Message></Error>",
    }))

    const form = await copyTo(page, "archive", "copies/img-0003.jpg")

    await expect(
      form.getByText(/The object changed after this panel read it/u),
    ).toBeVisible()
    await expect(page).toHaveURL(/\/s3\/ls\/photos\?/u)
  })
})
