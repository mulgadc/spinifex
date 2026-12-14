import { createFileRoute, stripSearchParams } from "@tanstack/react-router"
import { z } from "zod"

import { ensureTrailingSlash } from "@/lib/utils"
import { s3BucketObjectsQueryOptions } from "@/queries/s3"
import {
  BROWSER_DEFAULTS,
  type BrowserSearch,
  browserSearchFields,
} from "@/routes/_auth/s3/-components/browser-search"
import { ObjectBrowser } from "@/routes/_auth/s3/-components/object-browser"

export const Route = createFileRoute("/_auth/s3/ls/$bucket/$")({
  validateSearch: z.object(browserSearchFields),
  search: { middlewares: [stripSearchParams(BROWSER_DEFAULTS)] },
  loaderDeps: ({ search }) => ({ versions: search.versions }),
  // The versions view lists with its own query, which needs only
  // s3:ListBucketVersions, so ListObjectsV2 is not preloaded for it.
  loader: async ({ context, params, deps }) => {
    if (deps.versions) {
      return
    }

    await context.queryClient.query({
      ...s3BucketObjectsQueryOptions(
        params.bucket,
        ensureTrailingSlash(params._splat ?? ""),
      ),
      staleTime: "static",
    })
  },
  head: ({ params }) => ({
    meta: [
      {
        title: `${params.bucket}/${ensureTrailingSlash(params._splat ?? "")} | Object Storage`,
      },
    ],
  }),
  component: FolderObjects,
})

function FolderObjects() {
  const { bucket, _splat } = Route.useParams()
  const folder = ensureTrailingSlash(_splat ?? "")
  const search = Route.useSearch()
  const navigate = Route.useNavigate()

  function onSearchChange(next: Partial<BrowserSearch>) {
    void navigate({
      search: (previous) => ({ ...previous, ...next }),
      replace: "versions" in next || !("selected" in next),
    })
  }

  // Keyed by folder, so entering another one starts its find and pages afresh.
  return (
    <ObjectBrowser
      bucket={bucket}
      folder={folder}
      key={`${bucket}/${folder}`}
      onSearchChange={onSearchChange}
      search={search}
    />
  )
}
