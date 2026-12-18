import type { ServiceConfiguration } from "@aws-sdk/client-ec2"
import { Link } from "@tanstack/react-router"
import {
  Cable,
  Eye,
  Maximize2,
  Network,
  Pencil,
  SlidersHorizontal,
  Trash2,
  UserCheck,
} from "lucide-react"
import { useState } from "react"

import {
  DetailPanel,
  PanelField,
  PanelFields,
  PanelSection,
} from "@/components/detail-panel"
import { ResourceDeleteDialog } from "@/components/resource-delete-dialog"
import { Ec2Tags } from "@/components/resource-tags"
import { StateBadge } from "@/components/state-badge"
import { Button, buttonVariants } from "@/components/ui/button"
import type { PanelTab } from "@/lib/panel-search"
import { getNameTag } from "@/lib/utils"
import { loadBalancerName, serviceType } from "@/lib/vpc-endpoint-services"
import { useDeleteVpcEndpointServiceConfiguration } from "@/mutations/ec2"

import { AllowPrincipalsTab } from "./allow-principals-tab"
import { EndpointConnectionsTab } from "./endpoint-connections-tab"
import { ManageLoadBalancersForm } from "./manage-load-balancers-form"
import { ModifyAcceptanceForm } from "./modify-acceptance-form"

type OpenForm = "acceptance" | "loadBalancers" | undefined

function LoadBalancers({
  service,
  onManage,
}: {
  service: ServiceConfiguration
  onManage: () => void
}) {
  const arns = service.GatewayLoadBalancerArns ?? []

  return (
    <PanelSection title="Load balancers">
      <div className="flex flex-col gap-3">
        <ul className="flex flex-col gap-1">
          {arns.map((arn) => (
            <li key={arn}>
              <Link
                className="text-sm text-primary hover:underline"
                params={{ id: arn }}
                to="/ec2/describe-load-balancers/$id"
              >
                {loadBalancerName(arn)}
              </Link>
              <span className="block truncate font-mono text-xs text-muted-foreground">
                {arn}
              </span>
            </li>
          ))}
        </ul>
        <div>
          <Button onClick={onManage} size="sm" variant="outline">
            <Network data-icon="inline-start" />
            Associate or disassociate load balancers
          </Button>
        </div>
      </div>
    </PanelSection>
  )
}

function Overview({
  service,
  onOpenForm,
}: {
  service: ServiceConfiguration
  onOpenForm: (form: OpenForm) => void
}) {
  return (
    <>
      <PanelSection title="Details">
        <PanelFields>
          <PanelField copy={service.ServiceId} label="Service ID" mono>
            {service.ServiceId}
          </PanelField>
          <PanelField copy={service.ServiceName} label="Service name" mono>
            {service.ServiceName}
          </PanelField>
          <PanelField label="State">{service.ServiceState}</PanelField>
          <PanelField label="Type">{serviceType(service)}</PanelField>
          <PanelField label="Availability zones">
            {(service.AvailabilityZones ?? []).join(", ")}
          </PanelField>
          <PanelField label="Supported IP address types">
            {(service.SupportedIpAddressTypes ?? []).join(", ")}
          </PanelField>
          <PanelField label="Acceptance required">
            {service.AcceptanceRequired === true ? "Yes" : "No"}
          </PanelField>
        </PanelFields>
        <div className="mt-3">
          <Button
            onClick={() => {
              onOpenForm("acceptance")
            }}
            size="sm"
            variant="outline"
          >
            <Pencil data-icon="inline-start" />
            Modify acceptance setting
          </Button>
        </div>
      </PanelSection>
      <LoadBalancers
        onManage={() => {
          onOpenForm("loadBalancers")
        }}
        service={service}
      />
    </>
  )
}

function Settings({
  service,
  onDeleted,
}: {
  service: ServiceConfiguration
  onDeleted: () => void
}) {
  const id = service.ServiceId ?? ""
  const remove = useDeleteVpcEndpointServiceConfiguration()
  const [confirm, setConfirm] = useState(false)

  return (
    <>
      {/* EC2 keeps a service's tags with its record, which only create sets. */}
      <Ec2Tags
        id={service.ServiceId}
        invalidate={["ec2", "vpcEndpointServiceConfigurations"]}
        readOnly
        tags={service.Tags}
      />
      <PanelSection title="Manage">
        <Button
          disabled={remove.isPending}
          onClick={() => {
            setConfirm(true)
          }}
          size="sm"
          variant="destructive"
        >
          <Trash2 data-icon="inline-start" />
          Delete endpoint service
        </Button>
      </PanelSection>
      <ResourceDeleteDialog
        description={`Delete ${id}? Consumers can no longer connect to it. EC2 refuses the delete while an endpoint connection is pending or available, so reject those connections first.`}
        identifier={id}
        mutation={remove}
        onDeleted={onDeleted}
        onOpenChange={setConfirm}
        open={confirm}
        title="Delete endpoint service"
      />
    </>
  )
}

interface VpcEndpointServiceDetailsProps {
  service: ServiceConfiguration
  tab: PanelTab
  onTabChange: (tab: PanelTab) => void
  // Called on close and after a delete.
  onClose: () => void
  layout?: "auto" | "page"
}

// One endpoint service's details, as the list's side panel or its own page.
export function VpcEndpointServiceDetails({
  service,
  tab,
  onTabChange,
  onClose,
  layout = "auto",
}: VpcEndpointServiceDetailsProps) {
  const id = service.ServiceId ?? ""
  const name = getNameTag(service.Tags)
  const [form, setForm] = useState<OpenForm>()

  const closeForm = () => {
    setForm(undefined)
  }

  return (
    <>
      <DetailPanel
        closeLabel={
          layout === "page"
            ? "Back to endpoint services"
            : "Close endpoint service details"
        }
        fullPage={
          layout === "auto" && (
            <Link
              aria-label="Open endpoint service page"
              className={buttonVariants({ size: "icon-sm", variant: "ghost" })}
              params={{ id }}
              search={{ tab }}
              to="/ec2/describe-vpc-endpoint-service-configurations/$id"
            >
              <Maximize2 />
            </Link>
          )
        }
        label="Endpoint service details"
        layout={layout}
        onClose={onClose}
        onTabChange={onTabChange}
        subtitle={name ? id : undefined}
        summary={<StateBadge state={service.ServiceState} />}
        tab={tab}
        tabs={[
          {
            id: "overview",
            label: "Overview",
            icon: Eye,
            content: <Overview onOpenForm={setForm} service={service} />,
          },
          {
            id: "connections",
            label: "Endpoint connections",
            icon: Cable,
            content: <EndpointConnectionsTab serviceId={id} />,
          },
          {
            id: "principals",
            label: "Allow principals",
            icon: UserCheck,
            content: <AllowPrincipalsTab serviceId={id} />,
          },
          {
            id: "settings",
            label: "Settings",
            icon: SlidersHorizontal,
            content: <Settings onDeleted={onClose} service={service} />,
          },
        ]}
        title={name ?? id}
      />
      {form === "acceptance" && (
        <ModifyAcceptanceForm onClose={closeForm} service={service} />
      )}
      {form === "loadBalancers" && (
        <ManageLoadBalancersForm onClose={closeForm} service={service} />
      )}
    </>
  )
}
