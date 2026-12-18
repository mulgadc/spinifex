import type { ServiceDetail, Subnet } from "@aws-sdk/client-ec2"
import { useQuery } from "@tanstack/react-query"
import { ShieldCheck } from "lucide-react"
import { useState } from "react"
import type { UseFormRegisterReturn } from "react-hook-form"

import { PanelField, PanelFields } from "@/components/detail-panel"
import { type SelectFieldOption, TextField } from "@/components/form-fields"
import { type PickerNotice, PickerNoticeText } from "@/components/picker-notice"
import { Button } from "@/components/ui/button"
import { getNameTag } from "@/lib/utils"
import {
  ec2EndpointServiceByNameQueryOptions,
  ec2SubnetsQueryOptions,
} from "@/queries/ec2"

export const GWLB_SERVICE_TYPE = "GatewayLoadBalancer"

// The service type a verified service offers; endpoint services have one.
export function serviceTypeOf(service: ServiceDetail): string | undefined {
  return service.ServiceType?.[0]?.ServiceType
}

export interface ServiceVerification {
  isFetching: boolean
  error: Error | null
  // The service the name resolved to, once verified.
  service: ServiceDetail | undefined
}

interface GwlbServiceFieldsProps {
  registration: UseFormRegisterReturn<"serviceName">
  error?: { message?: string }
  // Whether the name in the field is the one last verified.
  verifiedCurrent: boolean
  verification: ServiceVerification
  onVerify: () => void
}

// The service name of a Gateway Load Balancer endpoint service, entered by
// hand as the provider shares it, and checked with DescribeVpcEndpointServices.
export function GwlbServiceFields({
  registration,
  error,
  verifiedCurrent,
  verification,
  onVerify,
}: GwlbServiceFieldsProps) {
  const { service } = verification

  return (
    <div className="space-y-4">
      <TextField
        error={error}
        id="serviceName"
        info="The provider of the endpoint service gives you this name. It has the form com.amazonaws.vpce.<region>.vpce-svc-<id>."
        label="Service name"
        placeholder="com.amazonaws.vpce.ap-southeast-2.vpce-svc-0123456789abcdef0"
        {...registration}
      />
      <div>
        <Button
          disabled={verification.isFetching}
          onClick={onVerify}
          size="sm"
          type="button"
          variant="outline"
        >
          <ShieldCheck data-icon="inline-start" />
          {verification.isFetching ? "Verifying…" : "Verify service"}
        </Button>
      </div>
      <VerificationResult
        verification={verification}
        verifiedCurrent={verifiedCurrent}
      />
      {verifiedCurrent && service && (
        <PanelFields>
          <PanelField label="Service type">{serviceTypeOf(service)}</PanelField>
          <PanelField label="Availability Zones">
            {(service.AvailabilityZones ?? []).join(", ")}
          </PanelField>
          <PanelField label="Acceptance required">
            {service.AcceptanceRequired ? "Yes" : "No"}
          </PanelField>
          <PanelField label="Owner" mono>
            {service.Owner}
          </PanelField>
        </PanelFields>
      )}
    </div>
  )
}

function VerificationResult({
  verification,
  verifiedCurrent,
}: {
  verification: ServiceVerification
  verifiedCurrent: boolean
}) {
  if (!verifiedCurrent || verification.isFetching) {
    return null
  }

  if (verification.error) {
    return (
      <PickerNoticeText
        notice={{ tone: "error", text: verification.error.message }}
      />
    )
  }

  const { service } = verification

  if (!service) {
    return null
  }

  if (serviceTypeOf(service) !== GWLB_SERVICE_TYPE) {
    return (
      <PickerNoticeText
        notice={{
          tone: "error",
          text: `This service is of type ${serviceTypeOf(service) ?? "unknown"}, not GatewayLoadBalancer.`,
        }}
      />
    )
  }

  return (
    <PickerNoticeText
      notice={{ tone: "muted", text: "Service name verified." }}
    />
  )
}

export interface SubnetChoices {
  options: SelectFieldOption[]
  // Set when no subnet can be offered, with the reason.
  notice: PickerNotice | undefined
}

interface SubnetsRead {
  data: Subnet[] | undefined
  isPending: boolean
  error: Error | null
}

function subnetOption(subnet: Subnet): SelectFieldOption {
  const detail = [
    getNameTag(subnet.Tags),
    subnet.AvailabilityZone,
    subnet.CidrBlock,
  ].filter(Boolean)

  return {
    value: subnet.SubnetId ?? "",
    label: subnet.SubnetId ?? "",
    detail: ` · ${detail.join(" · ")}`,
  }
}

function muted(text: string): SubnetChoices {
  return { options: [], notice: { tone: "muted", text } }
}

// The subnets of the VPC in a zone the service supports, or why there are none.
export function gwlbSubnetChoices(
  subnets: SubnetsRead,
  vpcId: string,
  zones: readonly string[] | undefined,
): SubnetChoices {
  if (zones === undefined) {
    return muted("Verify the service to choose a subnet.")
  }

  if (!vpcId) {
    return muted("Select a VPC to choose a subnet.")
  }

  if (subnets.isPending) {
    return muted("Loading subnets…")
  }

  if (subnets.error) {
    return {
      options: [],
      notice: {
        tone: "error",
        text: `Could not load subnets: ${subnets.error.message}`,
      },
    }
  }

  const usable = (subnets.data ?? [])
    .filter(
      (s) => s.VpcId === vpcId && zones.includes(s.AvailabilityZone ?? ""),
    )
    .toSorted((a, b) => (a.SubnetId ?? "").localeCompare(b.SubnetId ?? ""))

  if (usable.length === 0) {
    return muted(
      `This VPC has no subnet in a zone the service supports (${zones.join(", ")}).`,
    )
  }

  return { options: usable.map(subnetOption), notice: undefined }
}

export interface GwlbService {
  verification: ServiceVerification
  verifiedCurrent: boolean
  // The name is verified as a Gateway Load Balancer service.
  ready: boolean
  subnetChoices: SubnetChoices
  verify: () => void
  reset: () => void
}

// The verified service and the subnets it can use, read only for this type.
export function useGwlbService(
  enabled: boolean,
  serviceName: string,
  vpcId: string,
): GwlbService {
  const [verifiedName, setVerifiedName] = useState("")

  const query = useQuery({
    ...ec2EndpointServiceByNameQueryOptions(verifiedName),
    enabled: enabled && verifiedName !== "",
  })

  const subnets = useQuery({ ...ec2SubnetsQueryOptions, enabled })

  const verifiedCurrent = verifiedName !== "" && verifiedName === serviceName
  const service = verifiedCurrent ? query.data?.ServiceDetails?.[0] : undefined
  const ready =
    service !== undefined && serviceTypeOf(service) === GWLB_SERVICE_TYPE

  return {
    verification: {
      isFetching: query.isFetching,
      error: verifiedCurrent ? query.error : null,
      service,
    },
    verifiedCurrent,
    ready,
    subnetChoices: gwlbSubnetChoices(
      {
        data: subnets.data?.Subnets,
        isPending: subnets.isPending,
        error: subnets.error,
      },
      vpcId,
      ready ? (service.AvailabilityZones ?? []) : undefined,
    ),
    verify: () => {
      if (serviceName === verifiedName) {
        void query.refetch()
      } else {
        setVerifiedName(serviceName)
      }
    },
    reset: () => {
      setVerifiedName("")
    },
  }
}
