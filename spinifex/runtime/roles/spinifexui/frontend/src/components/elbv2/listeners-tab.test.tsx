import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { render, screen, waitFor, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { type ReactNode, Suspense } from "react"
import { afterEach, describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() => vi.fn())

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

import { ListenersTab } from "./listeners-tab"

const LB_ARN = "arn:aws:elasticloadbalancing:lb/app/foo/abc"
const TG_ARN_A = "arn:aws:elasticloadbalancing:tg/app/a/aaa"
const TG_ARN_B = "arn:aws:elasticloadbalancing:tg/app/b/bbb"
const GWY_ARN = "arn:aws:elasticloadbalancing:loadbalancer/gwy/insp/abc"
const GWY_LISTENER_ARN =
  "arn:aws:elasticloadbalancing:listener/gwy/insp/abc/7c1e9a4b"

function createWrapper(queryClient: QueryClient) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
  }
}

function seedClient(opts: {
  listeners?: unknown
  targetGroups?: unknown
  certificates?: unknown
  sslPolicies?: unknown
}): QueryClient {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
        staleTime: Number.POSITIVE_INFINITY,
        refetchOnMount: false,
      },
      mutations: { retry: false },
    },
  })

  queryClient.setQueryData(
    ["elbv2", "listeners", LB_ARN],
    opts.listeners ?? { Listeners: [] },
  )
  queryClient.setQueryData(
    ["elbv2", "targetGroups"],
    opts.targetGroups ?? { TargetGroups: [] },
  )
  queryClient.setQueryData(
    ["acm", "certificates"],
    opts.certificates ?? { CertificateSummaryList: [] },
  )
  queryClient.setQueryData(
    ["elbv2", "sslPolicies"],
    opts.sslPolicies ?? { SslPolicies: [] },
  )

  return queryClient
}

describe("ListenersTab", () => {
  afterEach(() => {
    mockSend.mockReset()
  })

  it("requests its listeners and catalogues together", async () => {
    // The calls never answer: a call that waits for another is never sent.
    // oxlint-disable-next-line promise/avoid-new -- a call that never answers
    mockSend.mockImplementation(async () => await new Promise(() => {}))

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    render(
      <Suspense fallback="Loading">
        <ListenersTab
          lbType="application"
          loadBalancerArn={LB_ARN}
          vpcId="vpc-aaa"
        />
      </Suspense>,
      { wrapper: createWrapper(queryClient) },
    )

    await waitFor(() => {
      expect(
        mockSend.mock.calls.map(([command]) =>
          String(command.constructor.name),
        ),
      ).toStrictEqual([
        "DescribeListenersCommand",
        "DescribeTargetGroupsCommand",
        "ListCertificatesCommand",
        "DescribeSSLPoliciesCommand",
      ])
    })
  })

  it("renders empty state when no listeners", () => {
    const queryClient = seedClient({})
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    expect(screen.getByText("No listeners configured.")).toBeInTheDocument()
    expect(
      screen.getByRole("button", { name: "Add listener" }),
    ).toBeInTheDocument()
  })

  it("renders listener rows with resolved default target-group name", () => {
    const queryClient = seedClient({
      listeners: {
        Listeners: [
          {
            ListenerArn: "arn:listener/1",
            Protocol: "HTTP",
            Port: 80,
            DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
          },
        ],
      },
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "my-tg",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
        ],
      },
    })

    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    expect(screen.getByText("forward → my-tg")).toBeInTheDocument()
    expect(screen.getByText("HTTP:80")).toBeInTheDocument()
  })

  it("opens delete confirm and calls DeleteListenerCommand", async () => {
    const queryClient = seedClient({
      listeners: {
        Listeners: [
          {
            ListenerArn: "arn:listener/1",
            Protocol: "HTTP",
            Port: 80,
            DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
          },
        ],
      },
    })

    mockSend.mockResolvedValue({})
    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    await user.click(screen.getByLabelText("Delete listener HTTP:80"))
    expect(screen.getByText(/delete listener http:80/i)).toBeInTheDocument()
    const before = mockSend.mock.calls.length
    await user.click(screen.getByRole("button", { name: "Delete" }))
    await waitFor(() => {
      expect(mockSend.mock.calls.length).toBeGreaterThan(before)
    })
    const call = mockSend.mock.calls[before]?.[0]
    expect(call.input).toStrictEqual({ ListenerArn: "arn:listener/1" })
  })

  it("filters target groups by vpcId in the add-listener form", async () => {
    const queryClient = seedClient({
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "tg-in-vpc",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
          {
            TargetGroupArn: TG_ARN_B,
            TargetGroupName: "tg-other-vpc",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-bbb",
          },
        ],
      },
    })

    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    await user.click(screen.getByRole("button", { name: "Add listener" }))
    await user.click(screen.getByLabelText("Default target group"))
    await expect(screen.findByText(/tg-in-vpc/)).resolves.toBeInTheDocument()
    expect(screen.queryByText(/tg-other-vpc/)).not.toBeInTheDocument()
  })

  it("opens the edit form pre-filled and calls ModifyListenerCommand", async () => {
    const queryClient = seedClient({
      listeners: {
        Listeners: [
          {
            ListenerArn: "arn:listener/1",
            LoadBalancerArn: LB_ARN,
            Protocol: "HTTP",
            Port: 80,
            DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
          },
        ],
      },
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "tg-a",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
        ],
      },
    })

    mockSend.mockResolvedValue({})
    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    await user.click(screen.getByLabelText("Edit listener HTTP:80"))
    const panel = await screen.findByRole("region", { name: "Edit listener" })
    const portInput = within(panel).getByLabelText<HTMLInputElement>(/^port$/i)
    expect(portInput.value).toBe("80")
    await user.clear(portInput)
    await user.type(portInput, "8080")
    const before = mockSend.mock.calls.length
    await user.click(
      within(panel).getByRole("button", { name: /save changes/i }),
    )
    await waitFor(() => {
      expect(mockSend.mock.calls.length).toBeGreaterThan(before)
    })
    const call = mockSend.mock.calls[before]?.[0]
    expect(call.input).toStrictEqual({
      ListenerArn: "arn:listener/1",
      Protocol: "HTTP",
      Port: 8080,
      DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
    })
  })

  it("submits add-listener form and calls CreateListenerCommand", async () => {
    const queryClient = seedClient({
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "tg-a",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
        ],
      },
    })

    mockSend.mockResolvedValue({})
    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )
    await user.click(screen.getByRole("button", { name: "Add listener" }))
    const panel = await screen.findByRole("region", { name: "Add listener" })
    await user.click(within(panel).getByLabelText("Default target group"))
    await user.click(await screen.findByText(/tg-a/))
    const before = mockSend.mock.calls.length
    await user.click(
      within(panel).getByRole("button", { name: /^add listener$/i }),
    )
    await waitFor(() => {
      expect(mockSend.mock.calls.length).toBeGreaterThan(before)
    })
    const call = mockSend.mock.calls[before]?.[0]
    expect(call.input).toStrictEqual({
      LoadBalancerArn: LB_ARN,
      Protocol: "HTTP",
      Port: 80,
      DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
    })
  })

  it("names a gateway listener by its ID and offers no rules", () => {
    const queryClient = seedClient({
      listeners: {
        Listeners: [
          {
            ListenerArn: GWY_LISTENER_ARN,
            LoadBalancerArn: GWY_ARN,
            DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
          },
        ],
      },
    })

    render(
      <ListenersTab
        lbType="gateway"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      { wrapper: createWrapper(queryClient) },
    )

    expect(screen.getByText("7c1e9a4b")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /rules/i })).toBeNull()
  })

  it("adds a gateway listener with no protocol or port, to a GENEVE group only", async () => {
    const queryClient = seedClient({
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "appliances",
            Protocol: "GENEVE",
            Port: 6081,
            VpcId: "vpc-aaa",
          },
          {
            TargetGroupArn: TG_ARN_B,
            TargetGroupName: "web",
            Protocol: "TCP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
        ],
      },
    })

    mockSend.mockResolvedValue({})
    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="gateway"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      { wrapper: createWrapper(queryClient) },
    )
    await user.click(screen.getByRole("button", { name: "Add listener" }))
    const panel = await screen.findByRole("region", { name: "Add listener" })
    expect(within(panel).queryByLabelText("Protocol")).toBeNull()
    expect(within(panel).queryByLabelText(/^port$/i)).toBeNull()

    await user.click(within(panel).getByLabelText("Default target group"))
    await user.click(await screen.findByText(/appliances/))
    expect(screen.queryByText(/web · TCP/)).toBeNull()
    await user.click(
      within(panel).getByRole("button", { name: /^add listener$/i }),
    )

    await waitFor(() => {
      expect(mockSend).toHaveBeenCalled()
    })
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      LoadBalancerArn: LB_ARN,
      DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
    })
  })

  it("edits an HTTPS listener, prefilling cert + policy, and ModifyListener carries TLS fields", async () => {
    const CERT_ARN = "arn:aws:acm:ap-southeast-2:1:certificate/abc-123"

    const queryClient = seedClient({
      listeners: {
        Listeners: [
          {
            ListenerArn: "arn:listener/1",
            LoadBalancerArn: LB_ARN,
            Protocol: "HTTPS",
            Port: 443,
            SslPolicy: "ELBSecurityPolicy-2016-08",
            Certificates: [{ CertificateArn: CERT_ARN, IsDefault: true }],
            DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
          },
        ],
      },
      targetGroups: {
        TargetGroups: [
          {
            TargetGroupArn: TG_ARN_A,
            TargetGroupName: "tg-a",
            Protocol: "HTTP",
            Port: 80,
            VpcId: "vpc-aaa",
          },
        ],
      },
      certificates: {
        CertificateSummaryList: [
          { CertificateArn: CERT_ARN, DomainName: "example.com" },
        ],
      },
      sslPolicies: { SslPolicies: [{ Name: "ELBSecurityPolicy-2016-08" }] },
    })

    mockSend.mockResolvedValue({})
    const user = userEvent.setup()
    render(
      <ListenersTab
        lbType="application"
        loadBalancerArn={LB_ARN}
        vpcId="vpc-aaa"
      />,
      {
        wrapper: createWrapper(queryClient),
      },
    )

    // The TLS column summarises the policy + cert id for HTTPS listeners.
    expect(
      screen.getByText(/ELBSecurityPolicy-2016-08 · abc-123/),
    ).toBeInTheDocument()

    await user.click(screen.getByLabelText("Edit listener HTTPS:443"))
    const panel = await screen.findByRole("region", { name: "Edit listener" })
    // The HTTPS-only fields are prefilled from the listener record.
    expect(within(panel).getByLabelText("Certificate")).toBeInTheDocument()
    expect(within(panel).getByLabelText("Security policy")).toBeInTheDocument()

    const before = mockSend.mock.calls.length
    await user.click(
      within(panel).getByRole("button", { name: /save changes/i }),
    )
    await waitFor(() => {
      expect(mockSend.mock.calls.length).toBeGreaterThan(before)
    })
    const call = mockSend.mock.calls[before]?.[0]
    expect(call.input).toStrictEqual({
      ListenerArn: "arn:listener/1",
      Protocol: "HTTPS",
      Port: 443,
      DefaultActions: [{ Type: "forward", TargetGroupArn: TG_ARN_A }],
      Certificates: [{ CertificateArn: CERT_ARN }],
      SslPolicy: "ELBSecurityPolicy-2016-08",
    })
  })
})
