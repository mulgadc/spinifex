import { createFileRoute, redirect } from "@tanstack/react-router"

// The form opens in the list's side panel; this address is kept for links.
export const Route = createFileRoute(
  "/_auth/ec2/(vpc-endpoint-services)/create-vpc-endpoint-service-configuration",
)({
  beforeLoad: () => {
    throw redirect({
      to: "/ec2/describe-vpc-endpoint-service-configurations",
      search: { create: true },
    })
  },
})
