import { QueryClient } from "@tanstack/react-query"
import { render, screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

const {
  mockEndHostedSession,
  mockExchangeForSession,
  mockHostedSignInEnabled,
  mockLoadHostedSession,
} = vi.hoisted(() => ({
  mockEndHostedSession: vi.fn(),
  mockExchangeForSession: vi.fn(),
  mockHostedSignInEnabled: vi.fn(),
  mockLoadHostedSession: vi.fn(),
}))

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return {
    ...(await mockRouter(importOriginal, { params: {} })),
    useRouter: () => ({ preloadRoute: vi.fn() }),
  }
})

vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQueryClient: () => ({ clear: vi.fn() }),
  // An activated cluster: the activation window has its own e2e coverage.
  useQuery: () => ({
    data: { mode: "off", state: "activated", reachable: true, emailMasked: "" },
    refetch: vi.fn(),
  }),
}))

vi.mock("@/lib/cluster-config", () => ({
  isHostedSignInEnabled: (): unknown => mockHostedSignInEnabled(),
}))

vi.mock("@/lib/hosted-session", () => ({
  endHostedSession: (): unknown => mockEndHostedSession(),
  loadHostedSession: (): unknown => mockLoadHostedSession(),
}))

vi.mock("@/lib/sts", () => ({
  exchangeForSession: (...args: unknown[]): unknown =>
    mockExchangeForSession(...args),
}))

async function renderLogin() {
  const { Route } = await import("./login")
  const Page = Route.options.component

  if (!Page) {
    throw new Error("route has no component")
  }

  // The router plugin code-splits route components, so load it before render.
  await Page.preload?.()

  return render(<Page />)
}

async function submitKeys() {
  const user = userEvent.setup()
  await user.type(
    screen.getByLabelText("Access Key ID"),
    "AKIAEXAMPLEKEY000001",
  )
  await user.type(screen.getByLabelText("Secret Access Key"), "example-secret")
  await user.click(screen.getByRole("button", { name: "Sign In" }))
}

// Runs the login guard as the router does after the SSO return redirect.
async function returnFromSSO() {
  const { Route } = await import("./login")
  const queryClient = new QueryClient()
  const clear = vi.spyOn(queryClient, "clear")

  try {
    // @ts-expect-error -- the guard reads only search and the query client.
    await Route.options.beforeLoad?.({
      search: { signin: "sso", handoff: undefined },
      context: { queryClient },
    })
  } catch (error) {
    return { outcome: error, clear }
  }

  return { outcome: undefined, clear }
}

describe("LoginPage", () => {
  beforeEach(() => {
    mockEndHostedSession.mockReset()
    mockExchangeForSession.mockReset()
  })

  it("shows only the key form when hosted sign-in is off", async () => {
    mockHostedSignInEnabled.mockReturnValue(false)

    await renderLogin()

    expect(screen.getByLabelText("Access Key ID")).toBeInTheDocument()
    expect(screen.queryByText("Continue with SSO")).toBeNull()
  })

  it("offers SSO through the existing start route when hosted sign-in is on", async () => {
    mockHostedSignInEnabled.mockReturnValue(true)

    await renderLogin()

    expect(screen.getByLabelText("Access Key ID")).toBeInTheDocument()
    expect(
      screen.getByRole("link", { name: "Continue with SSO" }),
    ).toHaveAttribute("href", "/auth/oidc/start")
  })

  it("does not exchange keys while a hosted session cannot be ended", async () => {
    mockHostedSignInEnabled.mockReturnValue(true)
    mockEndHostedSession.mockResolvedValue(false)

    await renderLogin()
    await submitKeys()

    expect(mockEndHostedSession).toHaveBeenCalledOnce()
    expect(mockExchangeForSession).not.toHaveBeenCalled()
    expect(
      screen.getByText(/Could not end the SSO session in this browser/),
    ).toBeInTheDocument()
  })

  it("ends the hosted session before it exchanges keys", async () => {
    mockHostedSignInEnabled.mockReturnValue(true)
    mockEndHostedSession.mockResolvedValue(true)
    mockExchangeForSession.mockRejectedValue(new Error("invalid"))

    await renderLogin()
    await submitKeys()

    expect(mockEndHostedSession.mock.invocationCallOrder[0]).toBeLessThan(
      mockExchangeForSession.mock.invocationCallOrder[0] ?? 0,
    )
  })

  it("keeps the legacy key path when hosted sign-in is off", async () => {
    mockHostedSignInEnabled.mockReturnValue(false)
    mockExchangeForSession.mockRejectedValue(new Error("invalid"))

    await renderLogin()
    await submitKeys()

    expect(mockEndHostedSession).not.toHaveBeenCalled()
    expect(mockExchangeForSession).toHaveBeenCalledOnce()
  })

  describe("return from SSO", () => {
    const keys = {
      accessKeyId: "ASIAEXAMPLEKEY000001",
      secretAccessKey: "example-secret",
      sessionToken: "example-token",
      expiration: "2099-01-01T00:00:00Z",
    }

    it("drops an access-key session when the new SSO session is live", async () => {
      const auth = await import("@/lib/auth")
      auth.setSessionCredentials(keys)
      mockHostedSignInEnabled.mockReturnValue(true)
      mockLoadHostedSession.mockResolvedValue({ account: "000000000001" })

      const { outcome, clear } = await returnFromSSO()

      expect(outcome).toMatchObject({ options: { to: "/" } })
      expect(auth.getCredentials()).toBeNull()
      expect(clear).toHaveBeenCalledOnce()
    })

    it("keeps an access-key session when no SSO session exists", async () => {
      const auth = await import("@/lib/auth")
      auth.setSessionCredentials(keys)
      mockHostedSignInEnabled.mockReturnValue(true)
      mockLoadHostedSession.mockResolvedValue(null)

      const { outcome, clear } = await returnFromSSO()

      expect(outcome).toMatchObject({ options: { to: "/login" } })
      expect(auth.getCredentials()).toStrictEqual(keys)
      expect(clear).not.toHaveBeenCalled()
      auth.clearCredentials()
    })
  })
})
