import { existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs"
import { mkdir, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import path from "node:path"

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import {
  buildOutDir,
  MIGRATION_FLAG,
  migrationFlagOn,
  PREVIEW_MARKER,
  recordBuild,
  STAMP_PATH,
} from "./build-flags"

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

  describe("recordBuild", () => {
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
})
