import { useSuspenseQuery } from "@tanstack/react-query"
import { createFileRoute, stripSearchParams } from "@tanstack/react-router"
import { z } from "zod"

import { BackLink } from "@/components/back-link"
import { panelSearchFields } from "@/lib/panel-search"
import { ec2VpcEndpointServiceConfigurationQueryOptions } from "@/queries/ec2"

import { VpcEndpointServiceDetails } from "../-components/vpc-endpoint-service-details"

export const Route = createFileRoute(
  "/_auth/ec2/(vpc-endpoint-services)/describe-vpc-endpoint-service-configurations/$id",
)({
  validateSearch: z.object({ tab: panelSearchFields.tab }),
  search: { middlewares: [stripSearchParams({ tab: "overview" })] },
  loader: async ({ context, params }) => {
    await context.queryClient.query({
      ...ec2VpcEndpointServiceConfigurationQueryOptions(params.id),
      staleTime: "static",
    })
  },
  head: ({ params }) => ({
    meta: [
      {
        title: `${params.id} | Endpoint Service`,
      },
    ],
  }),
  component: VpcEndpointServiceDetail,
})

// The service's own page: the side panel's tabs, laid out for the full width.
function VpcEndpointServiceDetail() {
  const { id } = Route.useParams()
  const { tab } = Route.useSearch()
  const navigate = Route.useNavigate()
  const { data } = useSuspenseQuery(
    ec2VpcEndpointServiceConfigurationQueryOptions(id),
  )
  const service = data.ServiceConfigurations?.[0]

  if (!service?.ServiceId) {
    return (
      <>
        <BackLink to="/ec2/describe-vpc-endpoint-service-configurations">
          Back to endpoint services
        </BackLink>
        <p className="text-muted-foreground">Endpoint service not found.</p>
      </>
    )
  }

  return (
    <VpcEndpointServiceDetails
      layout="page"
      onClose={() => {
        void navigate({
          to: "/ec2/describe-vpc-endpoint-service-configurations",
        })
      }}
      onTabChange={(next) => {
        void navigate({ search: { tab: next }, replace: true })
      }}
      service={service}
      tab={tab}
    />
  )
}
