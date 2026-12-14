import { S3ServiceException } from "@aws-sdk/client-s3"
import { useQuery } from "@tanstack/react-query"
import { useNavigate } from "@tanstack/react-router"
import { useForm, useWatch } from "react-hook-form"

import {
  CliCommandPanel,
  type CliCommand,
  cliPlaceholder,
  commandFlag,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { FormActions } from "@/components/form-actions"
import { SelectField, selectOptions, TextField } from "@/components/form-fields"
import { FormLock } from "@/components/form-lock"
import { FormPanel } from "@/components/form-panel"
import { useCopyObject } from "@/mutations/s3"
import {
  s3BucketsQueryOptions,
  s3BucketVersioningQueryOptions,
} from "@/queries/s3"

interface CopyObjectFormProps {
  bucket: string
  objectKey: string
  // The ETag that HeadObject gave, which the copy requires of the source.
  etag: string
  onClose: () => void
}

interface CopyObjectValues {
  destinationBucket: string
  destinationKey: string
}

export function buildCopyObjectCommands(
  bucket: string,
  objectKey: string,
  etag: string,
  values: CopyObjectValues,
): CliCommand[] {
  return [
    {
      label: "Copy Object",
      parts: [
        { type: "bin", value: "AWS_PROFILE=spinifex aws s3api copy-object" },
        // The CLI encodes the source itself, so it gets the key as is.
        ...commandFlag(
          "\\\n  --copy-source",
          shellSingleQuote(`${bucket}/${objectKey}`),
        ),
        ...commandFlag("\\\n  --copy-source-if-match", shellSingleQuote(etag)),
        ...commandFlag(
          "\\\n  --bucket",
          cliPlaceholder(values.destinationBucket, "Bucket"),
        ),
        ...commandFlag(
          "\\\n  --key",
          values.destinationKey
            ? shellSingleQuote(values.destinationKey)
            : "<Key>",
        ),
      ],
    },
  ]
}

// The proxy answers 502 when S3 sends no headers in time, and the browser
// throws a TypeError when no answer comes; either way the copy may be done.
function outcomeUnknown(error: Error): boolean {
  if (error instanceof S3ServiceException) {
    const status = error.$metadata.httpStatusCode

    return status === 502 || status === 504
  }

  return error instanceof TypeError
}

export function copyErrorMessage(error: Error | null): Error | null {
  if (!error) {
    return null
  }

  if (
    error instanceof S3ServiceException &&
    error.name === "PreconditionFailed"
  ) {
    return new Error(
      "The object changed after this panel read it. Open it again and copy it again.",
    )
  }

  if (outcomeUnknown(error)) {
    return new Error(
      "S3 did not answer in time, so the console does not know if the copy is done. Check the destination before you copy again.",
    )
  }

  return error
}

// The folder that holds a key, with its trailing "/", or "" at the root.
function folderOf(key: string): string {
  return key.slice(0, key.lastIndexOf("/") + 1)
}

// Copies one object to a key in this or another bucket, then opens the copy.
// The copy names the ETag the panel read, so a changed source is not copied.
export function CopyObjectForm({
  bucket,
  objectKey,
  etag,
  onClose,
}: CopyObjectFormProps) {
  const buckets = useQuery(s3BucketsQueryOptions)
  const copy = useCopyObject()
  const navigate = useNavigate()

  const { control, register, handleSubmit } = useForm<CopyObjectValues>({
    defaultValues: { destinationBucket: bucket, destinationKey: objectKey },
  })

  const [destinationBucket, destinationKey] = useWatch({
    control,
    name: ["destinationBucket", "destinationKey"],
  })

  const values = { destinationBucket, destinationKey }

  // Read on open and on each bucket change, so the warning goes only after a
  // read of this form's own, and a cached Enabled cannot hide it.
  const versioning = useQuery({
    ...s3BucketVersioningQueryOptions(destinationBucket),
    staleTime: 0,
    refetchOnMount: "always",
  })

  const names = (buckets.data?.Buckets ?? []).flatMap(({ Name }) =>
    Name ? [Name] : [],
  )

  if (!names.includes(bucket)) {
    names.unshift(bucket)
  }

  const sameObject =
    destinationBucket === bucket && destinationKey === objectKey

  let keyProblem: string | undefined

  if (!destinationKey) {
    keyProblem = "Enter the key for the copy."
  } else if (destinationKey.endsWith("/")) {
    // The S3 client drops a trailing "/" from the path, so the copy would
    // land on the key without it.
    keyProblem = "Enter a key that does not end in “/”."
  } else if (
    destinationKey.split("/").some((part) => part === "." || part === "..")
  ) {
    // The browser removes these parts from the URL after the request is
    // signed, so S3 would refuse the signature.
    keyProblem = "Enter a key that has no “.” or “..” part between slashes."
  } else if (sameObject) {
    keyProblem =
      "Choose another bucket or key. The copy cannot replace its source."
  }

  // Pending, refreshing and failed reads warn too, also over a cached Enabled:
  // the console cannot show that the replaced object is kept.
  const versioned =
    versioning.status === "success" &&
    !versioning.isFetching &&
    versioning.data === "Enabled"

  async function onSubmit(submitted: CopyObjectValues) {
    try {
      await copy.mutateAsync({ bucket, key: objectKey, etag, ...submitted })
    } catch {
      // Shown beside the submit button through the mutation's error.
      return
    }

    onClose()

    const folder = folderOf(submitted.destinationKey)
    const search = { selected: submitted.destinationKey }

    if (folder) {
      void navigate({
        to: "/s3/ls/$bucket/$",
        params: { bucket: submitted.destinationBucket, _splat: folder },
        search,
      })
    } else {
      void navigate({
        to: "/s3/ls/$bucket",
        params: { bucket: submitted.destinationBucket },
        search,
      })
    }
  }

  return (
    <FormPanel onClose={onClose} subtitle={objectKey} title="Copy object">
      <form
        onSubmit={(event) => {
          void handleSubmit(onSubmit)(event)
        }}
      >
        <FormLock className="space-y-6" locked={copy.isPending}>
          <SelectField
            control={control}
            id="copyDestinationBucket"
            label="Destination bucket"
            name="destinationBucket"
            options={selectOptions(names)}
          />
          <TextField
            autoComplete="off"
            description="The copy keeps the metadata of the source."
            error={keyProblem ? { message: keyProblem } : undefined}
            id="copyDestinationKey"
            label="Destination key"
            spellCheck={false}
            warning={
              !versioned &&
              "Versioning is not enabled on this bucket, or the console could not read it. An object at the destination key is replaced and cannot be recovered."
            }
            {...register("destinationKey")}
          />

          <CliCommandPanel
            commands={buildCopyObjectCommands(bucket, objectKey, etag, values)}
          />

          <FormActions
            error={copyErrorMessage(copy.error)}
            errorMsg="Failed to copy object"
            isPending={copy.isPending}
            isSubmitting={false}
            onCancel={onClose}
            pendingLabel="Copying…"
            submitDisabled={keyProblem !== undefined}
            submitLabel="Copy"
          />
        </FormLock>
      </form>
    </FormPanel>
  )
}
