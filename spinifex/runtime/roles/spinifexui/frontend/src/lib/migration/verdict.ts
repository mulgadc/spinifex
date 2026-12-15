import type { Verdict } from "./types"

export function isVerdictReady(verdict: Verdict | undefined): boolean {
  return verdict === "ready" || verdict === "ready-with-differences"
}
