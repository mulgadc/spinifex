import {
  type _InstanceType,
  type EC2Client,
  type IpPermission,
  type RequestLaunchTemplateData,
  type Tag,
  type TagSpecification,
  type UnsuccessfulItem,
  AcceptVpcEndpointConnectionsCommand,
  AcceptVpcPeeringConnectionCommand,
  AllocateAddressCommand,
  AssociateAddressCommand,
  AssociateIamInstanceProfileCommand,
  AssociateRouteTableCommand,
  AttachInternetGatewayCommand,
  AttachVolumeCommand,
  AuthorizeSecurityGroupEgressCommand,
  AuthorizeSecurityGroupIngressCommand,
  CopySnapshotCommand,
  CreateImageCommand,
  DeregisterImageCommand,
  CreateInternetGatewayCommand,
  CreateKeyPairCommand,
  CreateLaunchTemplateCommand,
  CreateLaunchTemplateVersionCommand,
  CreateNatGatewayCommand,
  CreatePlacementGroupCommand,
  CreateRouteCommand,
  CreateRouteTableCommand,
  CreateSecurityGroupCommand,
  CreateSnapshotCommand,
  CreateSubnetCommand,
  CreateTransitGatewayCommand,
  CreateTransitGatewayVpcAttachmentCommand,
  CreateVolumeCommand,
  CreateVpcCommand,
  CreateVpcEndpointCommand,
  CreateVpcEndpointServiceConfigurationCommand,
  CreateVpcPeeringConnectionCommand,
  DeleteInternetGatewayCommand,
  DeleteKeyPairCommand,
  DeleteLaunchTemplateCommand,
  DeleteLaunchTemplateVersionsCommand,
  DeleteNatGatewayCommand,
  DeletePlacementGroupCommand,
  DeleteRouteCommand,
  DeleteRouteTableCommand,
  DeleteSecurityGroupCommand,
  DeleteSnapshotCommand,
  DeleteSubnetCommand,
  DeleteTransitGatewayCommand,
  DeleteTransitGatewayVpcAttachmentCommand,
  DeleteVolumeCommand,
  DeleteVpcCommand,
  DeleteVpcEndpointServiceConfigurationsCommand,
  DeleteVpcEndpointsCommand,
  DeleteVpcPeeringConnectionCommand,
  DetachInternetGatewayCommand,
  DisassociateAddressCommand,
  DisassociateIamInstanceProfileCommand,
  DisassociateRouteTableCommand,
  DetachVolumeCommand,
  ReleaseAddressCommand,
  GetConsoleOutputCommand,
  ImportKeyPairCommand,
  ModifyInstanceAttributeCommand,
  ModifyLaunchTemplateCommand,
  ModifySubnetAttributeCommand,
  ModifyVpcEndpointCommand,
  ModifyVpcEndpointServiceConfigurationCommand,
  ModifyVpcEndpointServicePermissionsCommand,
  ModifyVolumeCommand,
  RebootInstancesCommand,
  RegisterImageCommand,
  RejectVpcEndpointConnectionsCommand,
  RejectVpcPeeringConnectionCommand,
  ResourceType,
  RevokeSecurityGroupEgressCommand,
  RevokeSecurityGroupIngressCommand,
  RunInstancesCommand,
  StartInstancesCommand,
  StopInstancesCommand,
  TerminateInstancesCommand,
} from "@aws-sdk/client-ec2"
import {
  type QueryClient,
  useMutation,
  useQueryClient,
} from "@tanstack/react-query"

import { getEc2Client } from "@/lib/aws-client"
import { resolveSubnetCidrs } from "@/lib/subnet-calculator"
import { ec2KeyPairsQueryOptions } from "@/queries/ec2"
import type {
  AttachVolumeFormData,
  CopySnapshotFormData,
  CreateImageParams,
  CreateInstanceParams,
  CreateKeyPairData,
  CreateLaunchTemplateParams,
  CreateLaunchTemplateVersionParams,
  CreatePlacementGroupFormData,
  CreateSecurityGroupFormData,
  CreateSnapshotFormData,
  CreateSubnetFormData,
  CreateVolumeFormData,
  CreateVpcFormData,
  CreateVpcWizardFormData,
  DeleteLaunchTemplateVersionsParams,
  DetachVolumeFormData,
  ImportKeyPairData,
  LaunchTemplateFormData,
  ModifyInstanceTypeFormData,
  ModifyVolumeParams,
  SecurityGroupRuleFormData,
  SetDefaultLaunchTemplateVersionParams,
} from "@/types/ec2"
import type { AssociateInstanceProfileParams } from "@/types/iam"
import { toSdkTags } from "@/types/tags"

const WHITESPACE_REGEX = /\s+/

// Start, stop, terminate and reboot differ only by command; each stays its own
// hook so every button keeps its own pending state.
function useInstanceStateMutation<Output>(
  send: (InstanceIds: string[]) => Promise<Output>,
) {
  const queryClient = useQueryClient()

  return useMutation({
    // One ID from a detail page, or several from a list selection.
    mutationFn: async (instanceIds: string | string[]) =>
      await send(Array.isArray(instanceIds) ? instanceIds : [instanceIds]),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useStartInstance() {
  return useInstanceStateMutation(
    async (InstanceIds) =>
      await getEc2Client().send(new StartInstancesCommand({ InstanceIds })),
  )
}

export function useStopInstance() {
  return useInstanceStateMutation(
    async (InstanceIds) =>
      await getEc2Client().send(new StopInstancesCommand({ InstanceIds })),
  )
}

export function useTerminateInstance() {
  return useInstanceStateMutation(
    async (InstanceIds) =>
      await getEc2Client().send(new TerminateInstancesCommand({ InstanceIds })),
  )
}

export function useRebootInstance() {
  return useInstanceStateMutation(
    async (InstanceIds) =>
      await getEc2Client().send(new RebootInstancesCommand({ InstanceIds })),
  )
}

export function useCreateInstance() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateInstanceParams) => {
      const client = getEc2Client()

      // Only the explicit create path provisions an SG; existing / undefined
      // modes pass through the selected IDs (none by default).
      if (params.securityGroupMode !== "create") {
        return await runInstances(client, params, params.securityGroupIds ?? [])
      }

      const groupId = await createLaunchWizardGroup(client, params)

      try {
        await authorizeLaunchWizardIngress(client, groupId, params)

        return await runInstances(client, params, [groupId])
      } catch (error) {
        // Delete the group so a retry can reuse its name.
        try {
          await client.send(
            new DeleteSecurityGroupCommand({ GroupId: groupId }),
          )
        } catch {
          // The launch error is still the one worth showing.
        }

        throw error
      }
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
    onSettled: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
    },
  })
}

async function runInstances(
  client: ReturnType<typeof getEc2Client>,
  params: CreateInstanceParams,
  securityGroupIds: string[],
) {
  const command = new RunInstancesCommand({
    ImageId: params.imageId || undefined,
    // SAFETY: the SDK sends InstanceType as a plain string, so a type its enum
    // lacks still reaches the server unchanged.
    InstanceType: params.instanceType
      ? // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- see SAFETY above
        (params.instanceType as _InstanceType)
      : undefined,
    KeyName: params.keyName || undefined,
    MinCount: params.count,
    MaxCount: params.count,
    SubnetId: params.subnetId || undefined,
    SecurityGroupIds:
      securityGroupIds.length > 0 ? securityGroupIds : undefined,
    Placement: params.placementGroupName
      ? { GroupName: params.placementGroupName }
      : undefined,
    BlockDeviceMappings: buildBlockDeviceMappings(params),
    TagSpecifications: buildTagSpec(
      ResourceType.instance,
      params.name?.trim(),
      [],
    ),
    // When a template is chosen the backend expands it, then the direct
    // params above overlay it (direct params win, matching AWS).
    LaunchTemplate: params.launchTemplateId
      ? {
          LaunchTemplateId: params.launchTemplateId,
          Version: params.launchTemplateVersion || "$Default",
        }
      : undefined,
  })

  return await client.send(command)
}

// createLaunchWizardGroup creates the launch-wizard SG for "create" mode and
// returns its ID.
async function createLaunchWizardGroup(
  client: ReturnType<typeof getEc2Client>,
  params: CreateInstanceParams,
): Promise<string> {
  const sg = await client.send(
    new CreateSecurityGroupCommand({
      GroupName: params.newSgName,
      Description: params.newSgDescription || "Created by launch wizard",
      VpcId: params.resolvedVpcId,
    }),
  )

  if (!sg.GroupId) {
    throw new Error("Security group was created but no ID was returned")
  }

  return sg.GroupId
}

interface LaunchWizardRuleInput {
  allowPing?: boolean
  allowSsh?: boolean
  allowHttp?: boolean
  allowHttps?: boolean
  ruleSource?: "anywhere" | "custom"
  customCidr?: string
}

// The ticked inbound rules: ping is ICMP echo request (type 8, any code), the
// rest are single TCP ports. Shared with the CLI preview so the two agree.
export function launchWizardPermissions(
  params: LaunchWizardRuleInput,
): IpPermission[] {
  const cidrIp =
    params.ruleSource === "custom" && params.customCidr
      ? params.customCidr
      : "0.0.0.0/0"

  const ports: number[] = [
    ...(params.allowSsh ? [22] : []),
    ...(params.allowHttp ? [80] : []),
    ...(params.allowHttps ? [443] : []),
  ]

  return [
    ...(params.allowPing
      ? [
          {
            IpProtocol: "icmp",
            FromPort: 8,
            ToPort: -1,
            IpRanges: [{ CidrIp: cidrIp }],
          },
        ]
      : []),
    ...ports.map((port) => ({
      IpProtocol: "tcp",
      FromPort: port,
      ToPort: port,
      IpRanges: [{ CidrIp: cidrIp }],
    })),
  ]
}

// authorizeLaunchWizardIngress opens the ticked inbound rules on the new group.
async function authorizeLaunchWizardIngress(
  client: ReturnType<typeof getEc2Client>,
  groupId: string,
  params: CreateInstanceParams,
): Promise<void> {
  const permissions = launchWizardPermissions(params)

  if (permissions.length === 0) {
    return
  }

  await client.send(
    new AuthorizeSecurityGroupIngressCommand({
      GroupId: groupId,
      IpPermissions: permissions,
    }),
  )
}

function buildBlockDeviceMappings(params: CreateInstanceParams) {
  const {
    rootDeviceName,
    rootVolumeSize,
    rootVolumeType,
    rootDeleteOnTermination,
  } = params

  const hasOverride =
    rootVolumeSize !== undefined ||
    rootVolumeType !== undefined ||
    rootDeleteOnTermination !== undefined

  return hasOverride
    ? [
        {
          DeviceName: rootDeviceName,
          Ebs: {
            ...(rootVolumeSize !== undefined && { VolumeSize: rootVolumeSize }),
            ...(rootVolumeType !== undefined && { VolumeType: rootVolumeType }),
            ...(rootDeleteOnTermination !== undefined && {
              DeleteOnTermination: rootDeleteOnTermination,
            }),
          },
        },
      ]
    : undefined
}

const DEFAULT_ROOT_DEVICE_NAME = "/dev/sda1"

// encodeUserData base64-encodes user data (UTF-8 safe). Launch-template user
// data must already be base64 when sent to the API, unlike RunInstances which
// the SDK encodes for us.
function encodeUserData(text: string): string {
  const bytes = new TextEncoder().encode(text)
  let binary = ""

  for (const byte of bytes) {
    binary += String.fromCodePoint(byte)
  }

  return btoa(binary)
}

// buildLaunchTemplateData maps the shared launch-data form subset to the nested
// RequestLaunchTemplateData the SDK expects. A subnet is expressed as the
// primary network interface (templates have no top-level SubnetId); security
// groups attach to that interface, or at the top level when no subnet is set.
export function buildLaunchTemplateData(
  data: Partial<LaunchTemplateFormData>,
): RequestLaunchTemplateData {
  const out: RequestLaunchTemplateData = {}

  if (data.imageId) {
    out.ImageId = data.imageId
  }

  if (data.instanceType) {
    // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: the SDK sends InstanceType as a plain string, so a type its enum lacks still reaches the server
    out.InstanceType = data.instanceType as _InstanceType
  }

  if (data.keyName) {
    out.KeyName = data.keyName
  }

  const sgIds = data.securityGroupIds ?? []

  if (data.subnetId) {
    out.NetworkInterfaces = [
      {
        DeviceIndex: 0,
        SubnetId: data.subnetId,
        Groups: sgIds.length > 0 ? sgIds : undefined,
      },
    ]
  } else if (sgIds.length > 0) {
    out.SecurityGroupIds = sgIds
  }

  if (data.rootVolumeSize !== undefined || data.rootVolumeType !== undefined) {
    out.BlockDeviceMappings = [
      {
        DeviceName: DEFAULT_ROOT_DEVICE_NAME,
        Ebs: {
          ...(data.rootVolumeSize !== undefined && {
            VolumeSize: data.rootVolumeSize,
          }),
          ...(data.rootVolumeType !== undefined && {
            VolumeType: data.rootVolumeType,
          }),
        },
      },
    ]
  }

  if (data.userData) {
    out.UserData = encodeUserData(data.userData)
  }

  return out
}

export function useCreateLaunchTemplate() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateLaunchTemplateParams) => {
      const command = new CreateLaunchTemplateCommand({
        LaunchTemplateName: params.launchTemplateName,
        VersionDescription: params.versionDescription || undefined,
        LaunchTemplateData: buildLaunchTemplateData(params),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "launchTemplates"],
      })
    },
  })
}

export function useCreateLaunchTemplateVersion() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateLaunchTemplateVersionParams) => {
      const command = new CreateLaunchTemplateVersionCommand({
        LaunchTemplateId: params.launchTemplateId,
        SourceVersion: params.sourceVersion || undefined,
        VersionDescription: params.versionDescription || undefined,
        LaunchTemplateData: buildLaunchTemplateData(params),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "launchTemplates"],
      })
      void queryClient.invalidateQueries({
        queryKey: [
          "ec2",
          "launchTemplates",
          params.launchTemplateId,
          "versions",
        ],
      })
    },
  })
}

export function useModifyLaunchTemplate() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: SetDefaultLaunchTemplateVersionParams) => {
      const command = new ModifyLaunchTemplateCommand({
        LaunchTemplateId: params.launchTemplateId,
        DefaultVersion: params.defaultVersion,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "launchTemplates"],
      })
      void queryClient.invalidateQueries({
        queryKey: [
          "ec2",
          "launchTemplates",
          params.launchTemplateId,
          "versions",
        ],
      })
    },
  })
}

export function useDeleteLaunchTemplateVersions() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: DeleteLaunchTemplateVersionsParams) => {
      const command = new DeleteLaunchTemplateVersionsCommand({
        LaunchTemplateId: params.launchTemplateId,
        Versions: params.versions,
      })

      const result = await getEc2Client().send(command)
      // A failed delete comes back as HTTP 200 with the version listed here.
      const failed = result.UnsuccessfullyDeletedLaunchTemplateVersions?.[0]

      if (failed) {
        throw new Error(
          `Version ${failed.VersionNumber} was not deleted: ${failed.ResponseError?.Message ?? failed.ResponseError?.Code ?? "unknown error"}`,
        )
      }

      return result
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "launchTemplates"],
      })
      void queryClient.invalidateQueries({
        queryKey: [
          "ec2",
          "launchTemplates",
          params.launchTemplateId,
          "versions",
        ],
      })
    },
  })
}

export function useDeleteLaunchTemplate() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (launchTemplateId: string) => {
      const command = new DeleteLaunchTemplateCommand({
        LaunchTemplateId: launchTemplateId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "launchTemplates"],
      })
    },
  })
}

export function useCreateKeyPair() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateKeyPairData) => {
      const command = new CreateKeyPairCommand({
        KeyName: params.keyName,
        KeyType: params.keyType,
      })

      const response = await getEc2Client().send(command)

      if (!response.KeyMaterial) {
        // Private key is only ever returned once; missing material means it is unrecoverable.
        throw new Error(
          "Key pair was created but the API returned no private key. The key cannot be recovered — delete it and try again.",
        )
      }

      return response
    },
    onSuccess: () => {
      void queryClient.invalidateQueries(ec2KeyPairsQueryOptions)
    },
  })
}

export function useImportKeyPair() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ImportKeyPairData) => {
      // remove optional comment from ssh key as it breaks the import
      const keyParts = params.publicKeyMaterial.trim().split(WHITESPACE_REGEX)
      const cleanedKey = keyParts.slice(0, 2).join(" ")

      const command = new ImportKeyPairCommand({
        KeyName: params.keyName,
        PublicKeyMaterial: new TextEncoder().encode(cleanedKey),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries(ec2KeyPairsQueryOptions)
    },
  })
}

export function useDeleteKeyPair() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (keyPairId: string) => {
      const command = new DeleteKeyPairCommand({
        KeyPairId: keyPairId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries(ec2KeyPairsQueryOptions)
    },
  })
}

export function useCreateVolume() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateVolumeFormData) => {
      const command = new CreateVolumeCommand({
        Size: params.size,
        AvailabilityZone: params.availabilityZone,
        VolumeType: "gp3",
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "volumes"] })
    },
  })
}

export function useModifyVolume() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ModifyVolumeParams) => {
      const command = new ModifyVolumeCommand({
        VolumeId: params.volumeId,
        Size: params.size,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "volumes"] })
    },
  })
}

export function useDeleteVolume() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (volumeId: string) => {
      const command = new DeleteVolumeCommand({
        VolumeId: volumeId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "volumes"] })
    },
  })
}

export function useCreateSnapshot() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateSnapshotFormData) => {
      const command = new CreateSnapshotCommand({
        VolumeId: params.volumeId,
        Description: params.description || undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "snapshots"] })
    },
  })
}

export function useDeleteSnapshot() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (snapshotId: string) => {
      const command = new DeleteSnapshotCommand({
        SnapshotId: snapshotId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "snapshots"] })
    },
  })
}

export function useCopySnapshot() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CopySnapshotFormData) => {
      const command = new CopySnapshotCommand({
        SourceSnapshotId: params.sourceSnapshotId,
        SourceRegion: params.sourceRegion,
        Description: params.description || undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "snapshots"] })
    },
  })
}

export function useAttachVolume() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: AttachVolumeFormData) => {
      const command = new AttachVolumeCommand({
        VolumeId: params.volumeId,
        InstanceId: params.instanceId,
        Device: params.device || undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "volumes"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useDetachVolume() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: DetachVolumeFormData) => {
      const command = new DetachVolumeCommand({
        VolumeId: params.volumeId,
        InstanceId: params.instanceId || undefined,
        Force: params.force,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "volumes"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useModifyInstanceAttribute() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async ({
      instanceId,
      ...params
    }: ModifyInstanceTypeFormData & { instanceId: string }) => {
      const command = new ModifyInstanceAttributeCommand({
        InstanceId: instanceId,
        InstanceType: { Value: params.instanceType },
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useGetConsoleOutput() {
  return useMutation({
    mutationFn: async (instanceId: string) => {
      const command = new GetConsoleOutputCommand({
        InstanceId: instanceId,
      })

      return await getEc2Client().send(command)
    },
  })
}

export function useCreateImage() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateImageParams) => {
      const command = new CreateImageCommand({
        InstanceId: params.instanceId,
        Name: params.name,
        Description: params.description || undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "images"] })
    },
  })
}

export function useRegisterImage() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      snapshotId: string
      name: string
      description?: string
    }) => {
      const command = new RegisterImageCommand({
        Name: params.name,
        Description: params.description || undefined,
        BlockDeviceMappings: [
          {
            DeviceName: "/dev/sda1",
            Ebs: { SnapshotId: params.snapshotId },
          },
        ],
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "images"] })
    },
  })
}

export function useDeregisterImage() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (imageId: string) => {
      const command = new DeregisterImageCommand({ ImageId: imageId })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "images"] })
    },
  })
}

export function useCreateVpc() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateVpcFormData) => {
      const command = new CreateVpcCommand({
        CidrBlock: params.cidrBlock,
        TagSpecifications: buildTagSpec(
          ResourceType.vpc,
          params.name,
          toSdkTags(params.tags ?? []) ?? [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "vpcs"] })
    },
  })
}

export function useDeleteVpc() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (vpcId: string) => {
      const command = new DeleteVpcCommand({
        VpcId: vpcId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "vpcs"] })
    },
  })
}

export function useCreateSubnet() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateSubnetFormData) => {
      const client = getEc2Client()

      const result = await client.send(
        new CreateSubnetCommand({
          VpcId: params.vpcId,
          CidrBlock: params.cidrBlock,
          AvailabilityZone: params.availabilityZone || undefined,
        }),
      )

      const subnetId = result.Subnet?.SubnetId

      if (params.mapPublicIpOnLaunch && subnetId) {
        await client.send(
          new ModifySubnetAttributeCommand({
            SubnetId: subnetId,
            MapPublicIpOnLaunch: { Value: true },
          }),
        )
      }

      return result
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "subnets"] })
    },
  })
}

export function useDeleteSubnet() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (subnetId: string) => {
      const command = new DeleteSubnetCommand({
        SubnetId: subnetId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "subnets"] })
    },
  })
}

export function useCreatePlacementGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreatePlacementGroupFormData) => {
      const command = new CreatePlacementGroupCommand({
        GroupName: params.groupName,
        Strategy: params.strategy,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "placementGroups"],
      })
    },
  })
}

export function useDeletePlacementGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (groupName: string) => {
      const command = new DeletePlacementGroupCommand({
        GroupName: groupName,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "placementGroups"],
      })
    },
  })
}

export function useCreateSecurityGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateSecurityGroupFormData) => {
      const command = new CreateSecurityGroupCommand({
        GroupName: params.groupName,
        Description: params.description,
        VpcId: params.vpcId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
    },
  })
}

export function useDeleteSecurityGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (groupId: string) => {
      const command = new DeleteSecurityGroupCommand({
        GroupId: groupId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
    },
  })
}

export function useAuthorizeSecurityGroupIngress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (
      params: SecurityGroupRuleFormData & { groupId: string },
    ) => {
      const command = new AuthorizeSecurityGroupIngressCommand({
        GroupId: params.groupId,
        IpPermissions: [
          {
            IpProtocol: params.ipProtocol,
            FromPort: params.fromPort,
            ToPort: params.toPort,
            IpRanges: [{ CidrIp: params.cidrIp }],
          },
        ],
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups", params.groupId],
      })
    },
  })
}

export function useAuthorizeSecurityGroupEgress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (
      params: SecurityGroupRuleFormData & { groupId: string },
    ) => {
      const command = new AuthorizeSecurityGroupEgressCommand({
        GroupId: params.groupId,
        IpPermissions: [
          {
            IpProtocol: params.ipProtocol,
            FromPort: params.fromPort,
            ToPort: params.toPort,
            IpRanges: [{ CidrIp: params.cidrIp }],
          },
        ],
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups", params.groupId],
      })
    },
  })
}

// RevokeSecurityGroupRuleParams identifies a single rule to revoke. The source
// is either a CIDR (cidrIp) or a referenced security group (sourceGroupId) —
// the latter is how AWS expresses the default SG's self-referencing rule.
interface RevokeSecurityGroupRuleParams {
  groupId: string
  ipProtocol: string
  fromPort: number
  toPort: number
  cidrIp?: string
  sourceGroupId?: string
}

function revokeIpPermission(params: RevokeSecurityGroupRuleParams) {
  return {
    IpProtocol: params.ipProtocol,
    FromPort: params.fromPort,
    ToPort: params.toPort,
    ...(params.sourceGroupId
      ? { UserIdGroupPairs: [{ GroupId: params.sourceGroupId }] }
      : { IpRanges: [{ CidrIp: params.cidrIp ?? "" }] }),
  }
}

export function useRevokeSecurityGroupIngress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: RevokeSecurityGroupRuleParams) => {
      const command = new RevokeSecurityGroupIngressCommand({
        GroupId: params.groupId,
        IpPermissions: [revokeIpPermission(params)],
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups", params.groupId],
      })
    },
  })
}

export function useRevokeSecurityGroupEgress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: RevokeSecurityGroupRuleParams) => {
      const command = new RevokeSecurityGroupEgressCommand({
        GroupId: params.groupId,
        IpPermissions: [revokeIpPermission(params)],
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups"],
      })
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "securityGroups", params.groupId],
      })
    },
  })
}

export function useCreateInternetGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params?: { name?: string }) => {
      const command = new CreateInternetGatewayCommand({
        TagSpecifications: buildTagSpec(
          ResourceType.internet_gateway,
          params?.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "internetGateways"],
      })
    },
  })
}

export function useDeleteInternetGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (internetGatewayId: string) => {
      const command = new DeleteInternetGatewayCommand({
        InternetGatewayId: internetGatewayId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "internetGateways"],
      })
    },
  })
}

export function useAttachInternetGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      internetGatewayId: string
      vpcId: string
    }) => {
      const command = new AttachInternetGatewayCommand({
        InternetGatewayId: params.internetGatewayId,
        VpcId: params.vpcId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "internetGateways"],
      })
    },
  })
}

export function useDetachInternetGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      internetGatewayId: string
      vpcId: string
    }) => {
      const command = new DetachInternetGatewayCommand({
        InternetGatewayId: params.internetGatewayId,
        VpcId: params.vpcId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "internetGateways"],
      })
    },
  })
}

export function useAllocateAddress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params?: { name?: string }) => {
      const command = new AllocateAddressCommand({
        Domain: "vpc",
        TagSpecifications: buildTagSpec(
          ResourceType.elastic_ip,
          params?.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
    },
  })
}

export function useReleaseAddress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (allocationId: string) => {
      const command = new ReleaseAddressCommand({ AllocationId: allocationId })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
    },
  })
}

export function useAssociateAddress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      allocationId: string
      instanceId?: string
      networkInterfaceId?: string
    }) => {
      const command = new AssociateAddressCommand({
        AllocationId: params.allocationId,
        InstanceId: params.instanceId,
        NetworkInterfaceId: params.networkInterfaceId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useDisassociateAddress() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (associationId: string) => {
      const command = new DisassociateAddressCommand({
        AssociationId: associationId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useAssociateIamInstanceProfile() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: AssociateInstanceProfileParams) => {
      const command = new AssociateIamInstanceProfileCommand({
        InstanceId: params.instanceId,
        IamInstanceProfile: { Name: params.instanceProfileName },
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: [
          "ec2",
          "iam-instance-profile-associations",
          params.instanceId,
        ],
      })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useDisassociateIamInstanceProfile() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      associationId: string
      instanceId: string
    }) => {
      const command = new DisassociateIamInstanceProfileCommand({
        AssociationId: params.associationId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: (_data, params) => {
      void queryClient.invalidateQueries({
        queryKey: [
          "ec2",
          "iam-instance-profile-associations",
          params.instanceId,
        ],
      })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "instances"] })
    },
  })
}

export function useCreateNatGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      subnetId: string
      allocationId: string
      name?: string
    }) => {
      const command = new CreateNatGatewayCommand({
        SubnetId: params.subnetId,
        AllocationId: params.allocationId,
        TagSpecifications: buildTagSpec(
          ResourceType.natgateway,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "natGateways"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
    },
  })
}

export function useDeleteNatGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (natGatewayId: string) => {
      const command = new DeleteNatGatewayCommand({
        NatGatewayId: natGatewayId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "natGateways"] })
    },
  })
}

// Routes and the map derive their state from a connection, so both refresh.
function invalidatePeering(queryClient: QueryClient) {
  void queryClient.invalidateQueries({
    queryKey: ["ec2", "vpcPeeringConnections"],
  })
  void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
  void queryClient.invalidateQueries({ queryKey: ["topology"] })
}

export function useCreateVpcPeeringConnection() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      vpcId: string
      peerVpcId: string
      peerOwnerId?: string
      name?: string
    }) => {
      const command = new CreateVpcPeeringConnectionCommand({
        VpcId: params.vpcId,
        PeerVpcId: params.peerVpcId,
        PeerOwnerId: params.peerOwnerId,
        TagSpecifications: buildTagSpec(
          ResourceType.vpc_peering_connection,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidatePeering(queryClient)
    },
  })
}

export function useAcceptVpcPeeringConnection() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (connectionId: string) => {
      const command = new AcceptVpcPeeringConnectionCommand({
        VpcPeeringConnectionId: connectionId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidatePeering(queryClient)
    },
  })
}

export function useRejectVpcPeeringConnection() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (connectionId: string) => {
      const command = new RejectVpcPeeringConnectionCommand({
        VpcPeeringConnectionId: connectionId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidatePeering(queryClient)
    },
  })
}

export function useDeleteVpcPeeringConnection() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (connectionId: string) => {
      const command = new DeleteVpcPeeringConnectionCommand({
        VpcPeeringConnectionId: connectionId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidatePeering(queryClient)
    },
  })
}

// An endpoint's routes are derived from it, so routes and the map refresh too.
function invalidateEndpoints(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: ["ec2", "vpcEndpoints"] })
  void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
  void queryClient.invalidateQueries({ queryKey: ["topology"] })
}

export function useCreateVpcEndpoint() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      endpointType: "Gateway" | "GatewayLoadBalancer"
      vpcId: string
      serviceName: string
      // Gateway type only.
      routeTableIds: string[]
      // GatewayLoadBalancer type only.
      subnetIds: string[]
      // Left out for the default full-access policy.
      policyDocument?: string
      name?: string
      // The same for every retry of one request, so a replay creates nothing.
      clientToken: string
    }) => {
      const command = new CreateVpcEndpointCommand({
        ClientToken: params.clientToken,
        VpcEndpointType: params.endpointType,
        VpcId: params.vpcId,
        ServiceName: params.serviceName,
        RouteTableIds:
          params.routeTableIds.length > 0 ? params.routeTableIds : undefined,
        SubnetIds: params.subnetIds.length > 0 ? params.subnetIds : undefined,
        PolicyDocument: params.policyDocument,
        TagSpecifications: buildTagSpec(
          ResourceType.vpc_endpoint,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateEndpoints(queryClient)
    },
  })
}

export function useModifyVpcEndpoint() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      vpcEndpointId: string
      addRouteTableIds?: string[]
      removeRouteTableIds?: string[]
      policyDocument?: string
      resetPolicy?: boolean
    }) => {
      const command = new ModifyVpcEndpointCommand({
        VpcEndpointId: params.vpcEndpointId,
        AddRouteTableIds: params.addRouteTableIds?.length
          ? params.addRouteTableIds
          : undefined,
        RemoveRouteTableIds: params.removeRouteTableIds?.length
          ? params.removeRouteTableIds
          : undefined,
        PolicyDocument: params.policyDocument,
        ResetPolicy: params.resetPolicy === true ? true : undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateEndpoints(queryClient)
    },
  })
}

// One call deletes many endpoints and names each it refused, with AWS's reason.
async function deleteVpcEndpoints(
  ids: readonly string[],
): Promise<ReadonlyMap<string, string>> {
  const result = await getEc2Client().send(
    new DeleteVpcEndpointsCommand({ VpcEndpointIds: [...ids] }),
  )

  return new Map(
    (result.Unsuccessful ?? []).map((item) => [
      item.ResourceId ?? "",
      item.Error?.Message ?? item.Error?.Code ?? "Not deleted",
    ]),
  )
}

export function useDeleteVpcEndpoints() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: deleteVpcEndpoints,
    onSettled: () => {
      invalidateEndpoints(queryClient)
    },
  })
}

// The panel's delete: the same call, with a refusal raised as an error.
export function useDeleteVpcEndpoint() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (endpointId: string) => {
      const refused = await deleteVpcEndpoints([endpointId])
      const reason = refused.get(endpointId)

      if (reason !== undefined) {
        throw new Error(reason)
      }
    },
    onSettled: () => {
      invalidateEndpoints(queryClient)
    },
  })
}

export function useCreateRouteTable() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: { vpcId: string; name?: string }) => {
      const command = new CreateRouteTableCommand({
        VpcId: params.vpcId,
        TagSpecifications: buildTagSpec(
          ResourceType.route_table,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

export function useDeleteRouteTable() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (routeTableId: string) => {
      const command = new DeleteRouteTableCommand({
        RouteTableId: routeTableId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

// Routes derive their state from the gateway and its attachments, so they refresh too.
function invalidateTransitGateways(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: ["ec2", "transitGateways"] })
  void queryClient.invalidateQueries({
    queryKey: ["ec2", "transitGatewayVpcAttachments"],
  })
  void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
}

export function useCreateTransitGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: { name?: string; description?: string }) => {
      const command = new CreateTransitGatewayCommand({
        Description: params.description,
        TagSpecifications: buildTagSpec(
          ResourceType.transit_gateway,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateTransitGateways(queryClient)
    },
  })
}

export function useDeleteTransitGateway() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (transitGatewayId: string) => {
      const command = new DeleteTransitGatewayCommand({
        TransitGatewayId: transitGatewayId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateTransitGateways(queryClient)
    },
  })
}

export function useCreateTransitGatewayVpcAttachment() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      transitGatewayId: string
      vpcId: string
      subnetIds: string[]
      name?: string
    }) => {
      const command = new CreateTransitGatewayVpcAttachmentCommand({
        TransitGatewayId: params.transitGatewayId,
        VpcId: params.vpcId,
        SubnetIds: params.subnetIds,
        TagSpecifications: buildTagSpec(
          ResourceType.transit_gateway_attachment,
          params.name,
          [],
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateTransitGateways(queryClient)
    },
  })
}

export function useDeleteTransitGatewayVpcAttachment() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (attachmentId: string) => {
      const command = new DeleteTransitGatewayVpcAttachmentCommand({
        TransitGatewayAttachmentId: attachmentId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateTransitGateways(queryClient)
    },
  })
}

export function useCreateRoute() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      routeTableId: string
      destinationCidrBlock: string
      gatewayId?: string
      natGatewayId?: string
      vpcPeeringConnectionId?: string
      transitGatewayId?: string
      vpcEndpointId?: string
    }) => {
      const command = new CreateRouteCommand({
        RouteTableId: params.routeTableId,
        DestinationCidrBlock: params.destinationCidrBlock,
        GatewayId: params.gatewayId,
        NatGatewayId: params.natGatewayId,
        VpcPeeringConnectionId: params.vpcPeeringConnectionId,
        TransitGatewayId: params.transitGatewayId,
        VpcEndpointId: params.vpcEndpointId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

export function useDeleteRoute() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      routeTableId: string
      destinationCidrBlock: string
    }) => {
      const command = new DeleteRouteCommand({
        RouteTableId: params.routeTableId,
        DestinationCidrBlock: params.destinationCidrBlock,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

export function useAssociateRouteTable() {
  const queryClient = useQueryClient()

  return useMutation({
    // A subnet association, or an edge association with an internet gateway.
    mutationFn: async (
      params:
        | { routeTableId: string; subnetId: string }
        | { routeTableId: string; gatewayId: string },
    ) => {
      const command = new AssociateRouteTableCommand({
        RouteTableId: params.routeTableId,
        SubnetId: "subnetId" in params ? params.subnetId : undefined,
        GatewayId: "gatewayId" in params ? params.gatewayId : undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

export function useDisassociateRouteTable() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (associationId: string) => {
      const command = new DisassociateRouteTableCommand({
        AssociationId: associationId,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
    },
  })
}

function buildTags(name: string | undefined, extraTags: Tag[]): Tag[] {
  const tags: Tag[] = []

  if (name) {
    tags.push({ Key: "Name", Value: name })
  }

  tags.push(...extraTags)

  return tags
}

function buildTagSpec(
  resourceType: ResourceType,
  name: string | undefined,
  extraTags: Tag[],
): TagSpecification[] | undefined {
  const tags = buildTags(name, extraTags)

  if (tags.length === 0) {
    return undefined
  }

  return [{ ResourceType: resourceType, Tags: tags }]
}

export interface WizardCreatedResource {
  type: string
  id: string | undefined
}

export interface WizardResult {
  vpcId: string | undefined
  created: WizardCreatedResource[]
  error?: Error
  failedStep?: string
}

// Waits for every task before rethrowing the first failure, so a failed
// subnet does not hide the ones still being created.
async function settleAll<T>(tasks: Promise<T>[]): Promise<T[]> {
  const results = await Promise.allSettled(tasks)
  const values: T[] = []

  for (const result of results) {
    if (result.status === "rejected") {
      throw result.reason
    }

    values.push(result.value)
  }

  return values
}

interface WizardContext {
  client: EC2Client
  vpcId: string
  prefix: string | undefined
  extraTags: Tag[]
  created: WizardCreatedResource[]
}

type WizardTier = "Public" | "Private"

// Subnet CIDRs are fixed up front, so the creations run concurrently. Each
// subnet is recorded before its attribute call so a failure report lists every
// subnet that was made. Nothing is rolled back.
async function createWizardSubnets(
  ctx: WizardContext,
  tier: WizardTier,
  subnets: { cidr: string }[],
): Promise<string[]> {
  return await settleAll(
    subnets.map(async ({ cidr }, i) => {
      const name = ctx.prefix
        ? `${ctx.prefix}-subnet-${tier.toLowerCase()}-${i + 1}`
        : undefined

      const result = await ctx.client.send(
        new CreateSubnetCommand({
          VpcId: ctx.vpcId,
          CidrBlock: cidr,
          TagSpecifications: buildTagSpec(
            ResourceType.subnet,
            name,
            ctx.extraTags,
          ),
        }),
      )

      const subnetId = result.Subnet?.SubnetId

      if (!subnetId) {
        throw new Error(
          `${tier} subnet ${i + 1} was created but no subnet ID was returned`,
        )
      }

      ctx.created.push({ type: `${tier} Subnet`, id: subnetId })

      // CreateSubnet leaves auto-assign public IPs off, so without this an
      // instance in a public subnet never gets a routable address.
      if (tier === "Public") {
        await ctx.client.send(
          new ModifySubnetAttributeCommand({
            SubnetId: subnetId,
            MapPublicIpOnLaunch: { Value: true },
          }),
        )
      }

      return subnetId
    }),
  )
}

async function createWizardRouteTable(
  ctx: WizardContext,
  tier: WizardTier,
): Promise<string> {
  const result = await ctx.client.send(
    new CreateRouteTableCommand({
      VpcId: ctx.vpcId,
      TagSpecifications: buildTagSpec(
        ResourceType.route_table,
        ctx.prefix ? `${ctx.prefix}-rtb-${tier.toLowerCase()}` : undefined,
        ctx.extraTags,
      ),
    }),
  )

  const routeTableId = result.RouteTable?.RouteTableId

  if (!routeTableId) {
    throw new Error(`${tier} route table was created but no ID was returned`)
  }

  ctx.created.push({ type: `${tier} Route Table`, id: routeTableId })

  return routeTableId
}

async function associateWizardSubnets(
  ctx: WizardContext,
  routeTableId: string,
  subnetIds: string[],
): Promise<void> {
  await Promise.all(
    subnetIds.map(
      async (subnetId) =>
        await ctx.client.send(
          new AssociateRouteTableCommand({
            RouteTableId: routeTableId,
            SubnetId: subnetId,
          }),
        ),
    ),
  )
}

// Mutable so the caller's failure report names the step that threw.
interface WizardStep {
  current: string
}

async function wireWizardPublicTier(
  ctx: WizardContext,
  step: WizardStep,
  publicSubnetIds: string[],
): Promise<void> {
  step.current = "creating internet gateway"
  const igwName = ctx.prefix ? `${ctx.prefix}-igw` : undefined

  const igwResult = await ctx.client.send(
    new CreateInternetGatewayCommand({
      TagSpecifications: buildTagSpec(
        ResourceType.internet_gateway,
        igwName,
        ctx.extraTags,
      ),
    }),
  )

  const igwId = igwResult.InternetGateway?.InternetGatewayId

  if (!igwId) {
    throw new Error("Internet gateway was created but no ID was returned")
  }

  ctx.created.push({ type: "Internet Gateway", id: igwId })

  step.current = "attaching internet gateway to VPC"
  await ctx.client.send(
    new AttachInternetGatewayCommand({
      InternetGatewayId: igwId,
      VpcId: ctx.vpcId,
    }),
  )

  step.current = "creating public route table"
  const pubRtbId = await createWizardRouteTable(ctx, "Public")

  step.current = "creating default route to internet gateway"
  await ctx.client.send(
    new CreateRouteCommand({
      RouteTableId: pubRtbId,
      DestinationCidrBlock: "0.0.0.0/0",
      GatewayId: igwId,
    }),
  )

  step.current = "associating public subnets with route table"
  await associateWizardSubnets(ctx, pubRtbId, publicSubnetIds)
}

// natSubnetId is set only when a NAT gateway was requested and a public
// subnet exists to host it.
async function wireWizardPrivateTier(
  ctx: WizardContext,
  step: WizardStep,
  privateSubnetIds: string[],
  natSubnetId: string | undefined,
): Promise<void> {
  step.current = "creating private route table"
  const privRtbId = await createWizardRouteTable(ctx, "Private")

  step.current = "associating private subnets with route table"
  await associateWizardSubnets(ctx, privRtbId, privateSubnetIds)

  if (natSubnetId) {
    await createWizardNatRoute(ctx, step, privRtbId, natSubnetId)
  }
}

// NAT gateway for private egress: an Elastic IP plus a NAT gateway in a
// public subnet, then private 0.0.0.0/0 routes to it.
async function createWizardNatRoute(
  ctx: WizardContext,
  step: WizardStep,
  privRtbId: string,
  natSubnetId: string,
): Promise<void> {
  step.current = "allocating Elastic IP for NAT gateway"

  const eipResult = await ctx.client.send(
    new AllocateAddressCommand({
      Domain: "vpc",
      TagSpecifications: buildTagSpec(
        ResourceType.elastic_ip,
        ctx.prefix ? `${ctx.prefix}-eip-nat` : undefined,
        ctx.extraTags,
      ),
    }),
  )

  const allocationId = eipResult.AllocationId

  if (!allocationId) {
    throw new Error(
      "Elastic IP was allocated but no allocation ID was returned",
    )
  }

  ctx.created.push({ type: "Elastic IP", id: allocationId })

  step.current = "creating NAT gateway"

  const natResult = await ctx.client.send(
    new CreateNatGatewayCommand({
      SubnetId: natSubnetId,
      AllocationId: allocationId,
      TagSpecifications: buildTagSpec(
        ResourceType.natgateway,
        ctx.prefix ? `${ctx.prefix}-nat` : undefined,
        ctx.extraTags,
      ),
    }),
  )

  const natGatewayId = natResult.NatGateway?.NatGatewayId

  if (!natGatewayId) {
    throw new Error("NAT gateway was created but no ID was returned")
  }

  ctx.created.push({ type: "NAT Gateway", id: natGatewayId })

  step.current = "creating default route to NAT gateway"
  await ctx.client.send(
    new CreateRouteCommand({
      RouteTableId: privRtbId,
      DestinationCidrBlock: "0.0.0.0/0",
      NatGatewayId: natGatewayId,
    }),
  )
}

export function useCreateVpcWizard() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (
      params: CreateVpcWizardFormData,
    ): Promise<WizardResult> => {
      const client = getEc2Client()
      const created: WizardCreatedResource[] = []
      const prefix = params.autoGenerateNames ? params.namePrefix : undefined

      const extraTags = toSdkTags(params.tags) ?? []

      const step: WizardStep = { current: "creating VPC" }

      try {
        // Create VPC
        const vpcName = prefix ? `${prefix}-vpc` : params.namePrefix

        const vpcResult = await client.send(
          new CreateVpcCommand({
            CidrBlock: params.cidrBlock,
            InstanceTenancy: params.tenancy,
            TagSpecifications: buildTagSpec(
              ResourceType.vpc,
              vpcName,
              extraTags,
            ),
          }),
        )

        const vpcId = vpcResult.Vpc?.VpcId

        if (!vpcId) {
          throw new Error(
            "VPC was created but no VPC ID was returned by the API",
          )
        }

        created.push({ type: "VPC", id: vpcId })

        if (params.mode === "vpc-only") {
          return { vpcId, created }
        }

        const plan = resolveSubnetCidrs(
          params.cidrBlock,
          params.publicSubnetCount,
          params.privateSubnetCount,
          {
            publicCidrs: params.publicSubnetCidrs,
            privateCidrs: params.privateSubnetCidrs,
          },
        )

        const ctx: WizardContext = { client, vpcId, prefix, extraTags, created }

        step.current = "creating public subnets"

        const publicSubnetIds = await createWizardSubnets(
          ctx,
          "Public",
          plan.publicSubnets,
        )

        step.current = "creating private subnets"

        const privateSubnetIds = await createWizardSubnets(
          ctx,
          "Private",
          plan.privateSubnets,
        )

        if (params.publicSubnetCount > 0) {
          await wireWizardPublicTier(ctx, step, publicSubnetIds)
        }

        if (params.privateSubnetCount > 0) {
          await wireWizardPrivateTier(
            ctx,
            step,
            privateSubnetIds,
            params.natGateway === "single" ? publicSubnetIds[0] : undefined,
          )
        }

        return { vpcId, created }
      } catch (error) {
        return {
          vpcId: created.find((r) => r.type === "VPC")?.id,
          created,
          error: error instanceof Error ? error : new Error(String(error)),
          failedStep: `Failed while ${step.current}`,
        }
      }
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["ec2", "vpcs"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "subnets"] })
      void queryClient.invalidateQueries({
        queryKey: ["ec2", "internetGateways"],
      })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "routeTables"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "natGateways"] })
      void queryClient.invalidateQueries({ queryKey: ["ec2", "addresses"] })
    },
  })
}

// A service's connections and permissions sit under its key, and a consumer
// endpoint in this account changes state with its connection.
function invalidateEndpointServices(queryClient: QueryClient) {
  void queryClient.invalidateQueries({
    queryKey: ["ec2", "vpcEndpointServiceConfigurations"],
  })
  void queryClient.invalidateQueries({ queryKey: ["ec2", "vpcEndpoints"] })
}

// Each refused item by its resource ID, with AWS's reason.
function refusals(
  items: readonly UnsuccessfulItem[] | undefined,
): ReadonlyMap<string, string> {
  return new Map(
    (items ?? []).map((item) => [
      item.ResourceId ?? "",
      item.Error?.Message ?? item.Error?.Code ?? "Refused",
    ]),
  )
}

export function useCreateVpcEndpointServiceConfiguration() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      gatewayLoadBalancerArns: string[]
      acceptanceRequired: boolean
      name?: string
      tags: Tag[]
      // The same for every retry of one request, so a replay creates nothing.
      clientToken: string
    }) => {
      const command = new CreateVpcEndpointServiceConfigurationCommand({
        ClientToken: params.clientToken,
        GatewayLoadBalancerArns: params.gatewayLoadBalancerArns,
        AcceptanceRequired: params.acceptanceRequired,
        TagSpecifications: buildTagSpec(
          ResourceType.vpc_endpoint_service,
          params.name,
          params.tags,
        ),
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

export function useModifyVpcEndpointServiceConfiguration() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      serviceId: string
      acceptanceRequired?: boolean
      addGatewayLoadBalancerArns?: string[]
      removeGatewayLoadBalancerArns?: string[]
    }) => {
      const command = new ModifyVpcEndpointServiceConfigurationCommand({
        ServiceId: params.serviceId,
        AcceptanceRequired: params.acceptanceRequired,
        AddGatewayLoadBalancerArns: params.addGatewayLoadBalancerArns?.length
          ? params.addGatewayLoadBalancerArns
          : undefined,
        RemoveGatewayLoadBalancerArns: params.removeGatewayLoadBalancerArns
          ?.length
          ? params.removeGatewayLoadBalancerArns
          : undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

// One call deletes many services and names each it refused, with AWS's reason.
async function deleteVpcEndpointServiceConfigurations(
  ids: readonly string[],
): Promise<ReadonlyMap<string, string>> {
  const result = await getEc2Client().send(
    new DeleteVpcEndpointServiceConfigurationsCommand({ ServiceIds: [...ids] }),
  )

  return refusals(result.Unsuccessful)
}

export function useDeleteVpcEndpointServiceConfigurations() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: deleteVpcEndpointServiceConfigurations,
    onSettled: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

// The panel's delete: the same call, with a refusal raised as an error.
export function useDeleteVpcEndpointServiceConfiguration() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (serviceId: string) => {
      const refused = await deleteVpcEndpointServiceConfigurations([serviceId])
      const reason = refused.get(serviceId)

      if (reason !== undefined) {
        throw new Error(reason)
      }
    },
    onSettled: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

export function useModifyVpcEndpointServicePermissions() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: {
      serviceId: string
      add?: string[]
      remove?: string[]
    }) => {
      const command = new ModifyVpcEndpointServicePermissionsCommand({
        ServiceId: params.serviceId,
        AddAllowedPrincipals: params.add?.length ? params.add : undefined,
        RemoveAllowedPrincipals: params.remove?.length
          ? params.remove
          : undefined,
      })

      return await getEc2Client().send(command)
    },
    onSuccess: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

interface ConnectionChange {
  serviceId: string
  endpointIds: readonly string[]
}

// Accept and reject answer with the endpoints they refused, by endpoint ID.
export function useAcceptVpcEndpointConnections() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async ({ serviceId, endpointIds }: ConnectionChange) => {
      const result = await getEc2Client().send(
        new AcceptVpcEndpointConnectionsCommand({
          ServiceId: serviceId,
          VpcEndpointIds: [...endpointIds],
        }),
      )

      return refusals(result.Unsuccessful)
    },
    onSettled: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}

export function useRejectVpcEndpointConnections() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async ({ serviceId, endpointIds }: ConnectionChange) => {
      const result = await getEc2Client().send(
        new RejectVpcEndpointConnectionsCommand({
          ServiceId: serviceId,
          VpcEndpointIds: [...endpointIds],
        }),
      )

      return refusals(result.Unsuccessful)
    },
    onSettled: () => {
      invalidateEndpointServices(queryClient)
    },
  })
}
