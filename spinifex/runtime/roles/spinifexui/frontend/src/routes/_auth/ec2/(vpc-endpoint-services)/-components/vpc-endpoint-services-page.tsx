import type { ServiceConfiguration } from "@aws-sdk/client-ec2"
import { Link } from "@tanstack/react-router"
import { Plus } from "lucide-react"
import { type ReactNode, useState } from "react"

import { BulkDelete } from "@/components/bulk-delete"
import { CreatePanel } from "@/components/create-panel"
import {
  type DataColumn,
  DataTable,
  type SortState,
} from "@/components/data-table"
import { PageHeading } from "@/components/page-heading"
import { ResourceView } from "@/components/resource-view"
import { SelectionBar } from "@/components/selection-bar"
import { StateBadge } from "@/components/state-badge"
import { TruncatedText } from "@/components/table-cells"
import { buttonVariants } from "@/components/ui/button"
import { useRowSelection } from "@/hooks/use-row-selection"
import { CLOSED_PANEL, type PanelSearch } from "@/lib/panel-search"
import { getNameTag } from "@/lib/utils"
import { loadBalancerName, serviceType } from "@/lib/vpc-endpoint-services"
import { useDeleteVpcEndpointServiceConfigurations } from "@/mutations/ec2"

import { CreateVpcEndpointServicePage } from "./create-vpc-endpoint-service-page"
import { VpcEndpointServiceDetails } from "./vpc-endpoint-service-details"

function loadBalancerNames(service: ServiceConfiguration): string {
  return (service.GatewayLoadBalancerArns ?? [])
    .map(loadBalancerName)
    .join(", ")
}

const COLUMNS: DataColumn<ServiceConfiguration>[] = [
  {
    id: "service",
    header: "Endpoint service",
    sortValue: (s) => getNameTag(s.Tags) ?? s.ServiceId,
    cell: (s) => {
      const name = getNameTag(s.Tags)
      const id = s.ServiceId ?? ""

      return (
        <Link
          className="group block max-w-72 min-w-0 rounded-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
          from="/ec2/describe-vpc-endpoint-service-configurations/"
          search={(previous) => ({
            ...previous,
            ...CLOSED_PANEL,
            selected: id,
          })}
          to="."
        >
          <span className="block truncate font-medium text-primary group-hover:underline">
            {name ?? id}
          </span>
          {name && (
            <span className="block truncate font-mono text-xs text-muted-foreground">
              {id}
            </span>
          )}
        </Link>
      )
    },
  },
  {
    id: "state",
    header: "State",
    sortValue: (s) => s.ServiceState,
    cell: (s) => <StateBadge state={s.ServiceState} />,
  },
  {
    id: "serviceName",
    header: "Service name",
    sortValue: (s) => s.ServiceName,
    hideBelow: "md",
    cell: (s) => (
      <TruncatedText className="font-mono text-xs" text={s.ServiceName} />
    ),
  },
  {
    id: "type",
    header: "Type",
    sortValue: (s) => serviceType(s),
    hideBelow: "lg",
    cell: (s) => serviceType(s),
  },
  {
    id: "loadBalancers",
    header: "Load balancers",
    sortValue: (s) => loadBalancerNames(s),
    hideBelow: "lg",
    cell: (s) => <TruncatedText text={loadBalancerNames(s)} />,
  },
  {
    id: "acceptance",
    header: "Acceptance required",
    sortValue: (s) => (s.AcceptanceRequired === true ? 1 : 0),
    hideBelow: "xl",
    cell: (s) => (s.AcceptanceRequired === true ? "Yes" : "No"),
  },
]

interface VpcEndpointServicesPageProps {
  services: readonly ServiceConfiguration[]
  search: PanelSearch
  onSearchChange: (search: Partial<PanelSearch>) => void
}

export function VpcEndpointServicesPage({
  services,
  search,
  onSearchChange,
}: VpcEndpointServicesPageProps) {
  const [sort, setSort] = useState<SortState>()

  const open = services.find(
    (s) => search.selected !== "" && s.ServiceId === search.selected,
  )

  const selection = useRowSelection(
    services.map((s) => s.ServiceId ?? ""),
    open !== undefined,
    () => {
      onSearchChange(CLOSED_PANEL)
    },
  )

  const deleteServices = useDeleteVpcEndpointServiceConfigurations()

  const names = new Map(services.map((s) => [s.ServiceId, getNameTag(s.Tags)]))

  let panel: ReactNode = null

  if (search.create) {
    panel = (
      <CreatePanel
        onClose={() => {
          onSearchChange(CLOSED_PANEL)
        }}
        title="Create endpoint service"
      >
        <CreateVpcEndpointServicePage
          onClose={(id) => {
            onSearchChange({ ...CLOSED_PANEL, selected: id ?? "" })
          }}
        />
      </CreatePanel>
    )
  } else if (open?.ServiceId) {
    panel = (
      <VpcEndpointServiceDetails
        key={open.ServiceId}
        onClose={() => {
          onSearchChange(CLOSED_PANEL)
        }}
        onTabChange={(tab) => {
          onSearchChange({ tab })
        }}
        service={open}
        tab={search.tab}
      />
    )
  }

  return (
    <ResourceView panel={panel}>
      <PageHeading
        actions={
          <Link
            className={buttonVariants()}
            from="/ec2/describe-vpc-endpoint-service-configurations/"
            search={(previous) => ({
              ...previous,
              ...CLOSED_PANEL,
              create: true,
            })}
            to="."
          >
            <Plus data-icon="inline-start" />
            Create endpoint service
          </Link>
        }
        subtitle="Offer a Gateway Load Balancer to other VPCs and accounts, which reach it through Gateway Load Balancer endpoints."
        title="Endpoint Services"
      />
      {selection.ids.length > 0 && (
        <SelectionBar count={selection.ids.length} onClear={selection.clear}>
          <BulkDelete
            deleteMany={deleteServices.mutateAsync}
            description="Consumers can no longer connect to these services. EC2 refuses a service that has a pending or available endpoint connection, so reject those connections first."
            ids={selection.ids}
            label={(id) => {
              const name = names.get(id)

              return name ? `${name} (${id})` : id
            }}
            noun={["endpoint service", "endpoint services"]}
            onDeleted={selection.drop}
          />
        </SelectionBar>
      )}
      <DataTable
        activeId={open?.ServiceId}
        caption="Endpoint services"
        columns={COLUMNS}
        empty="No endpoint services yet."
        getRowId={(s) => s.ServiceId ?? ""}
        onRowClick={(id) => {
          onSearchChange({ ...CLOSED_PANEL, selected: id })
        }}
        onSelectedChange={selection.onSelectedChange}
        onSortChange={setSort}
        rows={services}
        selected={selection.selected}
        sort={sort}
      />
    </ResourceView>
  )
}
