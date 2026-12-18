import type { VpcEndpointConnection } from "@aws-sdk/client-ec2"
import { useSuspenseQuery } from "@tanstack/react-query"
import { Check } from "lucide-react"
import { useState } from "react"

import { BulkDelete } from "@/components/bulk-delete"
import {
  type DataColumn,
  DataTable,
  type SortState,
} from "@/components/data-table"
import { ErrorBanner } from "@/components/error-banner"
import { SelectionBar } from "@/components/selection-bar"
import { StateBadge } from "@/components/state-badge"
import { RelativeTime } from "@/components/table-cells"
import { Button } from "@/components/ui/button"
import { useRowSelection } from "@/hooks/use-row-selection"
import {
  useAcceptVpcEndpointConnections,
  useRejectVpcEndpointConnections,
} from "@/mutations/ec2"
import { ec2VpcEndpointConnectionsQueryOptions } from "@/queries/ec2"

const COLUMNS: DataColumn<VpcEndpointConnection>[] = [
  {
    id: "endpoint",
    header: "Endpoint ID",
    sortValue: (c) => c.VpcEndpointId,
    cell: (c) => <span className="font-mono text-xs">{c.VpcEndpointId}</span>,
  },
  {
    id: "state",
    header: "State",
    sortValue: (c) => c.VpcEndpointState,
    cell: (c) => <StateBadge state={c.VpcEndpointState} />,
  },
  {
    id: "owner",
    header: "Owner",
    sortValue: (c) => c.VpcEndpointOwner,
    hideBelow: "md",
    cell: (c) => (
      <span className="font-mono text-xs">{c.VpcEndpointOwner}</span>
    ),
  },
  {
    id: "created",
    header: "Created",
    sortValue: (c) => c.CreationTimestamp?.getTime(),
    hideBelow: "lg",
    cell: (c) => <RelativeTime date={c.CreationTimestamp} />,
  },
]

// A list inside a panel has no panel of its own to close.
function noPanel() {
  // Nothing to close.
}

// The endpoints connected to one service. The owner accepts a pending
// connection, and rejects one at any time before it is deleted.
export function EndpointConnectionsTab({ serviceId }: { serviceId: string }) {
  const { data } = useSuspenseQuery(
    ec2VpcEndpointConnectionsQueryOptions(serviceId),
  )
  const connections = data.VpcEndpointConnections ?? []
  const [sort, setSort] = useState<SortState>()
  const [refused, setRefused] = useState<ReadonlyMap<string, string>>(
    () => new Map(),
  )

  const selection = useRowSelection(
    connections.map((c) => c.VpcEndpointId ?? ""),
    false,
    noPanel,
  )

  const accept = useAcceptVpcEndpointConnections()
  const reject = useRejectVpcEndpointConnections()

  async function onAccept() {
    setRefused(new Map())

    let result

    try {
      result = await accept.mutateAsync({
        serviceId,
        endpointIds: selection.ids,
      })
    } catch {
      // Shown above the list through the mutation's error.
      return
    }

    setRefused(result)
    selection.drop(selection.ids.filter((id) => !result.has(id)))
  }

  return (
    <div className="flex flex-col gap-3">
      {accept.error && (
        <ErrorBanner
          error={accept.error}
          msg="Failed to accept endpoint connections"
        />
      )}
      {selection.ids.length > 0 && (
        <SelectionBar
          count={selection.ids.length}
          footer={
            refused.size > 0 && (
              <ul
                aria-label="Connections not accepted"
                className="flex flex-col gap-1 text-xs"
              >
                {[...refused].map(([id, reason]) => (
                  <li key={id}>
                    <span className="font-mono">{id}</span>:{" "}
                    <span className="text-destructive">{reason}</span>
                  </li>
                ))}
              </ul>
            )
          }
          onClear={() => {
            setRefused(new Map())
            selection.clear()
          }}
        >
          <Button
            disabled={accept.isPending}
            onClick={() => {
              void onAccept()
            }}
            size="sm"
            variant="outline"
          >
            <Check data-icon="inline-start" />
            Accept
          </Button>
          <BulkDelete
            deleteMany={async (ids) =>
              await reject.mutateAsync({ serviceId, endpointIds: ids })
            }
            description="Traffic from these endpoints stops. A rejected endpoint stays in its owner's account until the owner deletes it."
            ids={selection.ids}
            noun={["endpoint connection", "endpoint connections"]}
            onDeleted={selection.drop}
            pastVerb="rejected"
            pendingVerb="Rejecting"
            verb="Reject"
          />
        </SelectionBar>
      )}
      <DataTable
        caption="Endpoint connections"
        columns={COLUMNS}
        empty="No endpoints are connected to this service."
        getRowId={(c) => c.VpcEndpointId ?? ""}
        onSelectedChange={selection.onSelectedChange}
        onSortChange={setSort}
        rows={connections}
        selected={selection.selected}
        sort={sort}
      />
    </div>
  )
}
