import { expect, json, test } from "./console"

test.describe("ECS sections", () => {
  test("marks the open section and moves between them", async ({
    api,
    page,
  }) => {
    api.handle("ListClusters", () => json({ clusterArns: [] }))
    api.handle("ListTaskDefinitions", () => json({ taskDefinitionArns: [] }))
    await page.goto("/ecs/list-clusters")

    const sections = page.getByRole("navigation", { name: "ECS sections" })
    await expect(
      sections.getByRole("link", { name: "Clusters" }),
    ).toHaveAttribute("aria-current", "page")

    await sections.getByRole("link", { name: "Task definitions" }).click()

    await expect(page).toHaveURL(/\/ecs\/task-definitions$/u)
    await expect(
      sections.getByRole("link", { name: "Task definitions" }),
    ).toHaveAttribute("aria-current", "page")
    await expect(
      sections.getByRole("link", { name: "Clusters" }),
    ).not.toHaveAttribute("aria-current")
  })
})
