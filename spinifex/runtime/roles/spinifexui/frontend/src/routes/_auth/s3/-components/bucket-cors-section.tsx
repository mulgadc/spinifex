import type { CORSRule } from "@aws-sdk/client-s3"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { useState } from "react"

import {
  type CliCommand,
  CliCommandPanel,
  commandFlag,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { DeleteConfirmationDialog } from "@/components/delete-confirmation-dialog"
import { PanelSection } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { FormActions } from "@/components/form-actions"
import { FormLock } from "@/components/form-lock"
import { Button } from "@/components/ui/button"
import { Field, FieldError, FieldTitle } from "@/components/ui/field"
import { Skeleton } from "@/components/ui/skeleton"
import { Textarea } from "@/components/ui/textarea"
import { corsRulesJson, parseCorsRules } from "@/lib/s3-cors"
import { useDeleteBucketCors, usePutBucketCors } from "@/mutations/s3"
import { s3BucketCorsQueryOptions } from "@/queries/s3"
import { PolicyDocumentViewer } from "@/routes/_auth/iam/-components/policy-document-viewer"

function corsCommands(bucket: string, rules: CORSRule[]): CliCommand[] {
  return [
    {
      label: "Set the CORS configuration",
      parts: [
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws s3api put-bucket-cors",
        },
        ...commandFlag("\\\n  --bucket", bucket),
        ...commandFlag(
          "\\\n  --cors-configuration",
          shellSingleQuote(JSON.stringify({ CORSRules: rules })),
        ),
      ],
    },
  ]
}

function CorsForm({
  bucket,
  seed,
  onDone,
}: {
  bucket: string
  seed: string
  onDone: () => void
}) {
  const put = usePutBucketCors(bucket)
  const [text, setText] = useState(seed)
  const parsed = text.trim() === "" ? undefined : parseCorsRules(text)
  const problem = parsed?.ok === false ? parsed.message : undefined

  async function save() {
    if (!parsed?.ok) {
      return
    }

    try {
      await put.mutateAsync(parsed.rules)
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
      <FormLock locked={put.isPending}>
        <Field>
          <FieldTitle>
            <label htmlFor="corsConfiguration">CORS configuration</label>
          </FieldTitle>
          {/* Not JsonEditor: its reformat on blur moves Save under the pointer. */}
          <Textarea
            aria-invalid={problem !== undefined}
            id="corsConfiguration"
            onChange={(event) => {
              setText(event.target.value)
            }}
            placeholder="A JSON array of CORS rules"
            rows={14}
            size="sm"
            value={text}
            variant="code"
          />
          <FieldError errors={[problem ? { message: problem } : undefined]} />
        </Field>
      </FormLock>
      {parsed?.ok && (
        <CliCommandPanel commands={corsCommands(bucket, parsed.rules)} />
      )}
      <FormActions
        error={put.error}
        errorMsg="Failed to save the CORS configuration"
        isPending={false}
        isSubmitting={put.isPending}
        onCancel={onDone}
        pendingLabel="Saving…"
        submitDisabled={!parsed?.ok}
        submitLabel="Save changes"
      />
    </form>
  )
}

// The form reads the rules afresh when it opens, then stays mounted while
// open, so a refresh, or a failed one, cannot replace or drop the draft.
export function BucketCorsSection({ bucket }: { bucket: string }) {
  const queryClient = useQueryClient()
  const cors = useQuery(s3BucketCorsQueryOptions(bucket))
  const remove = useDeleteBucketCors(bucket)
  const [seed, setSeed] = useState<string | null>(null)
  const [opening, setOpening] = useState(false)
  const [confirming, setConfirming] = useState(false)

  async function openForm() {
    remove.reset()
    setOpening(true)

    try {
      const rules = await queryClient.query({
        ...s3BucketCorsQueryOptions(bucket),
        staleTime: 0,
      })

      setSeed(rules ? corsRulesJson(rules) : "")
    } catch {
      // The failed read shows in the section through the query.
    } finally {
      setOpening(false)
    }
  }

  async function onDelete() {
    try {
      await remove.mutateAsync()
    } catch {
      // Shown by the banner above the actions.
    } finally {
      setConfirming(false)
    }
  }

  if (seed !== null) {
    return (
      <PanelSection title="Cross-origin resource sharing (CORS)">
        <CorsForm
          bucket={bucket}
          onDone={() => {
            setSeed(null)
          }}
          seed={seed}
        />
      </PanelSection>
    )
  }

  const rules = cors.data

  return (
    <PanelSection title="Cross-origin resource sharing (CORS)">
      {cors.isPending && <Skeleton className="h-6 w-48" />}
      {cors.isError && (
        <ErrorBanner
          className="mb-0"
          error={cors.error}
          msg="Failed to load the CORS configuration"
        />
      )}
      {cors.isSuccess && (
        <div className="flex flex-col gap-3">
          {remove.error && (
            <ErrorBanner
              className="mb-0"
              error={remove.error}
              msg="Failed to delete the CORS configuration"
            />
          )}
          {rules ? (
            <PolicyDocumentViewer document={corsRulesJson(rules)} />
          ) : (
            <p className="text-sm text-muted-foreground">
              No CORS configuration is set on this bucket.
            </p>
          )}
          <div className="flex gap-2">
            <Button
              aria-label="Edit CORS configuration"
              disabled={remove.isPending || opening}
              onClick={() => {
                void openForm()
              }}
              size="sm"
              variant="outline"
            >
              Edit
            </Button>
            {rules && (
              <Button
                aria-label="Delete CORS configuration"
                disabled={remove.isPending}
                onClick={() => {
                  setConfirming(true)
                }}
                size="sm"
                variant="destructive"
              >
                Delete
              </Button>
            )}
          </div>
          <DeleteConfirmationDialog
            description={`Delete the CORS configuration of ${bucket}? Browser applications on other origins that rely on these rules can stop working.`}
            isPending={remove.isPending}
            onConfirm={() => {
              void onDelete()
            }}
            onOpenChange={setConfirming}
            open={confirming}
            title="Delete CORS configuration"
          />
        </div>
      )}
    </PanelSection>
  )
}
