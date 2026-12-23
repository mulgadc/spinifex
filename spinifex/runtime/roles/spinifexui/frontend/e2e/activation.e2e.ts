import type { Page } from "@playwright/test"
import { z } from "zod"

import {
  ACTIVATED,
  expect,
  json,
  stsIdentity,
  test,
  UPDATE_STATUS,
} from "./console"

type Status = typeof ACTIVATED

const postSchema = z.object({
  action: z.string(),
  code: z.string().optional(),
  email: z.string().optional(),
})

type Post = z.infer<typeof postSchema>

function parseBody(raw: string | null): Post {
  return postSchema.parse(JSON.parse(raw ?? "{}"))
}

const PENDING: Status = { ...ACTIVATED, state: "pending" }

// Serves the activation route. Each POST is recorded, and `after` gives the
// state that the next GET returns once the POST is accepted.
async function serveActivation(
  page: Page,
  initial: Status,
  onPost: (body: Post) => {
    status: number
    error?: string
    next?: Status
  } = () => ({ status: 200 }),
): Promise<Post[]> {
  const posts: Post[] = []
  let current = initial
  await page.route("**/activation", async (route) => {
    const req = route.request()
    if (req.method() === "POST") {
      const body = parseBody(req.postData())
      posts.push(body)
      const r = onPost(body)
      if (r.next) {
        current = r.next
      }
      await route.fulfill(
        r.status === 200
          ? { json: { ok: true } }
          : { status: r.status, json: { error: r.error ?? "" } },
      )

      return
    }
    await route.fulfill({ json: current })
  })

  return posts
}

async function signOut(page: Page): Promise<void> {
  await page.addInitScript(() => {
    localStorage.removeItem("spinifex:v2:aws-session")
  })
}

const card = (page: Page) => page.getByTestId("activation-card")

// One poll interval and margin.
const SLOW = { timeout: 12_000 }

test.describe("cluster activation", () => {
  test("blocks sign-in until the code is accepted, then opens the form", async ({
    page,
  }) => {
    await signOut(page)
    const posts = await serveActivation(page, PENDING, (b) =>
      b.code === "123456"
        ? { status: 200, next: ACTIVATED }
        : { status: 400, error: "That code is not correct or has expired." },
    )
    await page.goto("/login")

    await expect(card(page)).toBeVisible()
    await expect(card(page)).toContainText("op***@example.com")
    await expect(page.locator("#accessKeyId")).toHaveCount(0)
    await expect(page).toHaveScreenshot("activation-pending.png")

    await page.fill("#activationCode", "999999")
    await page.getByRole("button", { name: "Activate" }).click()
    await expect(card(page)).toContainText("not correct or has expired")

    await page.fill("#activationCode", "123456")
    await page.getByRole("button", { name: "Activate" }).click()
    await expect(page.locator("#accessKeyId")).toBeVisible()
    expect(posts.map((p) => p.action)).toEqual(["code", "code"])
  })

  test("opens the form with no prompt when the link was clicked earlier", async ({
    page,
  }) => {
    await signOut(page)
    await serveActivation(page, ACTIVATED)
    await page.goto("/login")

    await expect(page.locator("#accessKeyId")).toBeVisible()
    await expect(card(page)).toHaveCount(0)
  })

  test("opens by itself when activation happens elsewhere", async ({
    page,
  }) => {
    await signOut(page)
    let status = PENDING
    await page.route("**/activation", async (route) => {
      await route.fulfill({ json: status })
    })
    await page.goto("/login")
    await expect(card(page)).toBeVisible()

    status = ACTIVATED
    await expect(page.locator("#accessKeyId")).toBeVisible({ timeout: 12_000 })
  })

  test("asks for an email when none is set, then waits for the code", async ({
    page,
  }) => {
    await signOut(page)
    const posts = await serveActivation(
      page,
      { ...PENDING, state: "no-email", emailMasked: "" },
      () => ({
        status: 200,
        next: { ...PENDING, emailMasked: "se***@example.com" },
      }),
    )
    await page.goto("/login")

    await page.fill("#activationEmail", "security@example.com")
    await page.getByRole("button", { name: "Send activation code" }).click()
    await expect(page.locator("#activationCode")).toBeVisible()
    await expect(card(page)).toContainText("se***@example.com")
    expect(posts).toEqual([{ action: "email", email: "security@example.com" }])
  })

  test("resends the code and reports the rate limit", async ({ page }) => {
    await signOut(page)
    let sent = 0
    await serveActivation(page, PENDING, () =>
      (sent += 1) === 1 ? { status: 200 } : { status: 429 },
    )
    await page.goto("/login")

    await page.getByRole("button", { name: "Resend code" }).click()
    await expect(card(page)).toContainText("A new code is on its way.")
    await page.getByRole("button", { name: "Resend code" }).click()
    await expect(card(page)).toContainText("Too many attempts")
  })

  test("stays blocked and says so when the service cannot be reached", async ({
    page,
  }) => {
    await signOut(page)
    await serveActivation(page, { ...PENDING, reachable: false })
    await page.goto("/login")

    await expect(card(page)).toContainText(
      "Cannot reach the activation service",
    )
    await expect(page.locator("#accessKeyId")).toHaveCount(0)
  })

  test("keeps sign-in shut while the gateway cannot answer, then opens", async ({
    page,
  }) => {
    await signOut(page)
    let answer = 503
    await page.route("**/activation", async (route) => {
      await (answer === 503
        ? route.fulfill({ status: 503, json: { error: "not ready" } })
        : route.fulfill({ json: ACTIVATED }))
    })
    await page.goto("/login")

    await expect(page.getByTestId("activation-checking")).toBeVisible()
    await expect(page.locator("#accessKeyId")).toHaveCount(0)

    answer = 200
    await expect(page.locator("#accessKeyId")).toBeVisible(SLOW)
  })

  test("keeps a stored session out while the gateway cannot answer", async ({
    page,
  }) => {
    await page.route("**/activation", async (route) => {
      await route.fulfill({ status: 503, json: { error: "not ready" } })
    })
    await page.goto("/")

    await expect(page).toHaveURL(/\/login/)
    await expect(page.getByTestId("activation-checking")).toBeVisible()
  })

  test("shows activation, not the signup handoff, on a pending cluster", async ({
    page,
  }) => {
    await signOut(page)
    await serveActivation(page, PENDING)
    await page.goto("/login?handoff=1")

    await expect(card(page)).toBeVisible()
    await expect(page.getByText("Signing you in")).toHaveCount(0)
  })

  test("sends a stored session back to the activation window", async ({
    page,
  }) => {
    await serveActivation(page, PENDING)
    await page.goto("/")

    await expect(page).toHaveURL(/\/login/)
    await expect(card(page)).toBeVisible()
  })
})

test.describe("update banner", () => {
  test("shows the admin account a newer release on every load", async ({
    page,
    api,
  }) => {
    api.handle("GetUpdateStatus", () => json(UPDATE_STATUS))
    await page.goto("/")

    const banner = page.getByTestId("update-banner")
    await expect(banner).toContainText("Spinifex v1.24.0 is available.")
    await expect(banner.getByRole("link")).toHaveAttribute(
      "href",
      UPDATE_STATUS.changelogUrl,
    )
    await expect(page).toHaveScreenshot("update-banner.png")

    await banner.getByRole("button", { name: "Close" }).click()
    await expect(banner).toHaveCount(0)
    await page.reload()
    await expect(page.getByTestId("update-banner")).toBeVisible()
  })

  test("never shows a tenant account the banner or asks for it", async ({
    page,
    api,
  }) => {
    let asked = false
    api.handle("GetCallerIdentity", stsIdentity("000000000042"))
    api.handle("GetUpdateStatus", () => {
      asked = true

      return json(UPDATE_STATUS)
    })
    await page.goto("/")

    await expect(page.getByRole("main")).toBeVisible()
    await expect(page.getByTestId("update-banner")).toHaveCount(0)
    expect(asked).toBe(false)
  })
})
