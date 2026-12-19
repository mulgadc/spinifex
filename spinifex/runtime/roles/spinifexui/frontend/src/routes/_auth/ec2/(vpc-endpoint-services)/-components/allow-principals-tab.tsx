import type { AllowedPrincipal } from "@aws-sdk/client-ec2"
import { useSuspenseQuery } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { useState } from "react"

import { BulkDelete } from "@/components/bulk-delete"
import {
  type DataColumn,
  DataTable,
  type SortState,
} from "@/components/data-table"
import { SelectionBar } from "@/components/selection-bar"
import { Button } from "@/components/ui/button"
import { useRowSelection } from "@/hooks/use-row-selection"
import { useModifyVpcEndpointServicePermissions } from "@/mutations/ec2"
import { ec2VpcEndpointServicePermissionsQueryOptions } from "@/queries/ec2"

import { AllowPrincipalForm } from "./allow-principal-form"

const COLUMNS: DataColumn<AllowedPrincipal>[] = [
  {
    id: "principal",
    header: "Principal",
    sortValue: (p) => p.Principal,
    cell: (p) => (
      <span className="font-mono text-xs break-all">{p.Principal}</span>
    ),
  },
  {
    id: "type",
    header: "Type",
    sortValue: (p) => p.PrincipalType,
    hideBelow: "md",
    cell: (p) => p.PrincipalType,
  },
  {
    id: "permission",
    header: "Permission ID",
    sortValue: (p) => p.ServicePermissionId,
    hideBelow: "lg",
    cell: (p) => (
      <span className="font-mono text-xs">{p.ServicePermissionId}</span>
    ),
  },
]

// A list inside a panel has no panel of its own to close.
function noPanel() {
  // Nothing to close.
}

// The principals that can find the service and make an endpoint to it. The
// owner's own account always can.
export function AllowPrincipalsTab({ serviceId }: { serviceId: string }) {
  const { data } = useSuspenseQuery(
    ec2VpcEndpointServicePermissionsQueryOptions(serviceId),
  )
  const principals = data.AllowedPrincipals ?? []
  const [sort, setSort] = useState<SortState>()
  const [adding, setAdding] = useState(false)
  const modify = useModifyVpcEndpointServicePermissions()

  const selection = useRowSelection(
    principals.map((p) => p.Principal ?? ""),
    false,
    noPanel,
  )

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center justify-between gap-2">
        <p className="text-xs text-muted-foreground">
          Your own account can always connect. Add another account&apos;s root,
          a role or a user to let it connect too.
        </p>
        <Button
          onClick={() => {
            setAdding(true)
          }}
          size="sm"
          variant="outline"
        >
          <Plus data-icon="inline-start" />
          Allow principals
        </Button>
      </div>
      {selection.ids.length > 0 && (
        <SelectionBar count={selection.ids.length} onClear={selection.clear}>
          <BulkDelete
            deleteMany={async (ids) => {
              await modify.mutateAsync({ serviceId, remove: [...ids] })

              return new Map()
            }}
            description="These principals can no longer find the service or make a new endpoint to it. Endpoints they already have stay connected."
            ids={selection.ids}
            noun={["principal", "principals"]}
            onDeleted={selection.drop}
            pastVerb="removed"
            pendingVerb="Removing"
            verb="Remove"
          />
        </SelectionBar>
      )}
      <DataTable
        caption="Allowed principals"
        columns={COLUMNS}
        empty="No other principals are allowed."
        getRowId={(p) => p.Principal ?? ""}
        onSelectedChange={selection.onSelectedChange}
        onSortChange={setSort}
        rows={principals}
        selected={selection.selected}
        sort={sort}
      />
      {adding && (
        <AllowPrincipalForm
          onClose={() => {
            setAdding(false)
          }}
          serviceId={serviceId}
        />
      )}
    </div>
  )
}
