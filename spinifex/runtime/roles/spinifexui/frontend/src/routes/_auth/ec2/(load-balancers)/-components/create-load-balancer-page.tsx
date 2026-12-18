import { zodResolver } from "@hookform/resolvers/zod"
import { useSuspenseQueries } from "@tanstack/react-query"
import { useState } from "react"
import {
  Controller,
  type DeepPartialSkipArrayKey,
  type UseFormReturn,
  useForm,
  useWatch,
} from "react-hook-form"

import {
  CliCommandPanel,
  type CliCommand,
  captureId,
  commandFlag,
  optionalFlag,
  variableFlag,
  type CommandPart,
} from "@/components/cli-command-panel"
import { CertificateImportForm } from "@/components/elbv2/certificate-import-form"
import { listenerProtocolDefaults } from "@/components/elbv2/listener-form"
import { subnetSwitchItems } from "@/components/elbv2/subnets-editor"
import { FormActions } from "@/components/form-actions"
import { FormLock } from "@/components/form-lock"
import { SecurityGroupPicker } from "@/components/security-group-picker"
import { SwitchList } from "@/components/switch-list"
import { TagsFieldArray } from "@/components/tags-field-array"
import { Field, FieldError, FieldTitle } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { VpcSelectField } from "@/components/vpc-select-field"
import { WizardFailureBanner } from "@/components/wizard-failure-banner"
import { useCreateLoadBalancerWizard } from "@/mutations/elbv2"
import { acmCertificatesQueryOptions } from "@/queries/acm"
import {
  ec2SecurityGroupsQueryOptions,
  ec2SubnetsQueryOptions,
  ec2VpcsQueryOptions,
} from "@/queries/ec2"
import {
  elbv2SslPoliciesQueryOptions,
  elbv2TargetGroupsQueryOptions,
} from "@/queries/elbv2"
import {
  type CreateLoadBalancerFormData,
  type CreateTargetGroupFormData,
  type LbType,
  type ListenerProtocolValue,
  type TargetGroupProtocol,
  createLoadBalancerSchema,
  createTargetGroupSchema,
  DEFAULT_HEALTH_CHECK,
  defaultProtocolForType,
  isSecureProtocol,
  LB_TYPES,
  protocolsForType,
  targetGroupFitsType,
  targetGroupProtocolFields,
} from "@/types/elbv2"

import { CreateLoadBalancerListenerSection } from "./create-load-balancer-listener-section"

// Beside the button, since the field that failed may be scrolled out of view.
const INVALID_FIELDS = new Error("Fix the highlighted fields above.")

// The target-group protocol the wizard creates for a given listener protocol.
// HTTP and HTTPS both forward to an HTTP target group; secure NLB (TLS) and TCP
// terminate at a TCP one.
function targetGroupProtocolFor(
  protocol: ListenerProtocolValue,
): TargetGroupProtocol {
  if (protocol === "TLS" || protocol === "TCP") {
    return "TCP"
  }

  if (protocol === "UDP") {
    return "UDP"
  }

  if (protocol === "TCP_UDP") {
    return "TCP_UDP"
  }

  return "HTTP"
}

// The protocols of a default target group that the listener can forward to:
// HTTPS terminates at an HTTP group, and TLS at a TCP one.
function targetGroupProtocolsFor(type: LbType): readonly TargetGroupProtocol[] {
  if (type === "gateway") {
    return ["GENEVE"]
  }

  return type === "network"
    ? ["TCP", "UDP", "TLS", "TCP_UDP"]
    : ["HTTP", "HTTPS"]
}

function SchemeField({
  form,
}: {
  form: UseFormReturn<CreateLoadBalancerFormData>
}) {
  return (
    <Field>
      <FieldTitle>Scheme</FieldTitle>
      <Controller
        control={form.control}
        name="scheme"
        render={({ field }) => (
          <RadioGroup
            aria-label="Scheme"
            className="flex w-auto"
            onValueChange={field.onChange}
            value={field.value}
          >
            <Label>
              <RadioGroupItem
                aria-label="Internet-facing"
                value="internet-facing"
              />
              Internet-facing
            </Label>
            <Label>
              <RadioGroupItem aria-label="Internal" value="internal" />
              Internal
            </Label>
          </RadioGroup>
        )}
      />
    </Field>
  )
}

interface CreateLoadBalancerPageProps {
  // Called with the new load balancer's ARN once created, or with nothing on
  // cancel.
  onClose: (arn?: string) => void
}

export function CreateLoadBalancerPage({
  onClose,
}: CreateLoadBalancerPageProps) {
  const [
    { data: vpcsData },
    { data: subnetsData },
    { data: sgsData },
    { data: tgsData },
    { data: certsData },
    { data: sslPoliciesData },
  ] = useSuspenseQueries({
    // Independent of each other, so they are fetched together.
    queries: [
      ec2VpcsQueryOptions,
      ec2SubnetsQueryOptions,
      ec2SecurityGroupsQueryOptions,
      elbv2TargetGroupsQueryOptions,
      acmCertificatesQueryOptions,
      elbv2SslPoliciesQueryOptions,
    ],
  })

  const wizardMutation = useCreateLoadBalancerWizard()

  const [importOpen, setImportOpen] = useState(false)
  const [invalid, setInvalid] = useState(false)

  const vpcs = vpcsData.Vpcs ?? []
  const allSubnets = subnetsData.Subnets ?? []
  const allSgs = sgsData.SecurityGroups ?? []
  const allTgs = tgsData.TargetGroups ?? []
  const certificates = certsData.CertificateSummaryList ?? []
  const sslPolicies = sslPoliciesData.SslPolicies ?? []

  const lbForm = useForm<CreateLoadBalancerFormData>({
    resolver: zodResolver(createLoadBalancerSchema),
    defaultValues: {
      name: "",
      type: "application",
      scheme: "internet-facing",
      vpcId: vpcs[0]?.VpcId ?? "",
      subnetIds: [],
      securityGroupIds: [],
      tags: [],
      listener: {
        protocol: "HTTP",
        port: 80,
        targetGroupMode: "new",
        existingTargetGroupArn: "",
        certificateArn: undefined,
        sslPolicy: undefined,
      },
    },
  })

  const tgForm = useForm<CreateTargetGroupFormData>({
    resolver: zodResolver(createTargetGroupSchema),
    defaultValues: {
      name: "",
      protocol: "HTTP",
      port: 80,
      vpcId: vpcs[0]?.VpcId ?? "",
      healthCheck: { ...DEFAULT_HEALTH_CHECK },
      tags: [],
    },
  })

  const {
    handleSubmit,
    register,
    control,
    setValue,
    getValues,
    formState: { errors, isSubmitting },
  } = lbForm

  const values = useWatch({ control })
  const tgValues = useWatch({ control: tgForm.control })
  const selectedVpc = useWatch({ control, name: "vpcId" })
  const selectedSubnets = useWatch({ control, name: "subnetIds" })
  const selectedSgs = useWatch({ control, name: "securityGroupIds" })
  const lbType = useWatch({ control, name: "type" })
  const listenerProtocol = useWatch({ control, name: "listener.protocol" })
  const tgMode = useWatch({ control, name: "listener.targetGroupMode" })

  const gateway = lbType === "gateway"
  const isSecure = !gateway && isSecureProtocol(listenerProtocol)
  const listenerProtocols = protocolsForType(lbType)
  const targetGroupProtocols = targetGroupProtocolsFor(lbType)

  const vpcSubnets = allSubnets.filter((s) => s.VpcId === selectedVpc)
  const vpcSgs = allSgs.filter((g) => g.VpcId === selectedVpc)
  const vpcTgs = allTgs.filter(
    (tg) =>
      tg.VpcId === selectedVpc && targetGroupFitsType(lbType, tg.Protocol),
  )

  // Keep the inline target group in step with the listener so the wizard
  // submits a compatible pair.
  const syncTargetGroupProtocol = (tgProto: TargetGroupProtocol) => {
    const fields = targetGroupProtocolFields(tgProto, tgForm.getValues())
    tgForm.setValue("protocol", tgProto)
    tgForm.setValue("port", fields.port)
    tgForm.setValue("healthCheck", fields.healthCheck)
  }

  const handleTypeChange = (next: LbType) => {
    setValue("type", next)
    const proto = defaultProtocolForType(next)
    setValue("listener.protocol", proto)
    setValue("listener.port", 80)
    setValue("listener.certificateArn", undefined)
    setValue("listener.sslPolicy", undefined)

    if (next !== "application") {
      setValue("securityGroupIds", [])
    }

    setValue("listener.existingTargetGroupArn", "")
    syncTargetGroupProtocol(
      next === "gateway" ? "GENEVE" : targetGroupProtocolFor(proto),
    )
  }

  const handleProtocolChange = (next: ListenerProtocolValue) => {
    setValue("listener.protocol", next)
    const fields = listenerProtocolDefaults(next, getValues("listener"))
    setValue("listener.port", fields.port)
    setValue("listener.certificateArn", fields.certificateArn)
    setValue("listener.sslPolicy", fields.sslPolicy)
    syncTargetGroupProtocol(targetGroupProtocolFor(next))
  }

  // When the VPC changes, any previously-selected subnets/SGs/TGs from the old
  // VPC must be cleared — they would fail backend validation on submit.
  const handleVpcChange = (newVpcId: string | null = "") => {
    const next = newVpcId ?? ""
    setValue("vpcId", next, { shouldValidate: true })
    setValue("subnetIds", [], { shouldValidate: true })
    setValue("securityGroupIds", [])
    setValue("listener.existingTargetGroupArn", "")
    tgForm.setValue("vpcId", next)
  }

  const onSubmit = async (data: CreateLoadBalancerFormData) => {
    wizardMutation.reset()
    setInvalid(false)

    let newTargetGroup: CreateTargetGroupFormData | undefined

    if (data.listener.targetGroupMode === "new") {
      const tgValid = await tgForm.trigger()

      if (!tgValid) {
        setInvalid(true)

        return
      }

      newTargetGroup = tgForm.getValues()
    }

    let result

    try {
      result = await wizardMutation.mutateAsync({
        lb: {
          name: data.name,
          type: data.type,
          scheme: data.scheme,
          vpcId: data.vpcId,
          subnetIds: data.subnetIds,
          securityGroupIds: data.securityGroupIds,
          tags: data.tags,
        },
        listener: {
          protocol: data.listener.protocol,
          port: data.listener.port,
          targetGroupMode: data.listener.targetGroupMode,
          existingTargetGroupArn: data.listener.existingTargetGroupArn,
          certificateArn: data.listener.certificateArn,
          sslPolicy: data.listener.sslPolicy,
          newTargetGroup,
        },
      })
    } catch {
      // Surfaced beside the submit button through the mutation's error.
      return
    }

    if (!result.error && result.loadBalancerArn) {
      onClose(result.loadBalancerArn)
    }
  }

  // The target group is its own form, so it is checked here too: otherwise its
  // errors appear only after the load balancer's are fixed.
  const onInvalid = () => {
    setInvalid(true)

    if (getValues("listener.targetGroupMode") === "new") {
      void tgForm.trigger()
    }
  }

  return (
    <form onSubmit={handleSubmit(onSubmit, onInvalid)}>
      <FormLock
        className="space-y-6"
        locked={wizardMutation.isPending || isSubmitting}
      >
        <Field>
          <FieldTitle>
            <label htmlFor="lb-name">Name</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.name}
            id="lb-name"
            placeholder="my-load-balancer"
            {...register("name")}
          />
          <FieldError errors={[errors.name]} />
        </Field>

        <Field>
          <FieldTitle>Type</FieldTitle>
          <Controller
            control={control}
            name="type"
            render={({ field }) => (
              <RadioGroup
                aria-label="Type"
                className="flex w-auto"
                onValueChange={(value) => {
                  const next = LB_TYPES.find((type) => type === value)

                  if (next) {
                    handleTypeChange(next)
                  }
                }}
                value={field.value}
              >
                <Label>
                  <RadioGroupItem
                    aria-label="Application Load Balancer"
                    value="application"
                  />
                  Application (ALB)
                </Label>
                <Label>
                  <RadioGroupItem
                    aria-label="Network Load Balancer"
                    value="network"
                  />
                  Network (NLB)
                </Label>
                <Label>
                  <RadioGroupItem
                    aria-label="Gateway Load Balancer"
                    value="gateway"
                  />
                  Gateway (GWLB)
                </Label>
              </RadioGroup>
            )}
          />
        </Field>

        {/* A Gateway Load Balancer has no scheme. */}
        {!gateway && <SchemeField form={lbForm} />}

        <VpcSelectField
          control={control}
          id="lb-vpc"
          name="vpcId"
          onValueChange={handleVpcChange}
          placeholder="Select VPC"
          vpcs={vpcs}
        />

        <Field>
          <FieldTitle>
            {gateway ? "Subnet (select 1)" : "Subnets (select at least 1)"}
          </FieldTitle>
          <SwitchList
            emptyText="No subnets in the selected VPC."
            itemLabel="Subnet"
            items={subnetSwitchItems(vpcSubnets)}
            onChange={(next) => {
              setValue("subnetIds", next, { shouldValidate: true })
            }}
            selected={selectedSubnets}
          />
          <FieldError errors={[errors.subnetIds]} />
        </Field>

        {lbType === "application" && (
          <Field>
            <FieldTitle>Security groups</FieldTitle>
            <SecurityGroupPicker
              emptyText="No security groups in the selected VPC."
              groups={vpcSgs}
              onChange={(next) => {
                setValue("securityGroupIds", next)
              }}
              selected={selectedSgs}
            />
          </Field>
        )}

        <TagsFieldArray control={control} name="tags" />

        <CreateLoadBalancerListenerSection
          certificates={certificates}
          form={lbForm}
          gateway={gateway}
          isSecure={isSecure}
          listenerProtocol={listenerProtocol}
          listenerProtocols={listenerProtocols}
          onImportCertificate={() => {
            setImportOpen(true)
          }}
          onProtocolChange={handleProtocolChange}
          sslPolicies={sslPolicies}
          targetGroupProtocols={targetGroupProtocols}
          tgForm={tgForm}
          tgMode={tgMode}
          vpcTgs={vpcTgs}
          vpcs={vpcs}
        />

        {importOpen && (
          <CertificateImportForm
            onClose={() => {
              setImportOpen(false)
            }}
            onImported={(arn) => {
              setValue("listener.certificateArn", arn, { shouldValidate: true })
            }}
          />
        )}

        <CliCommandPanel commands={buildCreateLbCommands(values, tgValues)} />

        <WizardFailureBanner
          createdHeading="Successfully created resources (clean up manually if needed):"
          result={wizardMutation.data}
        />

        <FormActions
          error={invalid ? INVALID_FIELDS : wizardMutation.error}
          errorMsg={invalid ? undefined : "Failed to create load balancer"}
          isPending={wizardMutation.isPending}
          isSubmitting={isSubmitting}
          onCancel={() => {
            onClose()
          }}
          pendingLabel="Creating…"
          submitLabel="Create Load Balancer"
        />
      </FormLock>
    </form>
  )
}

const LB_ABBREVIATIONS: Record<LbType, string> = {
  application: "ALB",
  network: "NLB",
  gateway: "GWLB",
}

function buildCreateLbCommands(
  values: DeepPartialSkipArrayKey<CreateLoadBalancerFormData>,
  tgValues: DeepPartialSkipArrayKey<CreateTargetGroupFormData>,
): CliCommand[] {
  const lbTypeValue = values.type || "application"
  const gateway = lbTypeValue === "gateway"
  const listener = values.listener ?? {}

  const commands: CliCommand[] = []

  const comment: CommandPart = {
    type: "comment",
    value: `# Create ${LB_ABBREVIATIONS[lbTypeValue]} with listener and default target group\n\n`,
  }

  // Either a create-target-group step (mode=new) or just a TG_ARN= assignment
  if (listener.targetGroupMode === "new") {
    commands.push({
      label: "Create Target Group",
      parts: [
        comment,
        ...captureId(
          "TG_ARN",
          "AWS_PROFILE=spinifex aws elbv2 create-target-group",
          [
            ...commandFlag("\\\n  --name", tgValues.name || "<TG-Name>"),
            ...commandFlag("\\\n  --protocol", tgValues.protocol || "HTTP"),
            ...commandFlag("--port", tgValues.port ?? 80),
            ...commandFlag(
              "\\\n  --target-type instance --vpc-id",
              tgValues.vpcId || "<vpc-id>",
            ),
          ],
          "TargetGroups[0].TargetGroupArn",
        ),
      ],
    })
  } else {
    commands.push({
      label: "Use Existing Target Group",
      parts: [
        comment,
        { type: "variable", value: "TG_ARN=" },
        { type: "value", value: listener.existingTargetGroupArn || "<tg-arn>" },
      ],
    })
  }

  commands.push(
    {
      label: "Create Load Balancer",
      parts: captureId(
        "LB_ARN",
        "AWS_PROFILE=spinifex aws elbv2 create-load-balancer",
        [
          ...commandFlag("\\\n  --name", values.name || "<Name>"),
          ...optionalFlag(
            "\\\n  --scheme",
            !gateway && (values.scheme || "internet-facing"),
          ),
          ...commandFlag("\\\n  --type", lbTypeValue),
          ...optionalFlag("\\\n  --subnets", values.subnetIds?.join(" ")),
          ...optionalFlag(
            "\\\n  --security-groups",
            !gateway && values.securityGroupIds?.join(" "),
          ),
        ],
        "LoadBalancers[0].LoadBalancerArn",
      ),
    },
    {
      label: "Create Listener",
      parts: listenerCommandParts(listener, gateway),
    },
  )

  return commands
}

// A gateway listener has no protocol, port or certificate.
function listenerCommandParts(
  listener: NonNullable<
    DeepPartialSkipArrayKey<CreateLoadBalancerFormData>["listener"]
  >,
  gateway: boolean,
): CommandPart[] {
  const listenerProtocol = listener.protocol || "HTTP"
  const listenerParts: CommandPart[] = [
    { type: "bin", value: "AWS_PROFILE=spinifex aws elbv2 create-listener" },
    ...variableFlag("\\\n  --load-balancer-arn", "LB_ARN"),
    ...optionalFlag("\\\n  --protocol", !gateway && listenerProtocol),
    ...optionalFlag("\\\n  --port", !gateway && (listener.port ?? 80)),
  ]

  if (
    !gateway &&
    isSecureProtocol(listenerProtocol) &&
    listener.certificateArn
  ) {
    listenerParts.push(
      ...commandFlag(
        "\\\n  --certificates",
        `CertificateArn=${listener.certificateArn}`,
      ),
      ...optionalFlag(
        "\\\n  --ssl-policy",
        listenerProtocol === "HTTPS" && listener.sslPolicy,
      ),
    )
  }

  listenerParts.push(
    ...commandFlag(
      "\\\n  --default-actions",
      'Type=forward,TargetGroupArn="$TG_ARN"',
    ),
  )

  return listenerParts
}
