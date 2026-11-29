import {
  ArrowRight,
  CircleCheck,
  CircleX,
  Gauge,
  Network,
  Search,
  ShieldCheck,
} from "lucide-react"
import { useState } from "react"

import { type DataColumn, DataTable } from "@/components/data-table"
import { ErrorBanner } from "@/components/error-banner"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import { Tabs, TabsList, TabsPanel, TabsTab } from "@/components/ui/tabs"
import type { MigrationFlow } from "@/lib/migration/flow"
import {
  useAssessmentResults,
  useStartAssessment,
} from "@/lib/migration/queries"
import { buildResourceMap, displayName } from "@/lib/migration/resource-map"
import type {
  AssessedResource,
  Assessment,
  Connection,
  Verdict,
} from "@/lib/migration/types"
import { cn } from "@/lib/utils"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { ResourceDetail } from "./-components/resource-detail"
import { ResourceMap } from "./-components/resource-map"
import { ResourceStatusBadge } from "./-components/resource-status"

const KIND_LABELS = new Map([
  ["vpc", "VPCs"],
  ["subnet", "Subnets"],
  ["instance", "Instances"],
  ["ebs_volume", "Volumes"],
  ["load_balancer", "Load balancers"],
  ["security_group", "Security groups"],
  ["s3_bucket", "Buckets"],
])

function NeedsConnection() {
  const navigate = useMigrateNavigate()

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle>Connect an AWS account first</CardTitle>
        <CardDescription>
          The assessment reads the account through the connection.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <Button
          onClick={() => {
            navigate("/migrate/connect")
          }}
        >
          Connect
        </Button>
      </CardContent>
    </Card>
  )
}

function StartCard({ connection }: { connection: Connection }) {
  const start = useStartAssessment()
  const region = connection.Region ?? ""

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle variant="icon">
          <Search className="size-3.5" />
          Assess the account
        </CardTitle>
        <CardDescription>
          Spinifex reads every resource in {region} of AWS account{" "}
          {connection.AwsAccountId}, maps how the resources fit together, and
          checks each one against this cluster. Nothing in AWS changes.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {start.error && (
            <ErrorBanner
              error={start.error}
              msg="Could not start the assessment"
            />
          )}
          <div>
            <Button
              disabled={start.isPending}
              onClick={() => {
                start.mutate({
                  ConnectionId: connection.ConnectionId,
                  Regions: [region],
                })
              }}
            >
              Start assessment
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Discovery({ assessment }: { assessment: Assessment }) {
  const counts = Object.entries(assessment.DiscoveredCounts).filter(([kind]) =>
    KIND_LABELS.has(kind),
  )

  const total = Object.values(assessment.DiscoveredCounts).reduce(
    (sum, n) => sum + n,
    0,
  )

  return (
    <Card data-testid="discovery">
      <CardHeader>
        <CardTitle>{assessment.StatusMessage}</CardTitle>
        <CardDescription>
          {total} resources found in {assessment.Regions.join(", ")}
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          <Progress value={assessment.Progress} />
          <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-7">
            {counts.map(([kind, count]) => (
              <div
                className="flex flex-col gap-1 rounded-md border p-3"
                key={kind}
              >
                <span className="text-muted-foreground">
                  {KIND_LABELS.get(kind)}
                </span>
                <span className="text-2xl font-medium tabular-nums">
                  {count}
                </span>
              </div>
            ))}
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

const VERDICT_STYLE: Record<
  Verdict,
  { icon: typeof CircleCheck; className: string }
> = {
  ready: {
    icon: CircleCheck,
    className:
      "border-success-border bg-success-subtle text-success-foreground",
  },
  "ready-with-differences": {
    icon: CircleCheck,
    className:
      "border-success-border bg-success-subtle text-success-foreground",
  },
  blocked: {
    icon: CircleX,
    className: "border-danger-border bg-danger-subtle text-danger-foreground",
  },
}

function VerdictBanner({ assessment }: { assessment: Assessment }) {
  const verdict = assessment.Verdict ?? "blocked"
  const { icon: Icon, className } = VERDICT_STYLE[verdict]
  const counts = assessment.ResourceCounts

  return (
    <div
      className={cn(
        "flex flex-col gap-1 rounded-md border px-4 py-3",
        className,
      )}
      data-testid="verdict"
      data-verdict={verdict}
    >
      <span className="flex items-center gap-2 text-sm font-medium">
        <Icon aria-hidden className="size-4" />
        {assessment.VerdictBanner}
      </span>
      {counts && (
        <span className="text-xs">
          {counts.supported} supported, {counts["supported-with-differences"]}{" "}
          supported with differences, {counts["not-supported"]} not supported.
        </span>
      )}
      {(assessment.Blockers ?? []).length > 0 && (
        <ul className="list-disc pl-5 text-xs">
          {(assessment.Blockers ?? []).map((b) => (
            <li key={b.AwsId}>
              {b.AwsId}: {b.Setting}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

function CapacityWarning({ assessment }: { assessment: Assessment }) {
  const forecast = assessment.CapacityForecast

  if (!forecast) {
    return null
  }

  const tight = forecast.RequiredGiB > forecast.FreeGiB

  return (
    <div
      className="flex items-start gap-2 rounded-md border border-warning-border bg-warning-subtle px-4 py-2 text-xs text-warning-foreground"
      data-testid="capacity"
    >
      <Gauge aria-hidden className="mt-0.5 size-4 shrink-0" />
      <span>
        Capacity forecast: the copy needs about {forecast.RequiredGiB} GiB of
        storage and {forecast.FreeGiB} GiB is free; the instances need{" "}
        {forecast.VCpus} vCPUs and {forecast.MemoryGiB} GiB of memory.{" "}
        {tight ? "The storage may not be sufficient. " : ""}
        This is a forecast. It does not stop the migration.
      </span>
    </div>
  )
}

const COLUMNS: DataColumn<AssessedResource>[] = [
  {
    id: "name",
    header: "Name",
    cell: (r) => displayName(r),
    sortValue: (r) => displayName(r),
  },
  {
    id: "type",
    header: "Terraform type",
    cell: (r) => <span className="font-mono text-xs">{r.TerraformType}</span>,
    sortValue: (r) => r.TerraformType,
  },
  {
    id: "status",
    header: "Status",
    cell: (r) => <ResourceStatusBadge status={r.Status} />,
    sortValue: (r) => r.Status,
  },
  {
    id: "differences",
    header: "Differences",
    cell: (r) => (
      <span className="line-clamp-1 text-muted-foreground">
        {r.Differences[0] ?? ""}
        {r.Differences.length > 1 ? ` (+${r.Differences.length - 1})` : ""}
      </span>
    ),
    hideBelow: "lg",
  },
  {
    id: "id",
    header: "AWS ID",
    cell: (r) => <span className="font-mono text-xs">{r.AwsId}</span>,
    sortValue: (r) => r.AwsId,
    hideBelow: "xl",
  },
]

function Results({ assessment }: { assessment: Assessment }) {
  const results = useAssessmentResults(assessment)
  const navigate = useMigrateNavigate()
  const [selected, setSelected] = useState<string>()
  const [sort, setSort] = useState({ column: "status", desc: true })
  const checked = assessment.Stage === "complete"

  if (results.error) {
    return (
      <ErrorBanner error={results.error} msg="Could not read the results" />
    )
  }

  const resources = results.data?.resources ?? []
  const links = results.data?.links ?? []
  const model = buildResourceMap(resources, links)
  const resource = resources.find((r) => r.AwsId === selected)

  const select = (id: string) => {
    setSelected((current) => (current === id ? undefined : id))
  }

  return (
    <div className="flex flex-col gap-3">
      {checked ? (
        <>
          <VerdictBanner assessment={assessment} />
          <CapacityWarning assessment={assessment} />
        </>
      ) : (
        <Card size="sm">
          <CardContent>
            <div className="flex flex-col gap-2">
              <span className="flex items-center gap-2 text-sm">
                <ShieldCheck aria-hidden className="size-4" />
                {assessment.StatusMessage}
              </span>
              <Progress value={assessment.Progress} />
            </div>
          </CardContent>
        </Card>
      )}

      <div className="flex flex-col gap-3 xl:flex-row xl:items-start">
        <Card className="min-w-0 flex-1">
          <CardHeader>
            <CardTitle variant="icon">
              <Network className="size-3.5" />
              {resources.length} resources in {assessment.Regions.join(", ")}
            </CardTitle>
            <CardDescription>
              Select a resource to see its links
              {checked ? " and its differences" : ""}.
            </CardDescription>
          </CardHeader>
          <CardContent>
            <Tabs defaultValue="map">
              <TabsList>
                <TabsTab value="map">Map</TabsTab>
                <TabsTab value="list">List</TabsTab>
              </TabsList>
              <TabsPanel value="map">
                <ResourceMap
                  checked={checked}
                  model={model}
                  onSelect={select}
                  selected={selected}
                />
              </TabsPanel>
              <TabsPanel value="list">
                <DataTable
                  activeId={selected}
                  caption="Assessed resources"
                  columns={COLUMNS}
                  empty="No resources found."
                  getRowId={(r) => r.AwsId}
                  onRowClick={select}
                  onSortChange={setSort}
                  rows={resources}
                  sort={sort}
                />
              </TabsPanel>
            </Tabs>
          </CardContent>
        </Card>
        {resource && (
          <div className="w-full shrink-0 xl:sticky xl:top-4 xl:w-96">
            <ResourceDetail
              checked={checked}
              links={links}
              onClose={() => {
                setSelected(undefined)
              }}
              resource={resource}
              resources={resources}
            />
          </div>
        )}
      </div>

      {checked && (
        <div>
          <Button
            disabled={assessment.Verdict === "blocked"}
            onClick={() => {
              navigate("/migrate/generate")
            }}
          >
            Generate infrastructure as code
            <ArrowRight data-icon="inline-end" />
          </Button>
        </div>
      )}
    </div>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  const { connection, assessment } = flow

  if (connection?.Status !== "active") {
    return <NeedsConnection />
  }

  if (!assessment) {
    return <StartCard connection={connection} />
  }

  if (assessment.Stage === "discovery") {
    return <Discovery assessment={assessment} />
  }

  return <Results assessment={assessment} />
}

export function AssessmentPage() {
  return (
    <MigratePage
      step="assess"
      subtitle="Map the AWS resources and check what Spinifex can create."
      title="Assess"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
