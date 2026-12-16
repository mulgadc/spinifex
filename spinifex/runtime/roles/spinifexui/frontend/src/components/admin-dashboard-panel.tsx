import { useQuery } from "@tanstack/react-query"
import { Link, useNavigate } from "@tanstack/react-router"
import {
  ChevronDown,
  ChevronRight,
  Lock,
  Network,
  ServerCog,
} from "lucide-react"
import { type ReactNode, useState } from "react"

import type { SortState } from "@/components/data-table"
import { NodesTable } from "@/components/nodes-table"
import { StatusBadge } from "@/components/state-badge"
import { Badge } from "@/components/ui/badge"
import { buttonVariants } from "@/components/ui/button"
import {
  Card,
  CardAction,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import { useAdmin } from "@/hooks/use-admin"
import { isAuthorizationDenied, retryUnlessDenied } from "@/lib/auth-error"
import { CLOSED_PANEL } from "@/lib/panel-search"
import {
  adminNodesQueryOptions,
  adminVMsQueryOptions,
  type GetNodesOutput,
  type VersionInfo,
} from "@/queries/admin"
import { type NodeFacts, nodeFactsQueryOptions } from "@/queries/nodes"

const ADDONS = [
  { name: "Air-gap Support", key: "airgap" },
  { name: "NVIDIA Bluefield DPU", key: "bluefield" },
  { name: "NVIDIA MIG Support", key: "mig" },
] as const

function Stat({
  label,
  value,
  used,
  total,
}: {
  label: string
  value: ReactNode
  used?: number
  total?: number
}) {
  return (
    <div className="space-y-1.5 rounded-md border p-3">
      <div className="text-muted-foreground">{label}</div>
      <div className="text-base font-medium tabular-nums">{value}</div>
      {total !== undefined && used !== undefined && (
        <Progress aria-label={label} max={total || 1} value={used} />
      )}
    </div>
  )
}

// Unavailable says why a card has no data: a policy denial or another failure.
function Unavailable({ error, what }: { error: Error; what: string }) {
  return (
    <p className="text-xs text-muted-foreground">
      {isAuthorizationDenied(error)
        ? `${what} is not available to this role`
        : `${what} could not be loaded`}
    </p>
  )
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-center justify-between gap-4">
      <span className="text-muted-foreground">{label}</span>
      <span className="min-w-0 truncate">{children}</span>
    </div>
  )
}

// The cluster summary and node table, from the node reads alone.
function ClusterCard({
  nodesData,
  nodesError,
  vms,
  facts,
}: {
  nodesData: GetNodesOutput | undefined
  nodesError: Error | null
  vms: number
  facts: readonly NodeFacts[] | undefined
}) {
  const navigate = useNavigate()
  const [nodesExpanded, setNodesExpanded] = useState(true)
  const [sort, setSort] = useState<SortState>({ column: "name", desc: false })

  const nodes = nodesData?.nodes ?? []
  const clusterMode = nodesData?.cluster_mode ?? "single-node"
  const ready = nodes.filter((n) => n.status === "Ready").length

  const totalVCPU = nodes.reduce((sum, n) => sum + n.total_vcpu, 0)
  const allocVCPU = nodes.reduce((sum, n) => sum + n.alloc_vcpu, 0)
  const totalMem = nodes.reduce((sum, n) => sum + n.total_mem_gb, 0)
  const allocMem = nodes.reduce((sum, n) => sum + n.alloc_mem_gb, 0)

  return (
    <Card>
      <CardHeader>
        <CardTitle variant="icon">
          <ServerCog className="size-3.5" />
          Cluster
          <Badge variant="outline">{clusterMode}</Badge>
        </CardTitle>
        <CardAction>
          <Link
            className={buttonVariants({ variant: "outline", size: "sm" })}
            to="/nodes/topology"
          >
            <Network data-icon="inline-start" />
            Topology
          </Link>
        </CardAction>
      </CardHeader>
      <CardContent>
        {nodesError ? (
          <Unavailable error={nodesError} what="Cluster status" />
        ) : (
          <div className="space-y-4">
            <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
              <Stat label="Nodes ready" value={`${ready} / ${nodes.length}`} />
              <Stat label="Instances" value={vms} />
              <Stat
                label="vCPU allocated"
                total={totalVCPU}
                used={allocVCPU}
                value={`${allocVCPU} / ${totalVCPU}`}
              />
              <Stat
                label="Memory allocated"
                total={totalMem}
                used={allocMem}
                value={`${allocMem.toFixed(1)} / ${totalMem.toFixed(1)} GB`}
              />
            </div>

            {nodes.length > 0 && (
              <div className="space-y-2">
                <button
                  aria-expanded={nodesExpanded}
                  className="flex items-center gap-2 text-sm font-medium"
                  onClick={() => {
                    setNodesExpanded(!nodesExpanded)
                  }}
                  type="button"
                >
                  {nodesExpanded ? (
                    <ChevronDown className="size-3.5" />
                  ) : (
                    <ChevronRight className="size-3.5" />
                  )}
                  Nodes ({nodes.length})
                </button>
                {nodesExpanded && (
                  <NodesTable
                    facts={facts}
                    nodes={nodes}
                    onRowClick={(selected) => {
                      void navigate({
                        to: "/nodes",
                        search: { ...CLOSED_PANEL, selected },
                      })
                    }}
                    onSortChange={setSort}
                    sort={sort}
                  />
                )}
              </div>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  )
}

function BuildCard({
  version,
  versionError,
  region,
}: {
  version: VersionInfo | null
  versionError: Error | null
  region: string | null
}) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>Spinifex</CardTitle>
      </CardHeader>
      <CardContent>
        <div className="space-y-1.5">
          {version && (
            <>
              <Row label="Version">
                <span className="font-mono">{version.version}</span>
              </Row>
              <Row label="Commit">
                <span className="font-mono">{version.commit}</span>
              </Row>
              <Row label="Platform">
                {version.os}/{version.arch}
              </Row>
            </>
          )}
          {versionError && (
            <Unavailable error={versionError} what="Build information" />
          )}
          {region && <Row label="Region">{region}</Row>}
        </div>
      </CardContent>
    </Card>
  )
}

function LicenseCard({
  license,
  versionError,
}: {
  license: string | null
  versionError: Error | null
}) {
  const isOpenSource = license === "open-source"

  return (
    <Card>
      <CardHeader>
        <CardTitle>License &amp; Support</CardTitle>
        {license && (
          <CardAction>
            <Badge variant={isOpenSource ? "secondary" : "outline"}>
              {isOpenSource ? "Open Source (AGPLv3)" : "Commercial"}
            </Badge>
          </CardAction>
        )}
      </CardHeader>
      <CardContent>
        {versionError && (
          <Unavailable error={versionError} what="License information" />
        )}
        {license && (
          <div className="space-y-1.5">
            <Row label="Support">{isOpenSource ? "Community" : "Standard"}</Row>
            {ADDONS.map((addon) => (
              <Row key={addon.key} label={addon.name}>
                {isOpenSource ? (
                  <Lock
                    aria-label="Commercial only"
                    className="size-3 text-muted-foreground"
                  />
                ) : (
                  <StatusBadge tone="success">active</StatusBadge>
                )}
              </Row>
            ))}
            {isOpenSource && (
              <a
                className="block pt-1 text-xs font-medium text-primary hover:underline"
                href="https://mulgadc.com/purchase"
                rel="noopener noreferrer"
                target="_blank"
              >
                Upgrade to Commercial &rarr;
              </a>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  )
}

// The operator's view of the cluster: capacity at a glance, the nodes in the
// same table as the Nodes page, then the build and its licence. Each card
// shows its own failure, so a denied read leaves the others usable.
export function AdminDashboardPanel() {
  const { isAdmin, hostedOperator, version, versionError, license } = useAdmin()
  const admitted = isAdmin || hostedOperator

  const { data: nodesData, error: nodesError } = useQuery({
    ...adminNodesQueryOptions,
    enabled: admitted,
    retry: retryUnlessDenied,
  })

  const { data: vmsData } = useQuery({
    ...adminVMsQueryOptions,
    enabled: admitted,
    retry: retryUnlessDenied,
  })

  const { data: factsData } = useQuery({
    ...nodeFactsQueryOptions,
    enabled: admitted,
    retry: retryUnlessDenied,
  })

  // Wait for the first answer, so the panel does not open on empty figures.
  const settled = [nodesData, nodesError, version, versionError].some(
    (x) => x !== undefined && x !== null,
  )

  if (!admitted || !settled) {
    return null
  }

  return (
    <div className="mb-6 space-y-4">
      <ClusterCard
        facts={factsData?.nodes}
        nodesData={nodesData}
        nodesError={nodesError}
        vms={vmsData?.vms.length ?? 0}
      />

      <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
        <BuildCard
          region={nodesData?.nodes[0]?.region ?? null}
          version={version}
          versionError={versionError}
        />
        <LicenseCard license={license} versionError={versionError} />
      </div>
    </div>
  )
}
