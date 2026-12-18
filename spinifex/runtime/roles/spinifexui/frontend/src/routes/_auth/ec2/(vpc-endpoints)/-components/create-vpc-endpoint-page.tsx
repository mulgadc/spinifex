import type { ServiceDetail } from "@aws-sdk/client-ec2"
import { zodResolver } from "@hookform/resolvers/zod"
import { useSuspenseQueries } from "@tanstack/react-query"
import { useState } from "react"
import {
  type Control,
  Controller,
  type DeepPartialSkipArrayKey,
  useForm,
  useWatch,
} from "react-hook-form"

import {
  CliCommandPanel,
  type CliCommand,
  cliPlaceholder,
  commandFlag,
  optionalFlag,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { PanelSection } from "@/components/detail-panel"
import { FormActions } from "@/components/form-actions"
import { SelectField, TextField } from "@/components/form-fields"
import { FormLock } from "@/components/form-lock"
import { PickerNoticeText } from "@/components/picker-notice"
import { Field, FieldDescription, FieldTitle } from "@/components/ui/field"
import { Label } from "@/components/ui/label"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { VpcSelectField } from "@/components/vpc-select-field"
import {
  compactPolicy,
  FULL_ACCESS_POLICY,
  nameTagSpecificationArg,
} from "@/lib/vpc-endpoints"
import { useCreateVpcEndpoint } from "@/mutations/ec2"
import {
  ec2GatewayEndpointServicesQueryOptions,
  ec2VpcsQueryOptions,
} from "@/queries/ec2"
import {
  type CreateVpcEndpointFormData,
  createVpcEndpointSchema,
  VPC_ENDPOINT_TYPES,
  type VpcEndpointTypeValue,
} from "@/types/ec2"

import { GwlbServiceFields, useGwlbService } from "./gwlb-service-fields"
import { PolicyFields } from "./policy-fields"
import { RouteTablePicker } from "./route-table-picker"

interface CreateVpcEndpointPageProps {
  // Called with the new resource's ID once created, or with nothing on cancel.
  onClose: (id?: string) => void
}

function EndpointTypeField({
  control,
  onChange,
}: {
  control: Control<CreateVpcEndpointFormData>
  onChange: (next: VpcEndpointTypeValue) => void
}) {
  return (
    <Field>
      <FieldTitle>Type</FieldTitle>
      <Controller
        control={control}
        name="endpointType"
        render={({ field }) => (
          <RadioGroup
            aria-label="Type"
            onValueChange={(value) => {
              const next = VPC_ENDPOINT_TYPES.find((t) => t === value)

              if (next) {
                onChange(next)
              }
            }}
            value={field.value}
          >
            <Label>
              <RadioGroupItem aria-label="AWS services" value="Gateway" />
              AWS services
            </Label>
            <Label>
              <RadioGroupItem
                aria-label="Endpoint services that use NLBs and GWLBs"
                value="GatewayLoadBalancer"
              />
              Endpoint services that use NLBs and GWLBs
            </Label>
          </RadioGroup>
        )}
      />
    </Field>
  )
}

function GatewayServiceField({
  control,
  services,
}: {
  control: Control<CreateVpcEndpointFormData>
  services: ServiceDetail[]
}) {
  return (
    <SelectField
      control={control}
      description="A gateway endpoint adds a route to the service's prefix list in each chosen route table."
      id="serviceName"
      label="Service"
      name="serviceName"
      notice={
        services.length === 0
          ? {
              tone: "muted",
              text: "This formation does not offer a gateway endpoint service yet.",
            }
          : undefined
      }
      options={services.map((s) => ({
        value: s.ServiceName ?? "",
        label: s.ServiceName ?? "",
        detail: " · Gateway",
      }))}
      placeholder="Select a service"
    />
  )
}

function RouteTablesField({
  vpcId,
  selected,
  onChange,
}: {
  vpcId: string | undefined
  selected: string[]
  onChange: (next: string[]) => void
}) {
  return (
    <Field>
      <FieldTitle>Route tables</FieldTitle>
      {vpcId ? (
        <RouteTablePicker
          onChange={onChange}
          selected={selected}
          vpcId={vpcId}
        />
      ) : (
        <PickerNoticeText
          notice={{
            tone: "muted",
            text: "Select a VPC to choose its route tables.",
          }}
        />
      )}
      <FieldDescription>
        Subnets that use a chosen table reach the service without an internet or
        NAT gateway.
      </FieldDescription>
    </Field>
  )
}

// What the form sends: each type leaves out the fields of the other.
function endpointRequest(
  data: CreateVpcEndpointFormData,
  policySupported: boolean,
) {
  const gwlb = data.endpointType === "GatewayLoadBalancer"

  return {
    endpointType: data.endpointType,
    vpcId: data.vpcId,
    serviceName: data.serviceName.trim(),
    routeTableIds: gwlb ? [] : data.routeTableIds,
    subnetIds: gwlb ? [data.subnetId] : [],
    policyDocument:
      policySupported && data.policy === "custom"
        ? compactPolicy(data.policyDocument)
        : undefined,
    name: data.name?.trim() ?? undefined,
  }
}

function definedIds(ids: (string | undefined)[] | undefined): string[] {
  return (ids ?? []).filter((id): id is string => id !== undefined)
}

export function CreateVpcEndpointPage({ onClose }: CreateVpcEndpointPageProps) {
  const [{ data: vpcsData }, { data: servicesData }] = useSuspenseQueries({
    // Independent of each other, so they are fetched together.
    queries: [ec2VpcsQueryOptions, ec2GatewayEndpointServicesQueryOptions],
  })

  const createMutation = useCreateVpcEndpoint()
  const vpcs = vpcsData.Vpcs ?? []
  const services = servicesData.ServiceDetails ?? []

  // The one gateway service there is needs no choosing.
  const defaultGatewayService =
    services.length === 1 ? (services[0]?.ServiceName ?? "") : ""

  const {
    control,
    handleSubmit,
    register,
    setValue,
    formState: { errors, isSubmitting },
  } = useForm<CreateVpcEndpointFormData>({
    resolver: zodResolver(createVpcEndpointSchema),
    defaultValues: {
      name: "",
      // Without a gateway service, only the other type can be created.
      endpointType: services.length === 0 ? "GatewayLoadBalancer" : "Gateway",
      serviceName: defaultGatewayService,
      vpcId: "",
      routeTableIds: [],
      subnetId: "",
      policy: "full",
      policyDocument: FULL_ACCESS_POLICY,
    },
  })

  const values = useWatch({ control })
  const [attempt, setAttempt] = useState<{ key: string; token: string }>()

  const isGwlb = values.endpointType === "GatewayLoadBalancer"

  const gwlb = useGwlbService(
    isGwlb,
    (values.serviceName ?? "").trim(),
    values.vpcId ?? "",
  )

  const service = services.find((s) => s.ServiceName === values.serviceName)
  // A service that takes a policy is offered only once the gate enforces it.
  const policySupported =
    !isGwlb && service?.VpcEndpointPolicySupported === true

  const changeType = (next: VpcEndpointTypeValue) => {
    setValue("endpointType", next)
    setValue("serviceName", next === "Gateway" ? defaultGatewayService : "")
    setValue("routeTableIds", [])
    setValue("subnetId", "")
    gwlb.reset()
  }

  const onSubmit = async (data: CreateVpcEndpointFormData) => {
    const request = endpointRequest(data, policySupported)

    // A retry of the same request reuses its token; a changed one gets a new one.
    const key = JSON.stringify(request)

    const clientToken =
      attempt?.key === key ? attempt.token : crypto.randomUUID()

    setAttempt({ key, token: clientToken })

    let result

    try {
      result = await createMutation.mutateAsync({ ...request, clientToken })
    } catch {
      // Surfaced beside the submit button through the mutation's error.
      return
    }

    onClose(result.VpcEndpoint?.VpcEndpointId)
  }

  return (
    <form onSubmit={handleSubmit(onSubmit)}>
      <FormLock
        className="space-y-6"
        locked={createMutation.isPending || isSubmitting}
      >
        <TextField
          id="name"
          label="Name (optional)"
          placeholder={isGwlb ? "my-inspection-endpoint" : "my-s3-endpoint"}
          {...register("name")}
        />

        <EndpointTypeField control={control} onChange={changeType} />

        <PanelSection title="Service">
          {isGwlb ? (
            <GwlbServiceFields
              error={errors.serviceName}
              onVerify={() => {
                setValue("subnetId", "")
                gwlb.verify()
              }}
              registration={register("serviceName")}
              verification={gwlb.verification}
              verifiedCurrent={gwlb.verifiedCurrent}
            />
          ) : (
            <GatewayServiceField control={control} services={services} />
          )}
        </PanelSection>

        <PanelSection title="Network">
          <div className="space-y-6">
            <VpcSelectField
              control={control}
              id="vpcId"
              name="vpcId"
              onValueChange={(vpcId) => {
                // Route tables and subnets belong to one VPC; a new VPC clears them.
                setValue("vpcId", vpcId, { shouldValidate: true })
                setValue("routeTableIds", [])
                setValue("subnetId", "")
              }}
              placeholder="Select a VPC"
              vpcs={vpcs}
            />

            {isGwlb ? (
              <SelectField
                control={control}
                description="The endpoint gets one network interface in this subnet. Route traffic to the endpoint to send it through the service."
                id="subnetId"
                label="Subnet"
                name="subnetId"
                notice={gwlb.subnetChoices.notice}
                options={gwlb.subnetChoices.options}
                placeholder="Select a subnet"
              />
            ) : (
              <RouteTablesField
                onChange={(next) => {
                  setValue("routeTableIds", next)
                }}
                selected={definedIds(values.routeTableIds)}
                vpcId={values.vpcId}
              />
            )}
          </div>
        </PanelSection>

        {policySupported && (
          <PanelSection title="Policy">
            <div className="space-y-6">
              <PolicyFields
                document={values.policyDocument ?? ""}
                error={errors.policyDocument}
                mode={values.policy ?? "full"}
                onDocumentChange={(document) => {
                  setValue("policyDocument", document, {
                    shouldValidate: true,
                  })
                }}
                onModeChange={(mode) => {
                  setValue("policy", mode, { shouldValidate: true })
                }}
              />
            </div>
          </PanelSection>
        )}

        <CliCommandPanel
          commands={
            isGwlb
              ? buildCreateGwlbEndpointCommands(values)
              : buildCreateVpcEndpointCommands(values, policySupported)
          }
        />

        <FormActions
          error={createMutation.error}
          errorMsg="Failed to create endpoint"
          isPending={createMutation.isPending}
          isSubmitting={isSubmitting}
          onCancel={() => {
            onClose()
          }}
          pendingLabel="Creating…"
          submitDisabled={isGwlb ? !gwlb.ready : services.length === 0}
          submitLabel="Create endpoint"
        />
      </FormLock>
    </form>
  )
}

export function buildCreateGwlbEndpointCommands(
  values: DeepPartialSkipArrayKey<CreateVpcEndpointFormData>,
): CliCommand[] {
  const tagName = values.name?.trim()

  return [
    {
      label: "Create endpoint",
      parts: [
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws ec2 create-vpc-endpoint",
        },
        ...commandFlag("\\\n  --vpc-endpoint-type", "GatewayLoadBalancer"),
        ...commandFlag(
          "\\\n  --vpc-id",
          cliPlaceholder(values.vpcId ?? "", "VpcId"),
        ),
        ...commandFlag(
          "\\\n  --service-name",
          values.serviceName?.trim()
            ? shellSingleQuote(values.serviceName.trim())
            : "<ServiceName>",
        ),
        ...commandFlag(
          "\\\n  --subnet-ids",
          cliPlaceholder(values.subnetId ?? "", "SubnetId"),
        ),
        ...optionalFlag(
          "\\\n  --tag-specifications",
          tagName ? nameTagSpecificationArg(tagName) : undefined,
        ),
      ],
    },
  ]
}

function buildCreateVpcEndpointCommands(
  values: DeepPartialSkipArrayKey<CreateVpcEndpointFormData>,
  policySupported: boolean,
): CliCommand[] {
  const tagName = values.name?.trim()

  const tables = (values.routeTableIds ?? []).filter(
    (id): id is string => id !== undefined,
  )

  const custom = policySupported && values.policy === "custom"

  return [
    {
      label: "Create endpoint",
      parts: [
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws ec2 create-vpc-endpoint",
        },
        ...commandFlag("\\\n  --vpc-endpoint-type", "Gateway"),
        ...commandFlag(
          "\\\n  --vpc-id",
          cliPlaceholder(values.vpcId ?? "", "VpcId"),
        ),
        ...commandFlag(
          "\\\n  --service-name",
          cliPlaceholder(values.serviceName ?? "", "ServiceName"),
        ),
        ...optionalFlag("\\\n  --route-table-ids", tables.join(" ")),
        ...optionalFlag(
          "\\\n  --policy-document",
          custom
            ? shellSingleQuote(compactPolicy(values.policyDocument ?? ""))
            : undefined,
        ),
        ...optionalFlag(
          "\\\n  --tag-specifications",
          tagName ? nameTagSpecificationArg(tagName) : undefined,
        ),
      ],
    },
  ]
}
