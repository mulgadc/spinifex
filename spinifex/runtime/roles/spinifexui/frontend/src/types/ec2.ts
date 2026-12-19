import { z } from "zod"

import { isValidJson } from "@/lib/json"
import {
  cidrContains,
  cidrsOverlap,
  isValidCidr,
  resolveSubnetCidrs,
} from "@/lib/subnet-calculator"
import { type TagFormData, tagSchema } from "@/types/tags"

// An IPv4 CIDR whose octets are 0-255 and whose prefix is in range.
function cidrField(
  requiredMessage: string,
  invalidMessage: string,
  minPrefix: number,
  maxPrefix: number,
) {
  return z
    .string()
    .min(1, requiredMessage)
    .refine((cidr) => isValidCidr(cidr, minPrefix, maxPrefix), invalidMessage)
}

const keyNameField = z
  .string()
  .min(1, "Key name is required")
  .max(255, "Key name must be 255 characters or less")
  .regex(
    /^[\w\s._\-:/()#,@[\]+=&;{}!$*]+$/,
    "Key name contains invalid characters",
  )

export const VOLUME_TYPES = ["gp3"] as const

// Quick-create inbound rules offered by the launch wizard, mirroring the AWS
// console's "Allow SSH/HTTP/HTTPS" tick boxes.
export const LAUNCH_WIZARD_SG_PREFIX = "launch-wizard-"

export const createInstanceSchema = z
  .object({
    // Image / type / key are required for a direct launch, but a launch
    // template supplies them, so they are optional here and enforced below
    // only when no launchTemplateId is set.
    imageId: z.string().optional(),
    // Sent as the instance's Name tag, which AWS caps at 256 characters.
    name: z
      .string()
      .trim()
      .max(256, "Name must be at most 256 characters")
      .optional(),
    instanceType: z.string().optional(),
    keyName: z.string().optional(),
    launchTemplateId: z.string().optional(),
    launchTemplateVersion: z.string().optional(),
    subnetId: z.string().optional(),
    placementGroupName: z.string().optional(),
    count: z
      .int("Instance count must be a whole number")
      .min(1, "Instance count must be at least 1"),
    rootDeviceName: z.string().optional(),
    rootVolumeSize: z
      .number()
      .int("Volume size must be a whole number")
      .min(1, "Volume size must be at least 1 GiB")
      .max(16_384, "Volume size must be at most 16384 GiB")
      .optional(),
    rootVolumeType: z.enum(VOLUME_TYPES).optional(),
    rootDeleteOnTermination: z.boolean().optional(),
    // Security groups: either create a new launch-wizard SG with tick-box
    // rules, or attach existing SG(s). Mirrors the AWS launch wizard. All
    // optional so non-UI callers keep today's no-SG behaviour; the form always
    // sets a mode, and the mutation only creates an SG when mode === "create".
    securityGroupMode: z.enum(["create", "existing"]).optional(),
    securityGroupIds: z.array(z.string()).optional(),
    newSgName: z.string().optional(),
    newSgDescription: z.string().optional(),
    allowPing: z.boolean().optional(),
    allowSsh: z.boolean().optional(),
    allowHttp: z.boolean().optional(),
    allowHttps: z.boolean().optional(),
    ruleSource: z.enum(["anywhere", "custom"]).optional(),
    customCidr: z.string().optional(),
  })
  .superRefine((data, ctx) => {
    // Direct launch (no template) requires image, type and key. When a
    // launch template is selected, those fields are inherited from it.
    if (!data.launchTemplateId) {
      if (!data.imageId) {
        ctx.addIssue({
          code: "custom",
          message: "Please select an image",
          path: ["imageId"],
        })
      }

      if (!data.instanceType) {
        ctx.addIssue({
          code: "custom",
          message: "Please select an instance type",
          path: ["instanceType"],
        })
      }

      if (!data.keyName) {
        ctx.addIssue({
          code: "custom",
          message: "Please select a key pair",
          path: ["keyName"],
        })
      }
    }

    if (!data.securityGroupMode) {
      return
    }

    if (data.securityGroupMode === "existing") {
      if ((data.securityGroupIds ?? []).length === 0) {
        ctx.addIssue({
          code: "custom",
          message: "Select at least one security group",
          path: ["securityGroupIds"],
        })
      }

      return
    }

    if (!data.newSgName || data.newSgName.trim().length === 0) {
      ctx.addIssue({
        code: "custom",
        message: "Security group name is required",
        path: ["newSgName"],
      })
    }

    if (
      data.ruleSource === "custom" &&
      (!data.customCidr || !isValidCidr(data.customCidr, 0, 32))
    ) {
      ctx.addIssue({
        code: "custom",
        message: "Enter a valid CIDR (e.g. 203.0.113.0/24)",
        path: ["customCidr"],
      })
    }
  })

export type CreateInstanceFormData = z.infer<typeof createInstanceSchema>

export type CreateInstanceParams = CreateInstanceFormData & {
  // VPC the chosen subnet belongs to (or the default VPC when none is
  // selected). Resolved in the form so the mutation can create the SG in the
  // right VPC.
  resolvedVpcId?: string
}

// nextLaunchWizardName returns the next "launch-wizard-N" name not already
// taken by an existing SG, matching the AWS console's auto-increment.
export function nextLaunchWizardName(existingNames: string[]): string {
  let max = 0
  const re = new RegExp(`^${LAUNCH_WIZARD_SG_PREFIX}(\\d+)$`)

  for (const name of existingNames) {
    const m = re.exec(name)

    if (m) {
      const n = Number(m[1])

      if (n > max) {
        max = n
      }
    }
  }

  return `${LAUNCH_WIZARD_SG_PREFIX}${max + 1}`
}

export const createKeyPairSchema = z.object({
  keyName: keyNameField,
  // The console has always sent rsa, so that stays its default; the API's own
  // default is ed25519. Only rsa can wrap a Windows administrator password.
  keyType: z.enum(["rsa", "ed25519"]),
})

export type CreateKeyPairData = z.infer<typeof createKeyPairSchema>

export const importKeyPairSchema = z.object({
  keyName: keyNameField,
  publicKeyMaterial: z
    .string()
    .min(1, "Public key is required")
    .refine((key) => key.trim().length > 0, "Public key cannot be empty"),
})

export type ImportKeyPairData = z.infer<typeof importKeyPairSchema>

export const createVolumeSchema = z.object({
  size: z
    .number()
    .int("Size must be a whole number")
    .min(1, "Size must be at least 1 GiB")
    .max(16_384, "Size must be at most 16384 GiB"),
  availabilityZone: z.string().min(1, "Availability zone is required"),
})

export type CreateVolumeFormData = z.infer<typeof createVolumeSchema>

export const modifyVolumeSchema = z.object({
  size: z
    .number()
    .int("Size must be a whole number")
    .min(1, "Size must be at least 1 GiB"),
})

export type ModifyVolumeFormData = z.infer<typeof modifyVolumeSchema>

export type ModifyVolumeParams = ModifyVolumeFormData & { volumeId: string }

export const createSnapshotSchema = z.object({
  volumeId: z.string().min(1, "Volume is required"),
  description: z.string().optional(),
})

export type CreateSnapshotFormData = z.infer<typeof createSnapshotSchema>

export interface CopySnapshotFormData {
  sourceSnapshotId: string
  sourceRegion: string
  description?: string
}

export interface AttachVolumeFormData {
  volumeId: string
  instanceId: string
  device?: string
}

export interface DetachVolumeFormData {
  volumeId: string
  instanceId?: string
  force?: boolean
}

export interface ModifyInstanceTypeFormData {
  instanceType: string
}

export interface CreateImageFormData {
  name: string
  description?: string
}

export type CreateImageParams = CreateImageFormData & { instanceId: string }

export const createSubnetSchema = z.object({
  vpcId: z.string().min(1, "VPC is required"),
  cidrBlock: cidrField(
    "CIDR block is required",
    "Must be a valid CIDR block from /16 to /28 (e.g. 10.0.1.0/24)",
    16,
    28,
  ),
  availabilityZone: z.string().optional(),
  // AWS subnet console "Auto-assign public IPv4 address". CreateSubnet
  // defaults this off; a follow-up ModifySubnetAttribute turns it on.
  mapPublicIpOnLaunch: z.boolean().optional(),
})

export type CreateSubnetFormData = z.infer<typeof createSubnetSchema>

export const allocateAddressSchema = z.object({
  name: z.string().optional(),
})

export type AllocateAddressFormData = z.infer<typeof allocateAddressSchema>

export const createNatGatewaySchema = z.object({
  subnetId: z.string().min(1, "Subnet is required"),
  allocationId: z.string().min(1, "Elastic IP is required"),
  name: z.string().optional(),
})

export type CreateNatGatewayFormData = z.infer<typeof createNatGatewaySchema>

export const createVpcPeeringConnectionSchema = z
  .object({
    name: z.string().optional(),
    vpcId: z.string().min(1, "VPC is required"),
    account: z.enum(["self", "other"]),
    peerOwnerId: z.string(),
    peerVpcId: z.string().trim().min(1, "Peer VPC is required"),
  })
  .superRefine((data, ctx) => {
    if (data.account === "other" && !/^\d{12}$/.test(data.peerOwnerId)) {
      ctx.addIssue({
        code: "custom",
        path: ["peerOwnerId"],
        message: "Account ID must be 12 digits",
      })
    }

    if (data.account === "self" && data.peerVpcId === data.vpcId) {
      ctx.addIssue({
        code: "custom",
        path: ["peerVpcId"],
        message: "A VPC cannot peer with itself",
      })
    }
  })

export type CreateVpcPeeringConnectionFormData = z.infer<
  typeof createVpcPeeringConnectionSchema
>

export const createTransitGatewaySchema = z.object({
  name: z.string().optional(),
  description: z.string().optional(),
})

export type CreateTransitGatewayFormData = z.infer<
  typeof createTransitGatewaySchema
>

export const createTransitGatewayVpcAttachmentSchema = z.object({
  name: z.string().optional(),
  transitGatewayId: z.string().min(1, "Transit gateway is required"),
  vpcId: z.string().min(1, "VPC is required"),
  subnetIds: z.array(z.string()).min(1, "Choose at least one subnet"),
})

export type CreateTransitGatewayVpcAttachmentFormData = z.infer<
  typeof createTransitGatewayVpcAttachmentSchema
>

export const VPC_ENDPOINT_TYPES = ["Gateway", "GatewayLoadBalancer"] as const

export type VpcEndpointTypeValue = (typeof VPC_ENDPOINT_TYPES)[number]

export const createVpcEndpointSchema = z
  .object({
    name: z.string().optional(),
    endpointType: z.enum(VPC_ENDPOINT_TYPES),
    serviceName: z.string().min(1, "Service is required"),
    vpcId: z.string().min(1, "VPC is required"),
    routeTableIds: z.array(z.string()),
    // A gateway load balancer endpoint takes exactly one subnet.
    subnetId: z.string(),
    policy: z.enum(["full", "custom"]),
    policyDocument: z.string(),
  })
  .superRefine((data, ctx) => {
    if (data.endpointType === "GatewayLoadBalancer") {
      if (!data.subnetId) {
        ctx.addIssue({
          code: "custom",
          path: ["subnetId"],
          message: "Subnet is required",
        })
      }

      return
    }

    if (data.policy === "custom" && !isValidJson(data.policyDocument)) {
      ctx.addIssue({
        code: "custom",
        path: ["policyDocument"],
        message: "Policy must be valid JSON",
      })
    }
  })

export type CreateVpcEndpointFormData = z.infer<typeof createVpcEndpointSchema>

export const createVpcEndpointServiceSchema = z.object({
  name: z.string().optional(),
  gatewayLoadBalancerArns: z
    .array(z.string())
    .min(1, "Choose at least one load balancer"),
  acceptanceRequired: z.boolean(),
  tags: z.array(tagSchema),
})

export type CreateVpcEndpointServiceFormData = z.infer<
  typeof createVpcEndpointServiceSchema
>

// EC2 takes "*" or an ARN, such as an account's root or one IAM role.
export const allowPrincipalSchema = z.object({
  principal: z
    .string()
    .trim()
    .refine(
      (value) => value === "*" || value.startsWith("arn:"),
      "Enter an ARN, such as arn:aws:iam::123456789012:root, or *",
    ),
})

export type AllowPrincipalFormData = z.infer<typeof allowPrincipalSchema>

export const createInternetGatewaySchema = z.object({
  name: z.string().optional(),
})

export type CreateInternetGatewayFormData = z.infer<
  typeof createInternetGatewaySchema
>

export const createRouteTableSchema = z.object({
  vpcId: z.string().min(1, "VPC is required"),
  name: z.string().optional(),
})

export type CreateRouteTableFormData = z.infer<typeof createRouteTableSchema>

export const createRouteSchema = z.object({
  destinationCidrBlock: cidrField(
    "Destination is required",
    "Must be a valid CIDR block (e.g. 0.0.0.0/0)",
    0,
    32,
  ),
  targetType: z.enum(["igw", "nat", "pcx", "tgw", "vpce"]),
  targetId: z.string().min(1, "Target is required"),
})

export type CreateRouteFormData = z.infer<typeof createRouteSchema>

export const associateRouteTableSchema = z.object({
  subnetId: z.string().min(1, "Subnet is required"),
})

export type AssociateRouteTableFormData = z.infer<
  typeof associateRouteTableSchema
>

export const associateEdgeGatewaySchema = z.object({
  gatewayId: z.string().min(1, "Internet gateway is required"),
})

export type AssociateEdgeGatewayFormData = z.infer<
  typeof associateEdgeGatewaySchema
>

export interface CreateVpcFormData {
  cidrBlock: string
  name?: string
  tags?: TagFormData[]
}

export const createVpcWizardSchema = z
  .object({
    mode: z.enum(["vpc-only", "vpc-and-more"]),
    namePrefix: z.string().optional(),
    autoGenerateNames: z.boolean(),
    // CreateVpc refuses the link-local block, as AWS does.
    cidrBlock: cidrField(
      "CIDR block is required",
      "CIDR has invalid octets or prefix length (must be /16 to /28)",
      16,
      28,
    ).refine(
      (cidr) => !isValidCidr(cidr) || !cidrsOverlap(cidr, "169.254.0.0/16"),
      "CIDR must not overlap the link-local block 169.254.0.0/16",
    ),
    tenancy: z.enum(["default", "dedicated"]),
    // NAT gateway for private-subnet egress. Optional so existing callers/tests
    // default to "none"; "single" provisions one NAT GW (+ Elastic IP) in the
    // first public subnet and routes private 0.0.0.0/0 to it.
    natGateway: z.enum(["none", "single"]).optional(),
    publicSubnetCount: z.number().int().min(0).max(1),
    privateSubnetCount: z.number().int().min(0).max(2),
    publicSubnetCidrs: z.array(z.string()),
    privateSubnetCidrs: z.array(z.string()),
    tags: z.array(tagSchema),
  })
  .superRefine((data, ctx) => {
    if (data.mode !== "vpc-and-more" || !isValidCidr(data.cidrBlock)) {
      return
    }

    // Validate the CIDRs the mutation will send, defaults included, so a plan
    // that cannot be built is rejected before anything is created.
    const plan = resolveSubnetCidrs(
      data.cidrBlock,
      data.publicSubnetCount,
      data.privateSubnetCount,
      {
        publicCidrs: data.publicSubnetCidrs,
        privateCidrs: data.privateSubnetCidrs,
      },
    )

    const subnets = [
      ...plan.publicSubnets.map(({ cidr }, index) => ({
        cidr,
        path: ["publicSubnetCidrs", index],
      })),
      ...plan.privateSubnets.map(({ cidr }, index) => ({
        cidr,
        path: ["privateSubnetCidrs", index],
      })),
    ]

    const inRange: typeof subnets = []

    for (const subnet of subnets) {
      if (!isValidCidr(subnet.cidr, 16, 28)) {
        ctx.addIssue({
          code: "custom",
          message: "Invalid subnet CIDR format or prefix length",
          path: subnet.path,
        })
      } else if (cidrContains(data.cidrBlock, subnet.cidr)) {
        inRange.push(subnet)
      } else {
        ctx.addIssue({
          code: "custom",
          message: `Subnet CIDR ${subnet.cidr} must be within the VPC CIDR range`,
          path: subnet.path,
        })
      }
    }

    for (const [i, a] of inRange.entries()) {
      for (const b of inRange.slice(i + 1)) {
        if (cidrsOverlap(a.cidr, b.cidr)) {
          ctx.addIssue({
            code: "custom",
            message: `Subnet CIDR ${b.cidr} must not overlap ${a.cidr}`,
            path: b.path,
          })
        }
      }
    }
  })

export type CreateVpcWizardFormData = z.infer<typeof createVpcWizardSchema>

export const createPlacementGroupSchema = z.object({
  groupName: z
    .string()
    .min(1, "Group name is required")
    .max(255, "Group name must be 255 characters or less")
    .regex(
      /^[\w\s._\-:/()#,@[\]+=&;{}!$*]+$/,
      "Group name contains invalid characters",
    ),
  strategy: z.enum(["spread", "cluster"]),
})

export type CreatePlacementGroupFormData = z.infer<
  typeof createPlacementGroupSchema
>

export const createSecurityGroupSchema = z.object({
  groupName: z
    .string()
    .min(1, "Group name is required")
    .max(255, "Group name must be 255 characters or less"),
  description: z
    .string()
    .min(1, "Description is required")
    .max(255, "Description must be 255 characters or less"),
  vpcId: z.string().min(1, "VPC is required"),
})

export type CreateSecurityGroupFormData = z.infer<
  typeof createSecurityGroupSchema
>

export const securityGroupRuleSchema = z.object({
  ipProtocol: z.string().min(1, "Protocol is required"),
  fromPort: z.number().int().min(-1).max(65_535),
  toPort: z.number().int().min(-1).max(65_535),
  cidrIp: cidrField(
    "CIDR is required",
    "Must be a valid CIDR block (e.g. 0.0.0.0/0)",
    0,
    32,
  ),
})

export type SecurityGroupRuleFormData = z.infer<typeof securityGroupRuleSchema>

// AWS launch-template name charset: letters, digits and ()./_- (3–128 chars).
const LAUNCH_TEMPLATE_NAME_REGEX = /^[a-zA-Z0-9()./_-]+$/
const LAUNCH_TEMPLATE_NAME_MIN = 3
const LAUNCH_TEMPLATE_NAME_MAX = 128

// launchTemplateFormSchema is the launch-data subset a template version carries.
// Both the create-template and create-version forms infer this same shape so the
// shared data-fields component and the buildLaunchTemplateData helper have one
// field set to maintain. launchTemplateName / sourceVersion apply only to their
// respective flows and are enforced there.
export const launchTemplateFormSchema = z.object({
  launchTemplateName: z.string().optional(),
  versionDescription: z.string().optional(),
  sourceVersion: z.string().optional(),
  imageId: z.string().min(1, "Please select an image"),
  instanceType: z.string().min(1, "Please select an instance type"),
  keyName: z.string().optional(),
  subnetId: z.string().optional(),
  securityGroupIds: z.array(z.string()).optional(),
  userData: z.string().optional(),
  rootVolumeSize: z
    .number()
    .int("Volume size must be a whole number")
    .min(1, "Volume size must be at least 1 GiB")
    .max(16_384, "Volume size must be at most 16384 GiB")
    .optional(),
  rootVolumeType: z.enum(VOLUME_TYPES).optional(),
})

export type LaunchTemplateFormData = z.infer<typeof launchTemplateFormSchema>

export const createLaunchTemplateSchema = launchTemplateFormSchema.superRefine(
  (data, ctx) => {
    const name = data.launchTemplateName ?? ""

    if (
      name.length < LAUNCH_TEMPLATE_NAME_MIN ||
      name.length > LAUNCH_TEMPLATE_NAME_MAX
    ) {
      ctx.addIssue({
        code: "custom",
        message: `Name must be ${LAUNCH_TEMPLATE_NAME_MIN}–${LAUNCH_TEMPLATE_NAME_MAX} characters`,
        path: ["launchTemplateName"],
      })

      return
    }

    if (!LAUNCH_TEMPLATE_NAME_REGEX.test(name)) {
      ctx.addIssue({
        code: "custom",
        message: "Name may contain only letters, digits and ()./_-",
        path: ["launchTemplateName"],
      })
    }
  },
)

// A new version reuses the same data subset; the name is not editable.
export const createLaunchTemplateVersionSchema = launchTemplateFormSchema

export type CreateLaunchTemplateParams = LaunchTemplateFormData

export type CreateLaunchTemplateVersionParams = LaunchTemplateFormData & {
  launchTemplateId: string
}

export interface SetDefaultLaunchTemplateVersionParams {
  launchTemplateId: string
  defaultVersion: string
}

export interface DeleteLaunchTemplateVersionsParams {
  launchTemplateId: string
  versions: string[]
}
