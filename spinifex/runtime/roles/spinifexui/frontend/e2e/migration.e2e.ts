import type { Page } from "@playwright/test"

import { expect, test } from "./console"

// The serving node's config, as the console reads it before it renders.
async function migrationSetting(page: Page, migrationEnabled: boolean) {
  await page.route("**/api/config", async (route) => {
    await route.fulfill({
      json: { region: "ap-southeast-2", ochreEnabled: false, migrationEnabled },
    })
  })
}

// Every request for the area's lazily loaded module, in dev or a build.
const AREA_PAGES = /area-pages/u

test.describe("Migrate from AWS run-time gate", () => {
  test("a node with migration off shows the not-enabled page and loads no migration code", async ({
    page,
  }) => {
    await migrationSetting(page, false)

    const requests: string[] = []

    page.on("request", (request) => {
      const target = request.headers()["x-amz-target"] ?? ""

      if (AREA_PAGES.test(request.url()) || target.includes("Migration")) {
        requests.push(request.url())
      }
    })

    await page.goto("/")
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await expect(
      page.getByRole("link", { name: /Migrate from AWS/u }),
    ).toHaveCount(0)

    await page.goto("/migrate/connect")
    await expect(page.getByTestId("migration-not-enabled")).toContainText(
      "Migration from AWS is not turned on for this cluster.",
    )
    await expect(page.getByTestId("beta-badge")).toHaveText("Beta")
    expect(requests).toStrictEqual([])
  })

  test("a node with migration on shows the nav entry with a Beta badge", async ({
    page,
  }) => {
    await migrationSetting(page, true)
    await page.goto("/")

    const entry = page.getByRole("listitem").filter({
      has: page.getByRole("link", { name: /Migrate from AWS/u }),
    })

    await expect(entry.getByTestId("beta-badge")).toHaveText("Beta")
  })

  test("a failed migration chunk leaves sign-in and the dashboard working", async ({
    page,
  }) => {
    await migrationSetting(page, true)
    await page.route(AREA_PAGES, async (route) => {
      await route.abort()
    })

    await page.goto("/")
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await expect(
      page.getByRole("link", { name: /Migrate from AWS/u }),
    ).toBeVisible()

    await page.addInitScript(() => {
      localStorage.removeItem("spinifex:v2:aws-session")
    })
    await page.goto("/login")
    await expect(page.getByLabel("Access Key ID")).toBeVisible()
  })
})
