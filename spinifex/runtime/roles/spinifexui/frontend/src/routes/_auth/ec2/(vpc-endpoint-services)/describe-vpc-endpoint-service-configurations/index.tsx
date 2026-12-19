import { useSuspenseQuery } from "@tanstack/react-query"
import { createFileRoute, stripSearchParams } from "@tanstack/react-router"
import { z } from "zod"

import {
  CLOSED_PANEL,
  type PanelSearch,
  panelSearchFields,
} from "@/lib/panel-search"
import { ec2VpcEndpointServiceConfigurationsQueryOptions } from "@/queries/ec2"

import { VpcEndpointServicesPage } from "../-components/vpc-endpoint-services-page"

const searchSchema = z.object(panelSearchFields)

export const Route = createFileRoute(
  "/_auth/ec2/(vpc-endpoint-services)/describe-vpc-endpoint-service-configurations/",
)({
  validateSearch: searchSchema,
  // Defaults stay out of the URL, so the plain list keeps its plain address.
  search: { middlewares: [stripSearchParams(CLOSED_PANEL)] },
  loader: async ({ context }) => {
    await context.queryClient.query({
      ...ec2VpcEndpointServiceConfigurationsQueryOptions,
      staleTime: "static",
    })
  },
  head: () => ({
    meta: [
      {
        title: "Endpoint Services | EC2",
      },
    ],
  }),
  component: VpcEndpointServices,
})

function VpcEndpointServices() {
  const { data } = useSuspenseQuery(
    ec2VpcEndpointServiceConfigurationsQueryOptions,
  )
  const search = Route.useSearch()
  const navigate = Route.useNavigate()

  // Opening or closing a panel adds a history entry, so Back closes it.
  function onSearchChange(next: Partial<PanelSearch>) {
    void navigate({
      search: (previous) => ({ ...previous, ...next }),
      replace: !("selected" in next || "create" in next),
    })
  }

  return (
    <VpcEndpointServicesPage
      onSearchChange={onSearchChange}
      search={search}
      services={data.ServiceConfigurations ?? []}
    />
  )
}
