import { useQuery } from "@tanstack/react-query"
import { useState } from "react"

import {
  type CliCommand,
  CliCommandPanel,
  commandFlag,
} from "@/components/cli-command-panel"
import {
  PanelField,
  PanelFields,
  PanelSection,
} from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { FormActions } from "@/components/form-actions"
import { FormLock } from "@/components/form-lock"
import { InlineTags } from "@/components/inline-tags"
import { PageHeading } from "@/components/page-heading"
import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { Skeleton } from "@/components/ui/skeleton"
import { usePutBucketVersioning } from "@/mutations/s3"
import { useS3BucketTagWriter } from "@/mutations/tags"
import {
  type BucketVersioning,
  s3BucketLocationQueryOptions,
  s3BucketTaggingQueryOptions,
  s3BucketVersioningQueryOptions,
} from "@/queries/s3"

import { BucketCorsSection } from "./bucket-cors-section"
import { BucketSectionNav } from "./bucket-section-nav"

type VersioningChoice = Exclude<BucketVersioning, "Disabled">

function Loading() {
  return <Skeleton className="h-6 w-48" />
}

function OverviewSection({ bucket }: { bucket: string }) {
  const location = useQuery(s3BucketLocationQueryOptions(bucket))

  return (
    <PanelSection title="Bucket overview">
      {location.isPending && <Loading />}
      {location.isError && (
        <ErrorBanner
          className="mb-0"
          error={location.error}
          msg="Failed to load the bucket's Region"
        />
      )}
      {location.isSuccess && (
        <PanelFields>
          <PanelField label="Region" mono>
            {location.data}
          </PanelField>
        </PanelFields>
      )}
    </PanelSection>
  )
}

function VersioningWarning({
  current,
  choice,
}: {
  current: BucketVersioning
  choice: VersioningChoice | undefined
}) {
  if (choice === "Enabled" && current === "Disabled") {
    return (
      <p className="text-sm text-muted-foreground">
        After you enable versioning, you cannot turn it off. You can only
        suspend it.
      </p>
    )
  }

  if (choice === "Suspended" && current !== "Suspended") {
    return (
      <p className="text-sm text-muted-foreground">
        A suspended bucket keeps the versions that have version IDs. A new write
        or delete of a key replaces or removes its null version, and that data
        cannot be recovered.
      </p>
    )
  }

  return null
}

function versioningCommands(
  bucket: string,
  choice: VersioningChoice,
): CliCommand[] {
  return [
    {
      label: "Change bucket versioning",
      parts: [
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws s3api put-bucket-versioning",
        },
        ...commandFlag("\\\n  --bucket", bucket),
        ...commandFlag("\\\n  --versioning-configuration", `Status=${choice}`),
      ],
    },
  ]
}

function VersioningForm({
  bucket,
  current,
  onDone,
}: {
  bucket: string
  current: BucketVersioning
  onDone: () => void
}) {
  const put = usePutBucketVersioning(bucket)

  const [choice, setChoice] = useState<VersioningChoice | undefined>(
    current === "Disabled" ? undefined : current,
  )

  async function save() {
    if (!choice) {
      return
    }

    try {
      await put.mutateAsync(choice)
      onDone()
    } catch {
      // FormActions shows put.error beside Save.
    }
  }

  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={(event) => {
        event.preventDefault()
        void save()
      }}
    >
      <FormLock className="flex flex-col gap-3" locked={put.isPending}>
        <RadioGroup
          aria-label="Bucket versioning"
          disabled={put.isPending}
          onValueChange={(value: VersioningChoice) => {
            setChoice(value)
          }}
          value={choice ?? null}
        >
          <Label>
            <RadioGroupItem value="Suspended" />
            Suspend
          </Label>
          <Label>
            <RadioGroupItem value="Enabled" />
            Enable
          </Label>
        </RadioGroup>
        <VersioningWarning choice={choice} current={current} />
      </FormLock>
      {choice && (
        <CliCommandPanel commands={versioningCommands(bucket, choice)} />
      )}
      <FormActions
        error={put.error}
        errorMsg="Failed to change bucket versioning"
        isPending={false}
        isSubmitting={put.isPending}
        onCancel={onDone}
        pendingLabel="Saving…"
        submitDisabled={choice === undefined || choice === current}
        submitLabel="Save"
      />
    </form>
  )
}

function VersioningSection({ bucket }: { bucket: string }) {
  const versioning = useQuery(s3BucketVersioningQueryOptions(bucket))
  const [editing, setEditing] = useState(false)

  return (
    <PanelSection title="Bucket versioning">
      {versioning.isPending && <Loading />}
      {versioning.isError && (
        <ErrorBanner
          className="mb-0"
          error={versioning.error}
          msg="Failed to load bucket versioning"
        />
      )}
      {versioning.isSuccess && (
        <div className="flex flex-col gap-3">
          <PanelFields>
            <PanelField label="Bucket versioning">{versioning.data}</PanelField>
          </PanelFields>
          {editing ? (
            <VersioningForm
              bucket={bucket}
              current={versioning.data}
              onDone={() => {
                setEditing(false)
              }}
            />
          ) : (
            <div>
              <Button
                aria-label="Edit bucket versioning"
                onClick={() => {
                  setEditing(true)
                }}
                size="sm"
                variant="outline"
              >
                Edit
              </Button>
            </div>
          )}
        </div>
      )}
    </PanelSection>
  )
}

function TagsSection({ bucket }: { bucket: string }) {
  const tagging = useQuery(s3BucketTaggingQueryOptions(bucket))
  const writer = useS3BucketTagWriter(bucket)

  if (tagging.isSuccess) {
    return <InlineTags tags={tagging.data} {...writer} />
  }

  return (
    <PanelSection title="Tags">
      {tagging.isPending && <Loading />}
      {tagging.isError && (
        <ErrorBanner
          className="mb-0"
          error={tagging.error}
          msg="Failed to load the bucket's tags"
        />
      )}
    </PanelSection>
  )
}

// Each section reads on its own, so one refused read leaves the others.
export function BucketPropertiesPage({ bucket }: { bucket: string }) {
  return (
    <>
      <PageHeading title={bucket} />
      <BucketSectionNav bucket={bucket} />
      <div className="flex max-w-3xl flex-col gap-4">
        <OverviewSection bucket={bucket} />
        <VersioningSection bucket={bucket} />
        <TagsSection bucket={bucket} />
        <BucketCorsSection bucket={bucket} />
      </div>
    </>
  )
}
