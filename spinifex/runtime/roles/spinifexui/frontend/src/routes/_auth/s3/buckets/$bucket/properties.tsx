import { createFileRoute } from "@tanstack/react-router"

import { BucketPropertiesPage } from "@/routes/_auth/s3/-components/bucket-properties-page"

export const Route = createFileRoute("/_auth/s3/buckets/$bucket/properties")({
  head: ({ params }) => ({
    meta: [
      {
        title: `${params.bucket} properties | Object Storage`,
      },
    ],
  }),
  component: BucketProperties,
})

function BucketProperties() {
  const { bucket } = Route.useParams()

  return <BucketPropertiesPage bucket={bucket} key={bucket} />
}
