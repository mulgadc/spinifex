import { type ApiHandler, ec2, expect, test, xml } from "./console"

const ELB_NAMESPACE =
  "http://elasticloadbalancing.amazonaws.com/doc/2015-12-01/"

const VPC_ID = "vpc-0e2e000000000001"
const SUBNET_ID = "subnet-0e2e000000000001"
const IGW_ID = "igw-0e2e000000000001"
const RTB_ID = "rtb-0e2e000000000001"
const SERVICE_ID = "vpce-svc-0e2e000000000001"
const SERVICE_NAME = `com.amazonaws.vpce.ap-southeast-2.${SERVICE_ID}`
const ENDPOINT_ID = "vpce-0e2e000000000001"

const LB_ARN =
  "arn:aws:elasticloadbalancing:ap-southeast-2:000000000001:loadbalancer/gwy/inspect/0e2e"

const TG_ARN =
  "arn:aws:elasticloadbalancing:ap-southeast-2:000000000001:targetgroup/appliances/0e2e"

const VPCS = `<vpcSet><item><vpcId>${VPC_ID}</vpcId><state>available</state>
<cidrBlock>172.31.0.0/16</cidrBlock><isDefault>true</isDefault></item></vpcSet>`

const SUBNETS = `<subnetSet><item><subnetId>${SUBNET_ID}</subnetId>
<vpcId>${VPC_ID}</vpcId><cidrBlock>172.31.0.0/20</cidrBlock>
<availabilityZone>ap-southeast-2a</availabilityZone><state>available</state></item></subnetSet>`

const GATEWAYS = `<internetGatewaySet><item><internetGatewayId>${IGW_ID}</internetGatewayId>
<ownerId>000000000001</ownerId><attachmentSet><item><vpcId>${VPC_ID}</vpcId>
<state>available</state></item></attachmentSet></item></internetGatewaySet>`

const GWLB = `<member><LoadBalancerArn>${LB_ARN}</LoadBalancerArn>
<LoadBalancerName>inspect</LoadBalancerName><Type>gateway</Type><VpcId>${VPC_ID}</VpcId>
<State><Code>active</Code></State><IpAddressType>ipv4</IpAddressType>
<AvailabilityZones><member><ZoneName>ap-southeast-2a</ZoneName><SubnetId>${SUBNET_ID}</SubnetId></member></AvailabilityZones>
<CreatedTime>2026-12-01T00:00:00Z</CreatedTime></member>`

const SERVICE = `<serviceConfigurationSet><item><serviceId>${SERVICE_ID}</serviceId>
<serviceName>${SERVICE_NAME}</serviceName><serviceState>Available</serviceState>
<serviceType><item><serviceType>GatewayLoadBalancer</serviceType></item></serviceType>
<availabilityZoneSet><item>ap-southeast-2a</item></availabilityZoneSet>
<acceptanceRequired>true</acceptanceRequired><managesVpcEndpoints>false</managesVpcEndpoints>
<gatewayLoadBalancerArnSet><item>${LB_ARN}</item></gatewayLoadBalancerArnSet>
<supportedIpAddressTypeSet><item>ipv4</item></supportedIpAddressTypeSet>
<tagSet><item><key>Name</key><value>inspection</value></item></tagSet></item></serviceConfigurationSet>`

function elb(action: string, inner: string): ApiHandler {
  return () => ({
    body: xml(
      action,
      `<${action}Result>${inner}</${action}Result>`,
      ELB_NAMESPACE,
    ),
  })
}

// Records each request's parameters by action, then answers it.
function recorder(
  calls: Map<string, URLSearchParams>,
  action: string,
  handler: ApiHandler,
): ApiHandler {
  return (params) => {
    calls.set(action, params)

    return handler(params)
  }
}

async function fontsReady(page: import("@playwright/test").Page) {
  await page.evaluate(async () => await document.fonts.ready)
}

test.beforeEach(({ api }) => {
  api.handle("DescribeVpcs", ec2("DescribeVpcs", VPCS))
  api.handle("DescribeSubnets", ec2("DescribeSubnets", SUBNETS))
  api.handle(
    "DescribeInternetGateways",
    ec2("DescribeInternetGateways", GATEWAYS),
  )
  api.handle(
    "DescribeLoadBalancers",
    elb("DescribeLoadBalancers", "<LoadBalancers/>"),
  )
  api.handle(
    "DescribeTargetGroups",
    elb("DescribeTargetGroups", "<TargetGroups/>"),
  )
  api.handle(
    "DescribeSSLPolicies",
    elb("DescribeSSLPolicies", "<SslPolicies/>"),
  )
  api.handle("ListCertificates", () => ({
    body: JSON.stringify({ CertificateSummaryList: [] }),
    contentType: "application/x-amz-json-1.1",
  }))
})

test("creates a Gateway Load Balancer with a GENEVE group and a bare listener", async ({
  api,
  page,
}) => {
  const calls = new Map<string, URLSearchParams>()
  api.handle(
    "CreateTargetGroup",
    recorder(
      calls,
      "CreateTargetGroup",
      elb(
        "CreateTargetGroup",
        `<TargetGroups><member><TargetGroupArn>${TG_ARN}</TargetGroupArn></member></TargetGroups>`,
      ),
    ),
  )
  api.handle(
    "CreateLoadBalancer",
    recorder(
      calls,
      "CreateLoadBalancer",
      elb(
        "CreateLoadBalancer",
        `<LoadBalancers><member><LoadBalancerArn>${LB_ARN}</LoadBalancerArn></member></LoadBalancers>`,
      ),
    ),
  )
  api.handle(
    "CreateListener",
    recorder(calls, "CreateListener", elb("CreateListener", "<Listeners/>")),
  )

  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto("/ec2/describe-load-balancers?create=true")
  const panel = page.getByRole("region", { name: "Create load balancer" })
  await panel.getByRole("radio", { name: "Gateway Load Balancer" }).click()
  await panel.locator("#lb-name").fill("inspect")
  await panel.locator("#tg-name").fill("appliances")
  await panel.getByRole("switch", { name: `Subnet ${SUBNET_ID}` }).click()

  await expect(panel.getByRole("radiogroup", { name: "Scheme" })).toHaveCount(0)
  await expect(panel.getByText("Security groups")).toHaveCount(0)
  await expect(panel.getByRole("combobox", { name: "Protocol" })).toHaveCount(1)
  await expect(panel.getByText("Subnet (select 1)")).toBeVisible()
  await fontsReady(page)
  await expect(panel).toHaveScreenshot("gwlb-create-load-balancer.png")

  await panel.getByRole("button", { name: "Create Load Balancer" }).click()
  await expect.poll(() => [...calls.keys()]).toHaveLength(3)

  const tg = calls.get("CreateTargetGroup")
  expect(tg?.get("Protocol")).toBe("GENEVE")
  expect(tg?.get("Port")).toBe("6081")

  const lb = calls.get("CreateLoadBalancer")
  expect(lb?.get("Type")).toBe("gateway")
  expect(lb?.has("Scheme")).toBe(false)
  expect(lb?.has("SecurityGroups.member.1")).toBe(false)
  expect(lb?.get("Subnets.member.1")).toBe(SUBNET_ID)
  expect(lb?.has("Subnets.member.2")).toBe(false)

  const listener = calls.get("CreateListener")
  expect(listener?.get("LoadBalancerArn")).toBe(LB_ARN)
  expect(listener?.get("DefaultActions.member.1.TargetGroupArn")).toBe(TG_ARN)
  expect(listener?.has("Protocol")).toBe(false)
  expect(listener?.has("Port")).toBe(false)
})

test("accepts a pending endpoint connection from the service panel", async ({
  api,
  page,
}) => {
  const calls = new Map<string, URLSearchParams>()
  api.handle(
    "DescribeLoadBalancers",
    elb("DescribeLoadBalancers", `<LoadBalancers>${GWLB}</LoadBalancers>`),
  )
  api.handle(
    "DescribeVpcEndpointServiceConfigurations",
    ec2("DescribeVpcEndpointServiceConfigurations", SERVICE),
  )
  api.handle(
    "DescribeVpcEndpointConnections",
    ec2(
      "DescribeVpcEndpointConnections",
      `<vpcEndpointConnectionSet><item><serviceId>${SERVICE_ID}</serviceId>
<vpcEndpointId>${ENDPOINT_ID}</vpcEndpointId><vpcEndpointOwner>000000000002</vpcEndpointOwner>
<vpcEndpointState>pendingAcceptance</vpcEndpointState>
<creationTimestamp>2026-12-01T00:00:00Z</creationTimestamp>
<vpcEndpointConnectionId>vpce-con-0e2e000000000001</vpcEndpointConnectionId></item></vpcEndpointConnectionSet>`,
    ),
  )
  api.handle(
    "AcceptVpcEndpointConnections",
    recorder(
      calls,
      "AcceptVpcEndpointConnections",
      ec2("AcceptVpcEndpointConnections", "<unsuccessful/>"),
    ),
  )

  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(
    `/ec2/describe-vpc-endpoint-service-configurations?selected=${SERVICE_ID}&tab=connections`,
  )
  const panel = page.getByRole("region", { name: "Endpoint service details" })
  await expect(
    panel.getByRole("cell", { name: ENDPOINT_ID, exact: true }),
  ).toBeVisible()
  await fontsReady(page)
  await expect(panel).toHaveScreenshot("endpoint-service-connections.png")

  await panel.getByRole("checkbox", { name: `Select ${ENDPOINT_ID}` }).click()
  await panel.getByRole("button", { name: "Accept" }).click()

  await expect.poll(() => calls.size).toBe(1)
  const accept = calls.get("AcceptVpcEndpointConnections")
  expect(accept?.get("ServiceId")).toBe(SERVICE_ID)
  expect(accept?.get("VpcEndpointId.1")).toBe(ENDPOINT_ID)
  expect(api.unhandled).toStrictEqual([])
})

test("creates a Gateway Load Balancer endpoint from a verified service", async ({
  api,
  page,
}) => {
  const calls = new Map<string, URLSearchParams>()
  api.handle("DescribeVpcEndpointServices", (params) => {
    const named = params.get("ServiceName.1")

    return ec2(
      "DescribeVpcEndpointServices",
      named === SERVICE_NAME
        ? `<serviceNameSet><item>${SERVICE_NAME}</item></serviceNameSet>
<serviceDetailSet><item><serviceName>${SERVICE_NAME}</serviceName><serviceId>${SERVICE_ID}</serviceId>
<serviceType><item><serviceType>GatewayLoadBalancer</serviceType></item></serviceType>
<availabilityZoneSet><item>ap-southeast-2a</item></availabilityZoneSet>
<owner>000000000001</owner><acceptanceRequired>true</acceptanceRequired></item></serviceDetailSet>`
        : "<serviceNameSet/><serviceDetailSet/>",
    )(params)
  })
  api.handle(
    "CreateVpcEndpoint",
    recorder(
      calls,
      "CreateVpcEndpoint",
      ec2(
        "CreateVpcEndpoint",
        `<vpcEndpoint><vpcEndpointId>${ENDPOINT_ID}</vpcEndpointId></vpcEndpoint>`,
      ),
    ),
  )

  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto("/ec2/describe-vpc-endpoints?create=true")
  const panel = page.getByRole("region", { name: "Create endpoint" })
  await panel
    .getByRole("radio", { name: "Endpoint services that use NLBs and GWLBs" })
    .click()
  await panel.getByRole("textbox", { name: "Service name" }).fill(SERVICE_NAME)
  await panel.getByRole("button", { name: "Verify service" }).click()
  await expect(panel.getByText("Service name verified.")).toBeVisible()

  await panel.getByRole("combobox", { name: "VPC" }).click()
  await page.getByRole("option", { name: new RegExp(VPC_ID, "u") }).click()
  await panel.getByRole("combobox", { name: "Subnet" }).click()
  await page.getByRole("option", { name: new RegExp(SUBNET_ID, "u") }).click()
  await fontsReady(page)
  await expect(panel).toHaveScreenshot("vpc-endpoint-create-gwlb.png")

  await panel.getByRole("button", { name: "Create endpoint" }).click()
  await expect.poll(() => calls.size).toBe(1)
  const create = calls.get("CreateVpcEndpoint")
  expect(create?.get("VpcEndpointType")).toBe("GatewayLoadBalancer")
  expect(create?.get("ServiceName")).toBe(SERVICE_NAME)
  expect(create?.get("SubnetId.1")).toBe(SUBNET_ID)
  expect(create?.has("SubnetId.2")).toBe(false)
})

test("shows an edge association and a route to a Gateway Load Balancer endpoint", async ({
  api,
  page,
}) => {
  api.handle(
    "DescribeRouteTables",
    ec2(
      "DescribeRouteTables",
      `<routeTableSet><item><routeTableId>${RTB_ID}</routeTableId><vpcId>${VPC_ID}</vpcId>
<ownerId>000000000001</ownerId>
<routeSet><item><destinationCidrBlock>172.31.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId>
<state>active</state><origin>CreateRouteTable</origin></item>
<item><destinationCidrBlock>172.31.0.0/20</destinationCidrBlock><gatewayId>${ENDPOINT_ID}</gatewayId>
<state>active</state><origin>CreateRoute</origin></item></routeSet>
<associationSet><item><routeTableAssociationId>rtbassoc-0e2e000000000001</routeTableAssociationId>
<routeTableId>${RTB_ID}</routeTableId><gatewayId>${IGW_ID}</gatewayId><main>false</main>
<associationState><state>associated</state></associationState></item></associationSet>
<tagSet><item><key>Name</key><value>ingress</value></item></tagSet></item></routeTableSet>`,
    ),
  )

  await page.setViewportSize({ width: 1440, height: 1400 })
  await page.goto(`/ec2/describe-route-tables?selected=${RTB_ID}`)
  const panel = page.getByRole("region", { name: "Route table details" })
  await expect(panel.getByRole("link", { name: ENDPOINT_ID })).toBeVisible()
  await expect(panel.getByRole("link", { name: IGW_ID })).toBeVisible()
  await expect(
    panel.getByRole("button", { name: `Disassociate ${IGW_ID}` }),
  ).toBeVisible()
  await fontsReady(page)
  await expect(panel).toHaveScreenshot("route-table-edge-association.png")
  expect(api.unhandled).toStrictEqual([])
})
