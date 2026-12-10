import { useSuspenseQuery } from "@tanstack/react-query"
import { createFileRoute, stripSearchParams } from "@tanstack/react-router"
import { z } from "zod"

import {
  CLOSED_PANEL,
  type PanelSearch,
  panelSearchFields,
} from "@/lib/panel-search"
import { iamGroupsQueryOptions, loadIamGroupDetail } from "@/queries/iam"

import { GroupsPage } from "../-components/groups-page"

export const Route = createFileRoute("/_auth/iam/(groups)/list-groups/")({
  validateSearch: z.object(panelSearchFields),
  // Defaults stay out of the URL, so the plain list keeps its plain address.
  search: { middlewares: [stripSearchParams(CLOSED_PANEL)] },
  loaderDeps: ({ search }) => ({ selected: search.selected }),
  loader: async ({ context, deps }) => {
    // The open panel's queries start beside the list's, so none waits for
    // another. The panel shows their errors, so this start ignores them.
    if (deps.selected !== "") {
      void loadIamGroupDetail(context.queryClient, deps.selected).catch(
        () => null,
      )
    }

    await context.queryClient.query({
      ...iamGroupsQueryOptions,
      staleTime: "static",
    })
  },
  head: () => ({
    meta: [{ title: "Groups | IAM" }],
  }),
  component: Groups,
})

function Groups() {
  const { data } = useSuspenseQuery(iamGroupsQueryOptions)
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
    <GroupsPage
      groups={data.Groups ?? []}
      onSearchChange={onSearchChange}
      search={search}
    />
  )
}
