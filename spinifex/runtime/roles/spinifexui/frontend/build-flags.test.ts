import { existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs"
import { mkdir, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import path from "node:path"

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import {
  buildOutDir,
  checkOutDir,
  MIGRATION_FLAG,
  migrationFlagOn,
  PREVIEW_MARKER,
  recordBuild,
  STAMP_PATH,
} from "./build-flags"
import { MIGRATION_BUNDLE_MARKER } from "./src/lib/migration/flow"

let dir = ""

describe("build flags", () => {
  beforeEach(() => {
    dir = mkdtempSync(path.join(tmpdir(), "spinifex-ui-flags-"))
    vi.stubEnv(MIGRATION_FLAG, undefined)
  })

  afterEach(async () => {
    vi.unstubAllEnvs()
    await rm(dir, { recursive: true, force: true })
  })

  describe("migrationFlagOn", () => {
    it("is off with no variable and no env file", () => {
      expect(migrationFlagOn("production", dir)).toBeFalsy()
    })

    it("reads .env.development.local in dev and not in a build", () => {
      writeFileSync(
        path.join(dir, ".env.development.local"),
        `${MIGRATION_FLAG}=true\n`,
      )

      expect(migrationFlagOn("development", dir)).toBeTruthy()
      expect(migrationFlagOn("production", dir)).toBeFalsy()
    })

    it("is on in a build when the variable is set", () => {
      vi.stubEnv(MIGRATION_FLAG, "true")

      expect(migrationFlagOn("production", dir)).toBeTruthy()
    })
  })

  describe("buildOutDir", () => {
    it("keeps a flag-on build out of the embedded dist/", () => {
      expect(buildOutDir(false, {})).toBe("dist")
      expect(buildOutDir(true, {})).toBe("dist-preview")
      expect(buildOutDir(true, { SPINIFEXUI_PREVIEW_INTO_DIST: "true" })).toBe(
        "dist",
      )
    })
  })

  describe("checkOutDir", () => {
    it.each(["dist", "./dist/", "absolute"])(
      "refuses a preview into dist/ named %s without the opt-in",
      (outDir) => {
        const target = outDir === "absolute" ? path.join(dir, "dist") : outDir

        expect(() => {
          checkOutDir(dir, target, true, {})
        }).toThrow(/SPINIFEXUI_PREVIEW_INTO_DIST/u)
      },
    )

    it("allows dist/ for a default build or with the opt-in", () => {
      expect(() => {
        checkOutDir(dir, "dist", false, {})
        checkOutDir(dir, "dist", true, { SPINIFEXUI_PREVIEW_INTO_DIST: "true" })
        checkOutDir(dir, "dist-preview", true, {})
      }).not.toThrow()
    })
  })

  describe("recordBuild", () => {
    it("marks a preview dist/ named by its absolute path", async () => {
      await mkdir(path.join(dir, "dist"))

      recordBuild(dir, path.join(dir, "dist"), true)

      expect(existsSync(path.join(dir, "dist", PREVIEW_MARKER))).toBeTruthy()
    })

    it("stamps the flag value and marks a preview dist/", async () => {
      await mkdir(path.join(dir, "dist"))

      recordBuild(dir, "dist", true)

      expect(readFileSync(path.join(dir, STAMP_PATH), "utf-8")).toBe(
        "aws_migration=true\n",
      )
      expect(existsSync(path.join(dir, "dist", PREVIEW_MARKER))).toBeTruthy()
    })

    it("stamps a default build without a marker", async () => {
      await mkdir(path.join(dir, "dist"))

      recordBuild(dir, "dist", false)

      expect(readFileSync(path.join(dir, STAMP_PATH), "utf-8")).toBe(
        "aws_migration=false\n",
      )
      expect(existsSync(path.join(dir, "dist", PREVIEW_MARKER))).toBeFalsy()
    })

    it("leaves the stamp alone for a build into dist-preview/", () => {
      recordBuild(dir, "dist-preview", true)

      expect(existsSync(path.join(dir, STAMP_PATH))).toBeFalsy()
    })
  })

  it("guards spx with the string that only a preview bundle holds", () => {
    const guard = readFileSync(
      path.join(
        import.meta.dirname,
        "../../../../../scripts/check-ui-preview.sh",
      ),
      "utf-8",
    )

    expect(guard).toContain(`SENTINEL=${MIGRATION_BUNDLE_MARKER}\n`)
  })
})
