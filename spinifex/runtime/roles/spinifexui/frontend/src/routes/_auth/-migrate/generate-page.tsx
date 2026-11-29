import { ArrowRight, Download, FileCode } from "lucide-react"
import { useState } from "react"

import { PanelField, PanelFields } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { TextField } from "@/components/form-fields"
import { StateBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import { getRegion } from "@/lib/cluster-config"
import type { MigrationFlow } from "@/lib/migration/flow"
import {
  useAssessmentResults,
  useDownload,
  useGenerateBundle,
} from "@/lib/migration/queries"
import type { Assessment, Bundle, Mappings } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"

function clusterRegion(): string {
  try {
    return getRegion()
  } catch {
    return "local"
  }
}

function defaultMappings(
  assessment: Assessment,
  zones: string[],
  types: string[],
): Mappings {
  const region = clusterRegion()

  return {
    Regions: Object.fromEntries(assessment.Regions.map((r) => [r, region])),
    AvailabilityZones: Object.fromEntries(
      zones.map((z) => [z, `${region}${z.slice(-1)}`]),
    ),
    InstanceTypes: Object.fromEntries(types.map((t) => [t, t])),
  }
}

type Section = keyof Mappings

const SECTIONS: { key: Section; label: string }[] = [
  { key: "Regions", label: "Region" },
  { key: "AvailabilityZones", label: "Availability Zone" },
  { key: "InstanceTypes", label: "Instance type" },
]

function MappingForm({ assessment }: { assessment: Assessment }) {
  const results = useAssessmentResults(assessment)
  const generate = useGenerateBundle()
  const resources = results.data?.resources ?? []

  const zones = [
    ...new Set(resources.flatMap((r) => r.AvailabilityZone ?? [])),
  ].toSorted()

  const types = [
    ...new Set(
      resources.flatMap((r) =>
        r.Kind === "instance" ? (r.Attributes.instance_type ?? []) : [],
      ),
    ),
  ].toSorted()

  const [edits, setEdits] = useState<
    Partial<Record<Section, Record<string, string>>>
  >({})

  const [bucket, setBucket] = useState("s3://spinny-shop-migration")
  const defaults = defaultMappings(assessment, zones, types)

  const mappings: Mappings = {
    Regions: { ...defaults.Regions, ...edits.Regions },
    AvailabilityZones: {
      ...defaults.AvailabilityZones,
      ...edits.AvailabilityZones,
    },
    InstanceTypes: { ...defaults.InstanceTypes, ...edits.InstanceTypes },
  }

  const blocked = assessment.Verdict === "blocked"

  return (
    <Card className="max-w-3xl">
      <CardHeader>
        <CardTitle variant="icon">
          <FileCode className="size-3.5" />
          Generate the Terraform project
        </CardTitle>
        <CardDescription>
          Map each AWS value to its value on this cluster. The bundle goes to an
          S3 bucket in your account on this cluster.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-4">
          {blocked && (
            <ErrorBanner msg="The verdict is blocked. Remove or change these resources in AWS and assess again." />
          )}
          {blocked && (
            <ul className="list-disc pl-5 text-sm">
              {(assessment.Blockers ?? []).map((b) => (
                <li key={b.AwsId}>
                  {b.AwsId}: {b.Setting}
                </li>
              ))}
            </ul>
          )}
          {generate.error && (
            <ErrorBanner
              error={generate.error}
              msg="Could not generate the bundle"
            />
          )}
          {SECTIONS.map((section) => (
            <div className="grid gap-3 sm:grid-cols-2" key={section.key}>
              {Object.entries(mappings[section.key]).map(([from, value]) => (
                <TextField
                  description={`On AWS: ${from}`}
                  id={`map-${section.key}-${from}`}
                  key={from}
                  label={`${section.label} for ${from}`}
                  onChange={(event) => {
                    setEdits((current) => ({
                      ...current,
                      [section.key]: {
                        ...current[section.key],
                        [from]: event.target.value,
                      },
                    }))
                  }}
                  value={value}
                />
              ))}
            </div>
          ))}
          <TextField
            description="An S3 bucket in your account on this cluster."
            id="target-bucket"
            label="Bundle bucket"
            onChange={(event) => {
              setBucket(event.target.value)
            }}
            value={bucket}
          />
          <div>
            <Button
              disabled={blocked || generate.isPending || bucket.trim() === ""}
              onClick={() => {
                generate.mutate({
                  AssessmentId: assessment.AssessmentId,
                  TargetBucketS3Uri: bucket.trim(),
                  Mappings: mappings,
                })
              }}
            >
              Generate bundle
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function BundleCard({ bundle }: { bundle: Bundle }) {
  const download = useDownload()
  const navigate = useMigrateNavigate()
  const done = bundle.Status === "succeeded"

  return (
    <Card className="max-w-3xl" data-testid="bundle">
      <CardHeader>
        <CardTitle>
          <div className="flex items-center justify-between gap-2">
            Terraform bundle
            <StateBadge state={bundle.Status} />
          </div>
        </CardTitle>
        <CardDescription>
          One project: providers.tf, main.tf, variables.tf, imports.tf,
          README.md and DIFFERENCES.md. The copy step adds the copied volume,
          image and bucket IDs; then one apply creates everything.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {!done && <Progress value={bundle.Progress} />}
          {download.error && (
            <ErrorBanner
              error={download.error}
              msg="Could not download the file"
            />
          )}
          {done && (
            <>
              <PanelFields>
                <PanelField label="Bundle" mono>
                  {bundle.BundleS3Uri}
                </PanelField>
                <PanelField label="Differences" mono>
                  {bundle.DifferencesS3Uri}
                </PanelField>
                <PanelField label="SHA-256" mono>
                  {bundle.Sha256}
                </PanelField>
              </PanelFields>
              <div className="flex flex-wrap gap-2">
                <Button
                  onClick={() => {
                    if (bundle.BundleS3Uri) {
                      download.mutate(bundle.BundleS3Uri)
                    }
                  }}
                  variant="outline"
                >
                  <Download data-icon="inline-start" />
                  Download bundle (sample)
                </Button>
                <Button
                  onClick={() => {
                    if (bundle.DifferencesS3Uri) {
                      download.mutate(bundle.DifferencesS3Uri)
                    }
                  }}
                  variant="outline"
                >
                  <Download data-icon="inline-start" />
                  Download DIFFERENCES.md (sample)
                </Button>
                <Button
                  onClick={() => {
                    navigate("/migrate/copy")
                  }}
                >
                  Copy the data
                  <ArrowRight data-icon="inline-end" />
                </Button>
              </div>
            </>
          )}
        </div>
      </CardContent>
    </Card>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  const { assessment, bundle } = flow

  if (assessment?.Status !== "succeeded") {
    return (
      <NeedsStep
        action="Assess"
        description="The bundle is generated from a finished assessment."
        title="Assess the account first"
        to="/migrate/assessment"
      />
    )
  }

  return (
    <div className="flex flex-col gap-4">
      {bundle ? (
        <BundleCard bundle={bundle} />
      ) : (
        <MappingForm assessment={assessment} />
      )}
    </div>
  )
}

export function GeneratePage() {
  return (
    <MigratePage
      step="generate"
      subtitle="Turn the assessment into one Terraform project for this cluster."
      title="Generate"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
