import { createFileRoute, stripSearchParams } from "@tanstack/react-router"
import { z } from "zod"

import { s3BucketObjectsQueryOptions } from "@/queries/s3"
import {
  BROWSER_DEFAULTS,
  type BrowserSearch,
  browserSearchFields,
} from "@/routes/_auth/s3/-components/browser-search"
import { ObjectBrowser } from "@/routes/_auth/s3/-components/object-browser"

export const Route = createFileRoute("/_auth/s3/ls/$bucket/")({
  validateSearch: z.object(browserSearchFields),
  search: { middlewares: [stripSearchParams(BROWSER_DEFAULTS)] },
  loader: async ({ context, params }) => {
    await context.queryClient.query({
      ...s3BucketObjectsQueryOptions(params.bucket, ""),
      staleTime: "static",
    })
  },
  head: ({ params }) => ({
    meta: [
      {
        title: `${params.bucket} | Object Storage`,
      },
    ],
  }),
  component: BucketObjects,
})

function BucketObjects() {
  const { bucket } = Route.useParams()
  const search = Route.useSearch()
  const navigate = Route.useNavigate()

  // Opening or closing a panel adds a history entry, so Back closes it.
  function onSearchChange(next: Partial<BrowserSearch>) {
    void navigate({
      search: (previous) => ({ ...previous, ...next }),
      replace: !("selected" in next),
    })
  }

  return (
    <ObjectBrowser
      bucket={bucket}
      folder=""
      key={bucket}
      onSearchChange={onSearchChange}
      search={search}
    />
  )
}
