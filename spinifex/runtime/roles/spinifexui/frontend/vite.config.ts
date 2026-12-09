/// <reference types="vitest/config" />
import { readFileSync } from "node:fs"
import path from "node:path"
import { fileURLToPath, URL } from "node:url"

import tailwindcss from "@tailwindcss/vite"
import { tanstackRouter } from "@tanstack/router-plugin/vite"
import basicSsl from "@vitejs/plugin-basic-ssl"
import react from "@vitejs/plugin-react"
import { cn as cnTables } from "cn/vite"
import { createLogger, defineConfig, type Plugin } from "vite"

import {
  buildOutDir,
  checkOutDir,
  migrationFlagOn,
  recordBuild,
} from "./build-flags.ts"

// React Compiler emits a Todo diagnostic per function it cannot compile. Those
// are its own unimplemented syntax, not defects here, and they bury the build
// output. Other compiler diagnostics still surface.
const logger = createLogger()
const warn = logger.warn.bind(logger)

logger.warn = (msg, options) => {
  if (msg.includes("react-compiler(Todo)")) {
    return
  }

  warn(msg, options)
}

// /api, /proxy and /branding are served by the Go console, so dev forwards
// them there. Its certificate is signed by the cluster CA, which Node does not
// trust by default.
const clusterCaPath = process.env.SPINIFEX_CA ?? "/etc/spinifex/ca.pem"

// A build or test run needs no CA. Without one the proxy still verifies, and
// /api fails with "unable to verify" rather than trusting the console blindly.
function readClusterCa(): string | undefined {
  try {
    return readFileSync(clusterCaPath, "utf-8")
  } catch {
    return undefined
  }
}

const clusterCa = readClusterCa()

const consoleProxy = {
  target: "https://localhost:3000",
  ...(clusterCa !== undefined && { ca: clusterCa }),
}

const envDir = "../"

// Refuses a preview into dist/ without the opt-in, and records which flag
// value built dist/ for the cluster build's rebuild check.
function buildFlagsStamp(flagOn: boolean): Plugin {
  const root = fileURLToPath(new URL(".", import.meta.url))
  let outDir = "dist"

  return {
    name: "spinifex-build-flags",
    apply: "build",
    configResolved(config) {
      outDir = path.resolve(config.root, config.build.outDir)
      checkOutDir(root, outDir, flagOn, process.env)
    },
    closeBundle() {
      recordBuild(root, outDir, flagOn)
    },
  }
}

export default defineConfig(({ mode }) => {
  const flagOn = migrationFlagOn(mode, envDir)
  const outDir = buildOutDir(flagOn, process.env)

  return {
    customLogger: logger,
    envDir,
    server: {
      proxy: { "^/(?:api|proxy|branding)/": consoleProxy },
    },
    build: {
      target: "es2023",
      chunkSizeWarningLimit: 1500,
      outDir,
    },
    plugins: [
      basicSsl(),
      buildFlagsStamp(flagOn),
      tanstackRouter({
        target: "react",
        autoCodeSplitting: true,
        routeFileIgnorePattern: "\\.test\\.(ts|tsx)$",
      }),
      react({ compiler: mode !== "test" }),
      tailwindcss(),
      // Compiles merge tables for only the classes we use, into src/lib.
      cnTables({
        content: ["src/**/*.{ts,tsx}"],
        out: "src/lib/cn-tables.gen.ts",
      }),
    ],
    resolve: {
      alias: {
        "@": fileURLToPath(new URL("src", import.meta.url)),
        // class-variance-authority imports clsx; cn exports a drop-in clsx.
        clsx: "cn",
      },
    },
    test: {
      globals: true,
      environment: "happy-dom",
      environmentOptions: {
        happyDOM: { settings: { handleDisabledFileLoadingAsSuccess: true } },
      },
      setupFiles: ["./vitest.vm-globals.ts", "./src/test/setup.ts"],
      clearMocks: true,
      pool: "vmThreads",
      coverage: {
        include: ["src/**/*.{ts,tsx}"],
        exclude: [
          "src/components/ui/**",
          "src/layouts/**",
          "src/routes/*.{ts,tsx}",
          "src/routes/**/!(-components)/*.{ts,tsx}",
          "src/test/**",
          "src/**/*.test.*",
          "src/main.tsx",
          "src/routeTree.gen.ts",
        ],
        thresholds: {
          lines: 70,
        },
      },
    },
  }
})
