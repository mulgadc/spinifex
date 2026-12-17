import type { Page } from "@playwright/test"

import { type ConsoleApi, expect, json, test } from "./console"

const GUARDRAIL_ID = "gr-e2e0001"

// A draft whose stored policy Ochre cannot apply, as GetGuardrail returns it.
const FAILED_DRAFT = {
  name: "support-bot",
  guardrailId: GUARDRAIL_ID,
  guardrailArn: `arn:aws:bedrock:ap-southeast-2:000000000001:guardrail/${GUARDRAIL_ID}`,
  version: "DRAFT",
  status: "FAILED",
  description: "Masks contact details",
  blockedInputMessaging: "Sorry, I cannot answer that.",
  blockedOutputsMessaging: "Sorry, I cannot answer that.",
  wordPolicy: { words: [{ text: "internal only" }] },
  sensitiveInformationPolicy: {
    piiEntities: [{ type: "EMAIL", action: "ANONYMIZE" }],
  },
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-02T00:00:00Z",
}

// The bedrock area is shown only when the serving node enables Ochre.
async function ochreEnabled(page: Page) {
  await page.route("**/api/config", async (route) => {
    await route.fulfill({
      json: { region: "ap-southeast-2", ochreEnabled: true },
    })
  })
}

function guardrails(api: ConsoleApi) {
  api.handle("GET /proxy/awsgw/guardrails", () => json({ guardrails: [] }))
  api.handle(`GET /proxy/awsgw/guardrails/${GUARDRAIL_ID}`, () =>
    json(FAILED_DRAFT),
  )
}

test.describe("guardrails", () => {
  test.beforeEach(async ({ api, page }) => {
    await ochreEnabled(page)
    guardrails(api)
    await page.setViewportSize({ width: 1280, height: 1800 })
  })

  test("the create form offers only the filters Ochre applies", async ({
    page,
  }) => {
    await page.goto("/bedrock/list-guardrails?create=true")
    await page.getByRole("button", { name: "Add PII entity" }).click()

    await expect(page.getByText("Sensitive information")).toBeVisible()
    await expect(page.getByText(/content filter/iu)).toHaveCount(0)
    await expect(page.getByText(/grounding/iu)).toHaveCount(0)
    await expect(page.getByText(/kms key/iu)).toHaveCount(0)

    await page.getByRole("combobox", { name: "PII type" }).click()
    const types = page.getByRole("option")
    await expect(types.first()).toBeVisible()
    await expect(page.getByRole("option", { name: "NAME" })).toHaveCount(0)
    await page.keyboard.press("Escape")

    await expect(page).toHaveScreenshot("guardrail-create-form.png", {
      fullPage: true,
    })
  })

  test("editing a failed draft states that saving replaces it", async ({
    page,
  }) => {
    await page.goto(`/bedrock/list-guardrails/${GUARDRAIL_ID}/edit`)

    await expect(page.getByRole("alert")).toContainText(
      "Ochre cannot apply this draft",
    )
    await expect(
      page.getByRole("button", { name: "Replace Draft Configuration" }),
    ).toBeVisible()

    await expect(page).toHaveScreenshot("guardrail-edit-failed-draft.png", {
      fullPage: true,
    })
  })
})
