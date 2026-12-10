// Drives the real routeTree: a row opens its panel while the panel's calls are
// held, so a call that waits for another, or a navigation that waits for the
// panel's data, shows here.
import { QueryClientProvider } from "@tanstack/react-query"
import {
  createMemoryHistory,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router"
import { render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

interface SdkCommand {
  readonly constructor: { name: string }
}

const mockSend = vi.hoisted(() =>
  vi.fn<(command: SdkCommand) => Promise<unknown>>(),
)

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

// The route tree also makes console-only calls. Refuse them, as for a session
// without the grant, so nothing leaves the test.
vi.mock("@/lib/signed-fetch", () => ({
  signedFetch: vi.fn().mockRejectedValue(new Error("not authorized")),
  signedAdminFetch: vi.fn().mockRejectedValue(new Error("not authorized")),
}))

vi.mock("@/lib/auth", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/auth")>()

  return {
    ...actual,
    getCredentials: () => ({
      accessKeyId: "test",
      secretAccessKey: "test",
      sessionToken: "test",
      expiration: "2099-01-01T00:00:00Z",
    }),
  }
})

import { ThemeProvider } from "@/components/theme-provider"
import { SidebarProvider } from "@/components/ui/sidebar"
import { adminVersionQueryOptions } from "@/queries/admin"
import { callerIdentityQueryOptions } from "@/queries/sts"
import { createTestQueryClient } from "@/test/render"

import { routeTree } from "../../../../routeTree.gen"

const NAME = "web"
const CREATED = new Date("2026-01-01T00:00:00Z")

interface Case {
  name: string
  path: string
  panel: string
  list: string
  listReply: object
  detail: string[]
  later: string[]
}

const CASES: Case[] = [
  {
    name: "users",
    path: "/iam/list-users",
    panel: "User details",
    list: "ListUsersCommand",
    listReply: { Users: [{ UserName: NAME, CreateDate: CREATED }] },
    // Only the Settings tab reads these.
    later: ["GetUserCommand", "ListAccessKeysCommand"],
    detail: [
      "ListAttachedUserPoliciesCommand",
      "ListPoliciesCommand",
      "ListGroupsForUserCommand",
      "ListUserPoliciesCommand",
    ],
  },
  {
    name: "roles",
    later: [],
    path: "/iam/list-roles",
    panel: "Role details",
    list: "ListRolesCommand",
    listReply: { Roles: [{ RoleName: NAME, CreateDate: CREATED }] },
    detail: [
      "GetRoleCommand",
      "ListAttachedRolePoliciesCommand",
      "ListInstanceProfilesForRoleCommand",
      "ListPoliciesCommand",
      "ListRolePoliciesCommand",
    ],
  },
  {
    name: "groups",
    later: [],
    path: "/iam/list-groups",
    panel: "Group details",
    list: "ListGroupsCommand",
    listReply: { Groups: [{ GroupName: NAME, CreateDate: CREATED }] },
    detail: [
      "GetGroupCommand",
      "ListAttachedGroupPoliciesCommand",
      "ListPoliciesCommand",
      "ListUsersCommand",
      "ListGroupPoliciesCommand",
    ],
  },
  {
    name: "instance profiles",
    later: [],
    path: "/iam/list-instance-profiles",
    panel: "Instance profile details",
    list: "ListInstanceProfilesCommand",
    listReply: {
      InstanceProfiles: [
        { InstanceProfileName: NAME, CreateDate: CREATED, Roles: [] },
      ],
    },
    detail: ["GetInstanceProfileCommand", "ListRolesCommand"],
  },
]

function sentCommands(): string[] {
  return mockSend.mock.calls.map(([command]) => command.constructor.name)
}

function renderAppAt(path: string) {
  const queryClient = createTestQueryClient()

  // The shell reads the caller's identity and version. Seeded, they are final
  // at first render, so no update lands after the test outside act.
  queryClient.setQueryData(callerIdentityQueryOptions.queryKey, {
    $metadata: {},
    Account: "000000000001",
    Arn: "arn:aws:iam::000000000001:user/test",
  })
  queryClient.setQueryData(adminVersionQueryOptions.queryKey, {
    version: "test",
    commit: "test",
    os: "linux",
    arch: "amd64",
    license: "test",
  })

  const router = createRouter({
    routeTree,
    context: { queryClient },
    history: createMemoryHistory({ initialEntries: [path] }),
  })

  render(
    <ThemeProvider defaultTheme="dark" storageKey="spinifex-ui-theme">
      <QueryClientProvider client={queryClient}>
        <SidebarProvider>
          <RouterProvider router={router} />
        </SidebarProvider>
      </QueryClientProvider>
    </ThemeProvider>,
  )
}

describe.each(CASES)(
  "IAM $name list",
  ({ path, panel, list, listReply, detail, later }) => {
    beforeEach(() => {
      mockSend.mockReset()
      // The list answers. The panel's calls never do.
      mockSend.mockImplementation(async (command) => {
        if (command.constructor.name === list) {
          return listReply
        }

        // oxlint-disable-next-line promise/avoid-new -- a call that never answers
        return await new Promise(() => {})
      })
    })

    it("opens a row's panel and sends all its calls before any answers", async () => {
      const user = userEvent.setup()
      renderAppAt(path)

      await user.click(await screen.findByRole("link", { name: NAME }))

      await expect(
        screen.findByRole("region", { name: panel }),
      ).resolves.toBeInTheDocument()
      await waitFor(() => {
        expect(sentCommands()).toStrictEqual(expect.arrayContaining(detail))
      })
      expect(
        sentCommands().filter((name) => later.includes(name)),
      ).toStrictEqual([])
    })

    it("sends none of the panel's calls with no panel open", async () => {
      renderAppAt(path)

      await screen.findByRole("link", { name: NAME })

      expect(sentCommands()).toContain(list)
      expect(
        sentCommands().filter(
          (name) => detail.includes(name) || later.includes(name),
        ),
      ).toStrictEqual([])
    })
  },
)
