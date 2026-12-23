import { type QueryClient, queryOptions } from "@tanstack/react-query"
import { z } from "zod"

// Cluster activation state, read before sign-in from the gateway's public
// activation route. The console is blocked until the admin email is confirmed.

const statusSchema = z.object({
  mode: z.enum(["required", "off"]),
  state: z.enum(["no-email", "pending", "activated"]),
  reachable: z.boolean(),
  emailMasked: z.string(),
})

export type ActivationStatus = z.infer<typeof statusSchema>

const errorSchema = z.object({ error: z.string().optional() })

export type ActivationAction =
  | { action: "code"; code: string }
  | { action: "resend" }
  | { action: "email"; email: string }

export interface ActionResult {
  ok: boolean
  error?: string
}

export const ACTIVATION_PATH = "/activation"
export const POLL_MS = 5000

// Sign-in opens only on an explicit answer; an error or no answer keeps it shut.
export function isOpen(s: ActivationStatus | null | undefined): boolean {
  return (
    s !== undefined &&
    s !== null &&
    (s.mode === "off" || s.state === "activated")
  )
}

export function isBlocked(s: ActivationStatus | null | undefined): boolean {
  return (
    s !== undefined &&
    s !== null &&
    s.mode === "required" &&
    s.state !== "activated"
  )
}

const MOCK_KEY = "spinifex:dev:activation"
const MOCK_EMAIL = "op***@example.com"

const MOCKS = {
  "no-email": {
    mode: "required",
    state: "no-email",
    reachable: true,
    emailMasked: "",
  },
  pending: {
    mode: "required",
    state: "pending",
    reachable: true,
    emailMasked: MOCK_EMAIL,
  },
  unreachable: {
    mode: "required",
    state: "pending",
    reachable: false,
    emailMasked: MOCK_EMAIL,
  },
  activated: {
    mode: "required",
    state: "activated",
    reachable: true,
    emailMasked: MOCK_EMAIL,
  },
} satisfies Record<string, ActivationStatus>

// In dev only, ?activation=<state> walks the states with no gateway.
function devMock(): ActivationStatus | null {
  if (!import.meta.env.DEV) {
    return null
  }
  const url = new URL(window.location.href)
  const param = url.searchParams.get("activation")
  if (param) {
    sessionStorage.setItem(MOCK_KEY, param)
    url.searchParams.delete("activation")
    window.history.replaceState(window.history.state, "", url)
  }
  const key = sessionStorage.getItem(MOCK_KEY)
  if (!key) {
    return null
  }

  return (
    new Map<string, ActivationStatus>(Object.entries(MOCKS)).get(key) ??
    MOCKS.pending
  )
}

function devMockAction(a: ActivationAction): ActionResult | null {
  if (devMock() === null) {
    return null
  }
  if (a.action === "code") {
    if (a.code !== "000000") {
      return { ok: false, error: "That code is not correct or has expired." }
    }
    sessionStorage.setItem(MOCK_KEY, "activated")
  }
  if (a.action === "email") {
    sessionStorage.setItem(MOCK_KEY, "pending")
  }

  return { ok: true }
}

export async function fetchActivation(): Promise<ActivationStatus> {
  const mock = devMock()
  if (mock) {
    return mock
  }
  const res = await fetch(ACTIVATION_PATH, { cache: "no-store" })
  if (!res.ok) {
    throw new Error(`activation status: HTTP ${res.status}`)
  }

  return statusSchema.parse(await res.json())
}

export async function postActivation(
  a: ActivationAction,
): Promise<ActionResult> {
  const mock = devMockAction(a)
  if (mock) {
    return mock
  }
  const res = await fetch(ACTIVATION_PATH, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(a),
  })
  if (res.ok) {
    return { ok: true }
  }
  if (res.status === 429) {
    return {
      ok: false,
      error: "Too many attempts. Wait a minute and try again.",
    }
  }
  const parsed = errorSchema.safeParse(await res.json().catch(() => ({})))

  return {
    ok: false,
    error: parsed.data?.error ?? "The request failed. Try again.",
  }
}

export const activationQueryOptions = queryOptions({
  queryKey: ["activation"],
  queryFn: fetchActivation,
  refetchInterval: (q) => (isOpen(q.state.data) ? false : POLL_MS),
  retry: true,
})

// Reads the state for a route guard; null when the gateway gives no answer.
export async function readActivation(
  qc: QueryClient,
): Promise<ActivationStatus | null> {
  try {
    return await qc.query({ ...activationQueryOptions, retry: false })
  } catch {
    return null
  }
}
