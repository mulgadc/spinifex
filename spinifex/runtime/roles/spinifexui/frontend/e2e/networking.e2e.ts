import { ec2, expect, expectNoHorizontalOverflow, test } from "./console"

const VPC_ID = "vpc-0e2e000000000001"
const IGW_ID = "igw-0e2e000000000001"
const DETACHED_IGW_ID = "igw-0e2e000000000002"
const FREE_VPC_ID = "vpc-0e2e000000000002"

const VPCS = `<vpcSet><item><vpcId>${VPC_ID}</vpcId><state>available</state>
<cidrBlock>172.31.0.0/16</cidrBlock><isDefault>true</isDefault>
<instanceTenancy>default</instanceTenancy><ownerId>000000000001</ownerId>
<dhcpOptionsId>dopt-default</dhcpOptionsId></item>
<item><vpcId>${FREE_VPC_ID}</vpcId><state>available</state><cidrBlock>10.0.0.0/16</cidrBlock>
<isDefault>false</isDefault><instanceTenancy>default</instanceTenancy><ownerId>000000000001</ownerId></item></vpcSet>`

const SUBNETS = `<subnetSet><item><subnetId>subnet-0e2e000000000001</subnetId>
<vpcId>${VPC_ID}</vpcId><cidrBlock>172.31.0.0/20</cidrBlock>
<availabilityZone>ap-southeast-2a</availabilityZone><state>available</state></item></subnetSet>`

const GATEWAYS = `<internetGatewaySet>
<item><internetGatewayId>${IGW_ID}</internetGatewayId><ownerId>000000000001</ownerId>
<attachmentSet><item><vpcId>${VPC_ID}</vpcId><state>available</state></item></attachmentSet></item>
<item><internetGatewayId>${DETACHED_IGW_ID}</internetGatewayId><ownerId>000000000001</ownerId>
<attachmentSet/><tagSet><item><key>Name</key><value>spare</value></item></tagSet></item>
</internetGatewaySet>`

test.beforeEach(({ api }) => {
  api.handle("DescribeVpcs", ec2("DescribeVpcs", VPCS))
  api.handle("DescribeSubnets", ec2("DescribeSubnets", SUBNETS))
  api.handle(
    "DescribeInternetGateways",
    ec2("DescribeInternetGateways", GATEWAYS),
  )
})

test.describe("VPCs", () => {
  test("opens a VPC in the side panel with its subnets", async ({ page }) => {
    await page.goto("/ec2/describe-vpcs")
    await page.getByRole("cell", { name: "172.31.0.0/16" }).click()
    await expect(page).toHaveURL(new RegExp(`selected=${VPC_ID}`, "u"))

    const panel = page.getByRole("region", { name: "VPC details" })
    await expect(panel.getByText("172.31.0.0/20")).toBeVisible()

    await panel.getByRole("tab", { name: "Settings" }).click()
    await expect(panel.getByText("No tags.")).toBeVisible()
    await expect(
      panel.getByRole("button", { name: "Delete VPC" }),
    ).toBeEnabled()
  })

  test("deletes from the panel and closes it", async ({ api, page }) => {
    const deleted: string[] = []
    api.handle("DeleteVpc", (params) => {
      deleted.push(params.get("VpcId") ?? "")

      return ec2("DeleteVpc", "<return>true</return>")(params)
    })

    await page.goto(`/ec2/describe-vpcs?selected=${VPC_ID}&tab=settings`)
    await page.getByRole("button", { name: "Delete VPC" }).click()
    await page
      .getByRole("alertdialog")
      .getByRole("button", { name: "Delete" })
      .click()

    await expect(page.getByRole("region", { name: "VPC details" })).toBeHidden()
    expect(deleted).toStrictEqual([VPC_ID])
  })

  test("creates from a panel beside the list", async ({ page }) => {
    await page.goto("/ec2/describe-vpcs")
    await page.getByRole("link", { name: "Create VPC" }).click()

    const panel = page.getByRole("region", { name: "Create VPC" })
    await expect(panel.getByLabel("IPv4 CIDR block")).toBeVisible()
    await expect(page.getByRole("table", { name: "VPCs" })).toBeVisible()
  })

  test("refuses a link-local CIDR before it sends CreateVpc", async ({
    api,
    page,
  }) => {
    const created: string[] = []
    api.handle("CreateVpc", (params) => {
      created.push(params.get("CidrBlock") ?? "")

      return ec2(
        "CreateVpc",
        `<vpc><vpcId>${FREE_VPC_ID}</vpcId></vpc>`,
      )(params)
    })

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto("/ec2/describe-vpcs")
    await page.getByRole("link", { name: "Create VPC" }).click()

    const panel = page.getByRole("region", { name: "Create VPC" })
    await panel.getByLabel("IPv4 CIDR block").fill("169.254.10.0/24")
    await panel.getByRole("button", { name: "Create VPC" }).click()

    await expect(
      panel.getByText(
        "CIDR must not overlap the link-local block 169.254.0.0/16",
      ),
    ).toBeVisible()
    expect(created).toStrictEqual([])
    await page.evaluate(async () => await document.fonts.ready)
    await expect(panel).toHaveScreenshot("vpc-create-link-local.png")
  })
})

test.describe("internet gateways", () => {
  test("refuses to delete an attached gateway", async ({ page }) => {
    await page.goto("/ec2/describe-internet-gateways")
    await page.getByRole("link", { name: IGW_ID }).click()

    const panel = page.getByRole("region", { name: "Internet gateway details" })
    await expect(panel.getByRole("link", { name: VPC_ID })).toBeVisible()

    await panel.getByRole("tab", { name: "Settings" }).click()
    await expect(
      panel.getByRole("button", { name: "Delete internet gateway" }),
    ).toBeDisabled()
  })

  test("names a gateway by its tag and allows deleting it detached", async ({
    page,
  }) => {
    await page.goto(
      `/ec2/describe-internet-gateways?selected=${DETACHED_IGW_ID}&tab=settings`,
    )
    const panel = page.getByRole("region", { name: "Internet gateway details" })

    await expect(panel.getByRole("heading", { name: "spare" })).toBeVisible()
    await expect(panel.getByText("detached").first()).toBeVisible()
    await expect(
      panel.getByRole("button", { name: "Delete internet gateway" }),
    ).toBeEnabled()
  })

  test("detaches from the panel after asking", async ({ api, page }) => {
    const detached: string[][] = []
    api.handle("DetachInternetGateway", (params) => {
      detached.push([
        params.get("InternetGatewayId") ?? "",
        params.get("VpcId") ?? "",
      ])

      return ec2("DetachInternetGateway", "<return>true</return>")(params)
    })

    await page.goto(`/ec2/describe-internet-gateways?selected=${IGW_ID}`)
    await page.getByRole("button", { name: "Detach" }).click()

    const dialog = page.getByRole("alertdialog")
    await expect(dialog).toContainText("loses internet access")
    await dialog.getByRole("button", { name: "Detach" }).click()
    await expect(dialog).toBeHidden()
    expect(detached).toStrictEqual([[IGW_ID, VPC_ID]])
  })

  test("attaches to a VPC that has no gateway", async ({ api, page }) => {
    const attached: string[][] = []
    api.handle("AttachInternetGateway", (params) => {
      attached.push([
        params.get("InternetGatewayId") ?? "",
        params.get("VpcId") ?? "",
      ])

      return ec2("AttachInternetGateway", "<return>true</return>")(params)
    })

    await page.goto(
      `/ec2/describe-internet-gateways?selected=${DETACHED_IGW_ID}`,
    )
    const panel = page.getByRole("region", { name: "Internet gateway details" })
    await expect(
      panel.getByRole("button", { name: "Attach", exact: true }),
    ).toBeDisabled()

    await panel.getByRole("combobox", { name: "VPC to attach" }).click()
    // The default VPC already has a gateway, so it is not offered.
    await expect(page.getByRole("option")).toHaveCount(1)
    await page
      .getByRole("option", { name: new RegExp(FREE_VPC_ID, "u") })
      .click()
    await panel.getByRole("button", { name: "Attach", exact: true }).click()

    await expect
      .poll(() => attached)
      .toStrictEqual([[DETACHED_IGW_ID, FREE_VPC_ID]])
  })

  test("shows the panel as its own page on a phone", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto(`/ec2/describe-internet-gateways?selected=${IGW_ID}`)

    await expect(
      page.getByRole("region", { name: "Internet gateway details" }),
    ).toBeVisible()
    await expect(
      page.getByRole("table", { name: "Internet gateways" }),
    ).toBeHidden()
    await expectNoHorizontalOverflow(page)
  })
})

const TGW_ID = "tgw-0e2e000000000001"
const ATTACHMENT_ID = "tgw-attach-0e2e000000000001"

const TRANSIT_GATEWAYS = `<transitGatewaySet><item>
<transitGatewayId>${TGW_ID}</transitGatewayId><state>available</state>
<ownerId>000000000001</ownerId><description>hub for the e2e VPCs</description>
<options><amazonSideAsn>64512</amazonSideAsn><dnsSupport>enable</dnsSupport>
<defaultRouteTableAssociation>enable</defaultRouteTableAssociation></options>
<tagSet><item><key>Name</key><value>hub</value></item></tagSet></item></transitGatewaySet>`

const NEW_ATTACHMENT_ID = "tgw-attach-0e2e000000000002"

const ATTACHMENTS = `<transitGatewayVpcAttachments><item>
<transitGatewayAttachmentId>${ATTACHMENT_ID}</transitGatewayAttachmentId>
<transitGatewayId>${TGW_ID}</transitGatewayId><vpcId>${VPC_ID}</vpcId>
<vpcOwnerId>000000000001</vpcOwnerId><state>available</state>
<subnetIds><item>subnet-0e2e000000000001</item></subnetIds></item></transitGatewayVpcAttachments>`

test.describe("transit gateways", () => {
  test.beforeEach(({ api }) => {
    api.handle(
      "DescribeTransitGateways",
      ec2("DescribeTransitGateways", TRANSIT_GATEWAYS),
    )
    api.handle(
      "DescribeTransitGatewayVpcAttachments",
      ec2("DescribeTransitGatewayVpcAttachments", ATTACHMENTS),
    )
  })

  test("opens a gateway in the side panel with its attachments", async ({
    page,
  }) => {
    await page.goto("/ec2/describe-transit-gateways")
    await page.getByRole("link", { name: /hub/ }).click()

    const panel = page.getByRole("region", { name: "Transit gateway details" })
    await expect(
      panel.getByRole("table", { name: "VPC attachments" }),
    ).toBeVisible()
    await expect(
      panel.getByRole("link", { name: ATTACHMENT_ID }),
    ).toHaveAttribute(
      "href",
      `/ec2/describe-transit-gateway-vpc-attachments/${ATTACHMENT_ID}`,
    )
  })

  test("creates an attachment from a panel beside the list", async ({
    api,
    page,
  }) => {
    const created: string[][] = []

    // Describe shows the new attachment only once Create has been asked for it.
    api.handle("DescribeTransitGatewayVpcAttachments", (params) =>
      ec2(
        "DescribeTransitGatewayVpcAttachments",
        created.length === 0
          ? "<transitGatewayVpcAttachments/>"
          : `<transitGatewayVpcAttachments><item>
<transitGatewayAttachmentId>${NEW_ATTACHMENT_ID}</transitGatewayAttachmentId>
<transitGatewayId>${TGW_ID}</transitGatewayId><vpcId>${VPC_ID}</vpcId>
<state>pending</state></item></transitGatewayVpcAttachments>`,
      )(params),
    )
    api.handle("CreateTransitGatewayVpcAttachment", (params) => {
      created.push([
        params.get("TransitGatewayId") ?? "",
        params.get("VpcId") ?? "",
        params.get("SubnetIds.1") ?? "",
      ])

      return ec2(
        "CreateTransitGatewayVpcAttachment",
        `<transitGatewayVpcAttachment><transitGatewayAttachmentId>${NEW_ATTACHMENT_ID}</transitGatewayAttachmentId></transitGatewayVpcAttachment>`,
      )(params)
    })

    await page.goto("/ec2/describe-transit-gateway-vpc-attachments")
    await page.getByRole("link", { name: "Create VPC attachment" }).click()
    await page.getByRole("combobox", { name: "Transit gateway" }).click()
    await page.getByRole("option", { name: `${TGW_ID} (hub)` }).click()
    await page.getByRole("combobox", { name: "VPC" }).click()
    await page.getByRole("option", { name: new RegExp(VPC_ID) }).click()
    await page
      .getByRole("switch", { name: "Subnet subnet-0e2e000000000001" })
      .click()
    await page.getByRole("button", { name: "Create VPC attachment" }).click()

    await expect(
      page.getByRole("region", { name: "Attachment details" }),
    ).toContainText(NEW_ATTACHMENT_ID)
    expect(created).toStrictEqual([[TGW_ID, VPC_ID, "subnet-0e2e000000000001"]])
  })

  test("shows the attachment panel as its own page on a phone", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto(
      `/ec2/describe-transit-gateway-vpc-attachments?selected=${ATTACHMENT_ID}`,
    )

    await expect(
      page.getByRole("region", { name: "Attachment details" }),
    ).toBeVisible()
    await expectNoHorizontalOverflow(page)
  })
})
