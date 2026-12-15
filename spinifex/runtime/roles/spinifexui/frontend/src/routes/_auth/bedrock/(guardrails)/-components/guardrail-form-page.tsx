import type { GuardrailStatus } from "@aws-sdk/client-bedrock"
import { zodResolver } from "@hookform/resolvers/zod"
import { useNavigate } from "@tanstack/react-router"
import { Plus, Trash2 } from "lucide-react"
import {
  type Control,
  type FieldErrors,
  type Path,
  type UseFormRegister,
  useFieldArray,
  useForm,
  useWatch,
} from "react-hook-form"

import { BackLink } from "@/components/back-link"
import {
  type CliCommand,
  CliCommandPanel,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { FormActions } from "@/components/form-actions"
import { SelectField, selectOptions, TextField } from "@/components/form-fields"
import { FormLock } from "@/components/form-lock"
import { PageHeading } from "@/components/page-heading"
import { Button } from "@/components/ui/button"
import {
  Field,
  FieldDescription,
  FieldError,
  FieldLegend,
  FieldSet,
  FieldTitle,
} from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { useCreateGuardrail, useUpdateGuardrail } from "@/mutations/bedrock"
import {
  EMPTY_GUARDRAIL_FORM_DEFAULTS,
  formToCreateInput,
  type GuardrailFormData,
  guardrailFormSchema,
  isSupportedPiiEntityType,
  PII_ENTITY_PATTERNS,
  PII_ENTITY_TYPES,
  SENSITIVE_INFORMATION_ACTIONS,
} from "@/types/bedrock"

// react-hook-form cannot infer a path built from a runtime array index, so
// every array-row field name is funnelled through this one assertion.
function path(template: string): Path<GuardrailFormData> {
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: callers build template from GuardrailFormData's own array field names
  return template as Path<GuardrailFormData>
}

type GuardrailFormPageProps =
  | {
      mode: "create"
      defaultValues: GuardrailFormData
      onClose: (guardrailId?: string) => void
    }
  | {
      mode: "edit"
      guardrailId: string
      defaultValues: GuardrailFormData
      status?: GuardrailStatus
    }

interface SectionProps {
  control: Control<GuardrailFormData>
  register: UseFormRegister<GuardrailFormData>
  errors: FieldErrors<GuardrailFormData>
}

function TopicsFieldArray({ control, register, errors }: SectionProps) {
  const { fields, append, remove } = useFieldArray({
    control,
    name: "topics",
  })

  return (
    <div className="space-y-3">
      {fields.map((field, index) => (
        <div className="space-y-2 rounded-md border p-3" key={field.id}>
          <TextField
            error={errors.topics?.[index]?.name}
            id={`topic-name-${field.id}`}
            label="Topic name"
            {...register(path(`topics.${index}.name`))}
          />
          <Field>
            <FieldTitle>
              <label htmlFor={`topic-definition-${field.id}`}>Definition</label>
            </FieldTitle>
            <Textarea
              aria-invalid={!!errors.topics?.[index]?.definition}
              id={`topic-definition-${field.id}`}
              rows={2}
              {...register(path(`topics.${index}.definition`))}
            />
            <FieldError errors={[errors.topics?.[index]?.definition]} />
          </Field>
          <Field>
            <FieldTitle>
              <label htmlFor={`topic-examples-${field.id}`}>
                Example prompts
              </label>
            </FieldTitle>
            <Textarea
              id={`topic-examples-${field.id}`}
              placeholder="One example prompt per line"
              rows={2}
              {...register(path(`topics.${index}.examplesText`))}
            />
          </Field>
          <Button
            onClick={() => {
              remove(index)
            }}
            size="sm"
            type="button"
            variant="ghost"
          >
            <Trash2 className="size-3.5" />
            Remove topic
          </Button>
        </div>
      ))}
      <Button
        onClick={() => {
          append({ name: "", definition: "", examplesText: "" })
        }}
        size="sm"
        type="button"
        variant="outline"
      >
        <Plus className="size-3.5" />
        Add denied topic
      </Button>
    </div>
  )
}

function WordsFieldArray({ control, register, errors }: SectionProps) {
  const { fields, append, remove } = useFieldArray({ control, name: "words" })

  return (
    <div className="space-y-2">
      {fields.map((field, index) => (
        <div className="flex items-start gap-2" key={field.id}>
          <div className="min-w-0 flex-1">
            <Input
              aria-invalid={!!errors.words?.[index]?.text}
              placeholder="Blocked word or phrase"
              {...register(path(`words.${index}.text`))}
            />
            <FieldError errors={[errors.words?.[index]?.text]} />
          </div>
          <Button
            aria-label={`Remove word ${index + 1}`}
            onClick={() => {
              remove(index)
            }}
            size="icon"
            type="button"
            variant="ghost"
          >
            <Trash2 className="size-3.5" />
          </Button>
        </div>
      ))}
      <Button
        onClick={() => {
          append({ text: "" })
        }}
        size="sm"
        type="button"
        variant="outline"
      >
        <Plus className="size-3.5" />
        Add word
      </Button>
    </div>
  )
}

function PiiPatternHint({
  control,
  index,
}: {
  control: Control<GuardrailFormData>
  index: number
}) {
  const type = useWatch({ control, name: path(`piiEntities.${index}.type`) })

  if (!isSupportedPiiEntityType(type)) {
    return null
  }

  return (
    <FieldDescription className="sm:col-span-2">
      Matches: {PII_ENTITY_PATTERNS[type]}
    </FieldDescription>
  )
}

function PiiEntitiesFieldArray({ control }: SectionProps) {
  const { fields, append, remove } = useFieldArray({
    control,
    name: "piiEntities",
  })

  return (
    <div className="space-y-3">
      {fields.map((field, index) => (
        <div
          className="grid grid-cols-1 gap-2 rounded-md border p-3 sm:grid-cols-2"
          key={field.id}
        >
          <SelectField
            control={control}
            id={`pii-type-${field.id}`}
            label="PII type"
            name={path(`piiEntities.${index}.type`)}
            options={selectOptions(PII_ENTITY_TYPES)}
          />
          <SelectField
            control={control}
            id={`pii-action-${field.id}`}
            label="Action"
            name={path(`piiEntities.${index}.action`)}
            options={selectOptions(SENSITIVE_INFORMATION_ACTIONS)}
          />
          <PiiPatternHint control={control} index={index} />
          <div className="sm:col-span-2">
            <Button
              onClick={() => {
                remove(index)
              }}
              size="sm"
              type="button"
              variant="ghost"
            >
              <Trash2 className="size-3.5" />
              Remove PII entity
            </Button>
          </div>
        </div>
      ))}
      <Button
        onClick={() => {
          append({ type: "EMAIL", action: "BLOCK" })
        }}
        size="sm"
        type="button"
        variant="outline"
      >
        <Plus className="size-3.5" />
        Add PII entity
      </Button>
    </div>
  )
}

function RegexesFieldArray({ control, register, errors }: SectionProps) {
  const { fields, append, remove } = useFieldArray({
    control,
    name: "regexes",
  })

  return (
    <div className="space-y-3">
      {fields.map((field, index) => (
        <div className="space-y-2 rounded-md border p-3" key={field.id}>
          <TextField
            error={errors.regexes?.[index]?.name}
            id={`regex-name-${field.id}`}
            label="Name"
            {...register(path(`regexes.${index}.name`))}
          />
          <TextField
            description="Go RE2 syntax. Lookarounds and backreferences are not supported."
            error={errors.regexes?.[index]?.pattern}
            id={`regex-pattern-${field.id}`}
            label="Pattern"
            {...register(path(`regexes.${index}.pattern`))}
          />
          <TextField
            id={`regex-description-${field.id}`}
            label="Description"
            placeholder="Optional"
            {...register(path(`regexes.${index}.description`))}
          />
          <SelectField
            control={control}
            id={`regex-action-${field.id}`}
            label="Action"
            name={path(`regexes.${index}.action`)}
            options={selectOptions(SENSITIVE_INFORMATION_ACTIONS)}
          />
          <Button
            onClick={() => {
              remove(index)
            }}
            size="sm"
            type="button"
            variant="ghost"
          >
            <Trash2 className="size-3.5" />
            Remove regex
          </Button>
        </div>
      ))}
      <Button
        onClick={() => {
          append({ name: "", pattern: "", action: "BLOCK", description: "" })
        }}
        size="sm"
        type="button"
        variant="outline"
      >
        <Plus className="size-3.5" />
        Add regex
      </Button>
    </div>
  )
}

export function GuardrailFormPage(props: GuardrailFormPageProps) {
  const { mode, defaultValues } = props
  const navigate = useNavigate()
  const createGuardrail = useCreateGuardrail()
  const updateGuardrail = useUpdateGuardrail()

  const {
    control,
    formState: { errors, isSubmitting },
    handleSubmit,
    register,
  } = useForm<GuardrailFormData>({
    resolver: zodResolver(guardrailFormSchema),
    defaultValues,
  })

  const values = useWatch({ control })

  // Watched by name, the rows keep their full types rather than partial ones.
  const rows = useWatch({
    control,
    name: ["topics", "words", "piiEntities", "regexes"],
  })

  const onSubmit = async (data: GuardrailFormData) => {
    try {
      if (mode === "create") {
        const result = await createGuardrail.mutateAsync(data)
        props.onClose(result.guardrailId)

        return
      }

      await updateGuardrail.mutateAsync({
        data,
        guardrailIdentifier: props.guardrailId,
      })
    } catch {
      // Surfaced beside the submit button through the mutation's error.
      return
    }

    await navigate({
      params: { guardrailId: props.guardrailId },
      to: "/bedrock/list-guardrails/$guardrailId",
    })
  }

  const handleCancel = async () => {
    if (mode === "create") {
      props.onClose()

      return
    }

    await navigate({
      params: { guardrailId: props.guardrailId },
      to: "/bedrock/list-guardrails/$guardrailId",
    })
  }

  const mutation = mode === "create" ? createGuardrail : updateGuardrail
  // The form cannot show unsupported settings, and an update replaces the
  // whole draft, so saving a FAILED draft drops them.
  const replacesFailedDraft = mode === "edit" && props.status === "FAILED"
  let submitLabel = "Save Changes"
  if (mode === "create") {
    submitLabel = "Create Guardrail"
  } else if (replacesFailedDraft) {
    submitLabel = "Replace Draft Configuration"
  }
  const sectionProps: SectionProps = { control, errors, register }

  const form = (
    <form onSubmit={handleSubmit(onSubmit)}>
      <FormLock
        className="space-y-6"
        locked={mutation.isPending || isSubmitting}
      >
        <TextField
          description="Letters, digits, hyphens and underscores only."
          error={errors.name}
          id="guardrail-name"
          label="Name"
          placeholder="content-safety"
          {...register("name")}
        />

        <Field>
          <FieldTitle>
            <label htmlFor="guardrail-description">Description</label>
          </FieldTitle>
          <Textarea
            id="guardrail-description"
            placeholder="Optional"
            rows={2}
            {...register("description")}
          />
          <FieldError errors={[errors.description]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="guardrail-blocked-input">
              Blocked input message
            </label>
          </FieldTitle>
          <Textarea
            aria-invalid={!!errors.blockedInputMessaging}
            id="guardrail-blocked-input"
            rows={2}
            {...register("blockedInputMessaging")}
          />
          <FieldDescription>
            Shown when the guardrail blocks a prompt.
          </FieldDescription>
          <FieldError errors={[errors.blockedInputMessaging]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="guardrail-blocked-output">
              Blocked output message
            </label>
          </FieldTitle>
          <Textarea
            aria-invalid={!!errors.blockedOutputsMessaging}
            id="guardrail-blocked-output"
            rows={2}
            {...register("blockedOutputsMessaging")}
          />
          <FieldDescription>
            Shown when the guardrail blocks a model response.
          </FieldDescription>
          <FieldError errors={[errors.blockedOutputsMessaging]} />
        </Field>

        <FieldSet>
          <FieldLegend>Denied topics</FieldLegend>
          <TopicsFieldArray {...sectionProps} />
        </FieldSet>

        <FieldSet>
          <FieldLegend>Word filters</FieldLegend>
          <FieldDescription>
            Blocks a prompt or response that contains a listed word or phrase as
            a whole word, in any letter case.
          </FieldDescription>
          <WordsFieldArray {...sectionProps} />
        </FieldSet>

        <FieldSet>
          <FieldLegend>Sensitive information</FieldLegend>
          <FieldDescription>
            Each PII type uses a fixed pattern. A pattern can miss values that
            are written in a different form, and it can match text that is not
            PII. BLOCK replaces the whole prompt or response with the blocked
            message. ANONYMIZE replaces each match with a placeholder, for
            example {"{EMAIL}"}, before the model gets the prompt and before the
            response is returned.
          </FieldDescription>
          <PiiEntitiesFieldArray {...sectionProps} />
          <RegexesFieldArray {...sectionProps} />
        </FieldSet>

        {mode === "create" && (
          <CliCommandPanel
            commands={buildCreateGuardrailCommands({
              ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
              ...values,
              topics: rows[0],
              words: rows[1],
              piiEntities: rows[2],
              regexes: rows[3],
            })}
          />
        )}

        <FormActions
          error={mutation.error}
          errorMsg={`Failed to ${mode === "create" ? "create" : "update"} the guardrail`}
          isPending={mutation.isPending}
          isSubmitting={isSubmitting}
          onCancel={() => {
            void handleCancel()
          }}
          pendingLabel={mode === "create" ? "Creating…" : "Saving…"}
          submitLabel={submitLabel}
        />
      </FormLock>
    </form>
  )

  if (mode === "create") {
    return form
  }

  return (
    <>
      <BackLink
        params={{ guardrailId: props.guardrailId }}
        to="/bedrock/list-guardrails/$guardrailId"
      >
        Back to guardrail
      </BackLink>
      <PageHeading title="Edit Guardrail" />
      <div className="max-w-4xl">
        {replacesFailedDraft && (
          <div
            className="mb-6 rounded-md border border-warning-border bg-warning-subtle p-3 text-sm"
            role="alert"
          >
            <p className="font-medium">
              This draft has settings that the console cannot show
            </p>
            <p className="mt-1 text-xs text-muted-foreground">
              The draft status is FAILED because it has settings that guardrails
              do not support. The form shows only the supported settings. When
              you save, the settings on this page replace the full draft
              configuration, and the other settings are removed.
            </p>
          </div>
        )}
        {form}
      </div>
    </>
  )
}

// The policies nest too deeply for flags, so the request goes as one JSON
// document, the same input the console sends.
function buildCreateGuardrailCommands(values: GuardrailFormData): CliCommand[] {
  const input = formToCreateInput({ ...values, name: values.name || "<Name>" })

  return [
    {
      label: "Create guardrail",
      parts: [
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws bedrock create-guardrail",
        },
        { type: "flag", value: " --cli-input-json" },
        { type: "value", value: ` ${shellSingleQuote(JSON.stringify(input))}` },
      ],
    },
  ]
}
