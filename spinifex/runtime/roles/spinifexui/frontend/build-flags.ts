import { mkdirSync, writeFileSync } from "node:fs"
import path from "node:path"

import { loadEnv } from "vite"

export const MIGRATION_FLAG = "VITE_FEATURE_AWS_MIGRATION"
export const PREVIEW_MARKER = "PREVIEW-BUILD"
export const STAMP_PATH = "node_modules/.spinifex-ui-build-flags"

// Reads the flag as Vite does for import.meta.env: the process environment,
// then the env files of the mode, so .env.development.local reaches only dev.
export function migrationFlagOn(mode: string, envDir: string): boolean {
  return loadEnv(mode, envDir, "VITE_")[MIGRATION_FLAG] === "true"
}

// A flag-on build goes to dist-preview/, which go:embed never reads, unless
// the cluster build asks for it in dist/.
export function buildOutDir(
  flagOn: boolean,
  env: Record<string, string | undefined>,
): string {
  return flagOn && env.SPINIFEXUI_PREVIEW_INTO_DIST !== "true"
    ? "dist-preview"
    : "dist"
}

function isEmbeddedDist(root: string, outDir: string): boolean {
  return path.resolve(root, outDir) === path.resolve(root, "dist")
}

// Checks Vite's resolved output path, so an --outDir override cannot put a
// preview into dist/ without the cluster build's opt-in.
export function checkOutDir(
  root: string,
  outDir: string,
  flagOn: boolean,
  env: Record<string, string | undefined>,
) {
  if (
    flagOn &&
    isEmbeddedDist(root, outDir) &&
    env.SPINIFEXUI_PREVIEW_INTO_DIST !== "true"
  ) {
    throw new Error(
      `${MIGRATION_FLAG}=true builds into dist-preview/; dist/ needs SPINIFEXUI_PREVIEW_INTO_DIST=true`,
    )
  }
}

// After a build into dist/: a flag-on build gets the marker first, then the
// stamp names the flag value that built it.
export function recordBuild(root: string, outDir: string, flagOn: boolean) {
  if (!isEmbeddedDist(root, outDir)) {
    return
  }

  if (flagOn) {
    writeFileSync(
      path.join(root, "dist", PREVIEW_MARKER),
      "This dist/ holds the Migrate from AWS preview. Do not commit or ship it.\n",
    )
  }

  const stamp = path.join(root, STAMP_PATH)

  mkdirSync(path.dirname(stamp), { recursive: true })
  writeFileSync(stamp, `aws_migration=${String(flagOn)}\n`)
}
