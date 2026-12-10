import { describe, expect, it } from "vitest"

import { createClusterSchema } from "@/types/eks"

describe("createClusterSchema", () => {
  const validBase = {
    name: "demo",
    version: "1.32",
    roleArn: "arn:aws:iam::123456789012:role/eks",
    vpcId: "vpc-123",
    subnetIds: ["subnet-1"],
    bootstrapClusterCreatorAdminPermissions: true,
    endpointPublicAccess: true,
    endpointPrivateAccess: false,
    publicAccessCidrs: ["203.0.113.0/24"],
  }

  it("accepts a valid public access CIDR", () => {
    expect(createClusterSchema.safeParse(validBase).success).toBeTruthy()
  })

  // The CIDRs become an NLB ingress rule, which net.ParseCIDR parses.
  it("rejects a public access CIDR with a leading zero in an octet", () => {
    const result = createClusterSchema.safeParse({
      ...validBase,
      publicAccessCidrs: ["203.0.113.0/24", "010.0.0.0/24"],
    })

    expect(result.error?.issues).toStrictEqual([
      expect.objectContaining({ path: ["publicAccessCidrs"] }),
    ])
  })
})
