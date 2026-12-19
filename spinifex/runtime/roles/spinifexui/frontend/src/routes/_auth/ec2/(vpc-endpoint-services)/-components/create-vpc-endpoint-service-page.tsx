import type { LoadBalancer } from "@aws-sdk/client-elastic-load-balancing-v2"
import { zodResolver } from "@hookform/resolvers/zod"
import { useSuspenseQuery } from "@tanstack/react-query"
import { useState } from "react"
import {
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
import { TextField } from "@/components/form-fields"
import { FormLock } from "@/components/form-lock"
import { type SwitchListItem, SwitchList } from "@/components/switch-list"
import { TagsFieldArray } from "@/components/tags-field-array"
import {
  Field,
  FieldDescription,
  FieldError,
  FieldTitle,
} from "@/components/ui/field"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { offerableGatewayLoadBalancers } from "@/lib/vpc-endpoint-services"
import { useCreateVpcEndpointServiceConfiguration } from "@/mutations/ec2"
import { elbv2LoadBalancersQueryOptions } from "@/queries/elbv2"
import {
  type CreateVpcEndpointServiceFormData,
  createVpcEndpointServiceSchema,
} from "@/types/ec2"
import { toSdkTags } from "@/types/tags"

export function loadBalancerItems(
  lbs: readonly LoadBalancer[],
): SwitchListItem[] {
  return lbs.map((lb) => ({
    id: lb.LoadBalancerArn ?? "",
    label: lb.LoadBalancerName ?? lb.LoadBalancerArn ?? "",
    detail: [
      lb.VpcId,
      (lb.AvailabilityZones ?? []).map((az) => az.ZoneName).join(", "),
    ]
      .filter(Boolean)
      .join(" · "),
  }))
}

interface CreateVpcEndpointServicePageProps {
  // Called with the new service's ID once created, or with nothing on cancel.
  onClose: (id?: string) => void
}

export function CreateVpcEndpointServicePage({
  onClose,
}: CreateVpcEndpointServicePageProps) {
  const { data: lbsData } = useSuspenseQuery(elbv2LoadBalancersQueryOptions)
  const createMutation = useCreateVpcEndpointServiceConfiguration()
  const gateways = offerableGatewayLoadBalancers(lbsData.LoadBalancers ?? [])

  const {
    control,
    handleSubmit,
    register,
    setValue,
    formState: { errors, isSubmitting },
  } = useForm<CreateVpcEndpointServiceFormData>({
    resolver: zodResolver(createVpcEndpointServiceSchema),
    defaultValues: {
      name: "",
      gatewayLoadBalancerArns: [],
      acceptanceRequired: true,
      tags: [],
    },
  })

  const values = useWatch({ control })
  const selected = useWatch({ control, name: "gatewayLoadBalancerArns" })
  const [attempt, setAttempt] = useState<{ key: string; token: string }>()

  const onSubmit = async (data: CreateVpcEndpointServiceFormData) => {
    const request = {
      gatewayLoadBalancerArns: data.gatewayLoadBalancerArns,
      acceptanceRequired: data.acceptanceRequired,
      name: data.name?.trim() ?? undefined,
      tags: toSdkTags(data.tags) ?? [],
    }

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

    onClose(result.ServiceConfiguration?.ServiceId)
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
          placeholder="my-inspection-service"
          {...register("name")}
        />

        <PanelSection title="Load balancers">
          <Field>
            <FieldTitle>Gateway Load Balancers</FieldTitle>
            <SwitchList
              emptyText="No active Gateway Load Balancers. Create one first."
              itemLabel="Load balancer"
              items={loadBalancerItems(gateways)}
              mono={false}
              onChange={(next) => {
                setValue("gatewayLoadBalancerArns", next, {
                  shouldValidate: true,
                })
              }}
              scroll
              selected={selected}
            />
            <FieldDescription>
              Consumers can make an endpoint in each Availability Zone of the
              chosen load balancers. A load balancer can be in one service only.
            </FieldDescription>
            <FieldError errors={[errors.gatewayLoadBalancerArns]} />
          </Field>
        </PanelSection>

        <PanelSection title="Settings">
          <Controller
            control={control}
            name="acceptanceRequired"
            render={({ field }) => (
              <Field>
                <div className="flex items-center gap-2">
                  <Switch
                    checked={field.value}
                    id="acceptanceRequired"
                    onCheckedChange={field.onChange}
                  />
                  <Label htmlFor="acceptanceRequired">
                    Acceptance required
                  </Label>
                </div>
                <FieldDescription>
                  {field.value
                    ? "You accept each endpoint connection before traffic flows."
                    : "Every endpoint from an allowed principal connects at once."}
                </FieldDescription>
              </Field>
            )}
          />
        </PanelSection>

        <TagsFieldArray control={control} name="tags" />

        <CliCommandPanel commands={buildCreateServiceCommands(values)} />

        <FormActions
          error={createMutation.error}
          errorMsg="Failed to create endpoint service"
          isPending={createMutation.isPending}
          isSubmitting={isSubmitting}
          onCancel={() => {
            onClose()
          }}
          pendingLabel="Creating…"
          submitLabel="Create endpoint service"
        />
      </FormLock>
    </form>
  )
}

function buildCreateServiceCommands(
  values: DeepPartialSkipArrayKey<CreateVpcEndpointServiceFormData>,
): CliCommand[] {
  const name = values.name?.trim()

  const tags = [
    ...(name ? [{ key: "Name", value: name }] : []),
    ...(values.tags ?? []).filter((t) => t.key),
  ]
    .map((t) => `{Key=${t.key},Value=${t.value ?? ""}}`)
    .join(",")

  const arns = (values.gatewayLoadBalancerArns ?? []).join(" ")

  return [
    {
      label: "Create endpoint service",
      parts: [
        {
          type: "bin",
          value:
            "AWS_PROFILE=spinifex aws ec2 create-vpc-endpoint-service-configuration",
        },
        ...commandFlag(
          "\\\n  --gateway-load-balancer-arns",
          cliPlaceholder(arns, "GatewayLoadBalancerArn"),
        ),
        ...optionalFlag(
          values.acceptanceRequired === false
            ? "\\\n  --no-acceptance-required"
            : "\\\n  --acceptance-required",
          true,
        ),
        ...optionalFlag(
          "\\\n  --tag-specifications",
          tags &&
            shellSingleQuote(
              `ResourceType=vpc-endpoint-service,Tags=[${tags}]`,
            ),
        ),
      ],
    },
  ]
}
