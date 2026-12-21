import { zodResolver } from "@hookform/resolvers/zod"
import { useQuery, useSuspenseQuery } from "@tanstack/react-query"
import {
  Controller,
  type DeepPartialSkipArrayKey,
  useForm,
  useWatch,
} from "react-hook-form"

import {
  type CliCommand,
  CliCommandPanel,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { FormActions } from "@/components/form-actions"
import { FormLock } from "@/components/form-lock"
import {
  Field,
  FieldDescription,
  FieldError,
  FieldTitle,
} from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { useCreateKnowledgeBase } from "@/mutations/bedrock-agent"
import { foundationModelsQueryOptions } from "@/queries/bedrock"
import { rdsDBInstancesQueryOptions } from "@/queries/rds"
import {
  dimensionsForModelArn,
  EMPTY_KB_FORM_DEFAULTS,
  formToCreateKnowledgeBaseInput,
  kbFormSchema,
  type KnowledgeBaseFormData,
} from "@/types/bedrock-agent"

export function KnowledgeBaseFormPage({
  onClose,
}: {
  onClose: (knowledgeBaseId?: string) => void
}) {
  const createKnowledgeBase = useCreateKnowledgeBase()
  const { data: modelsData } = useSuspenseQuery(foundationModelsQueryOptions)

  const { data: instancesData } = useQuery(rdsDBInstancesQueryOptions)
  const dbInstances = (instancesData?.DBInstances ?? []).filter(
    (instance) => instance.DBInstanceArn,
  )

  const embeddingModels = (modelsData.modelSummaries ?? []).filter((model) =>
    model.outputModalities?.includes("EMBEDDING"),
  )

  const {
    control,
    formState: { errors, isSubmitting },
    handleSubmit,
    register,
    setValue,
  } = useForm<KnowledgeBaseFormData>({
    resolver: zodResolver(kbFormSchema),
    defaultValues: EMPTY_KB_FORM_DEFAULTS,
  })

  const values = useWatch({ control })

  const onSubmit = async (data: KnowledgeBaseFormData) => {
    try {
      const result = await createKnowledgeBase.mutateAsync(data)

      onClose(result.knowledgeBase?.knowledgeBaseId)
    } catch {
      // Surfaced beside the submit button through createKnowledgeBase.error.
    }
  }

  return (
    <form onSubmit={handleSubmit(onSubmit)}>
      <FormLock
        className="space-y-6"
        locked={createKnowledgeBase.isPending || isSubmitting}
      >
        <FieldDescription>
          After the knowledge base is created, add one or more S3 data sources
          to it from its detail page, then run an ingestion job to load them.
        </FieldDescription>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-name">Name</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.name}
            id="kb-name"
            placeholder="product-docs"
            {...register("name")}
          />
          <FieldError errors={[errors.name]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-description">Description</label>
          </FieldTitle>
          <Textarea
            id="kb-description"
            placeholder="Optional"
            rows={2}
            {...register("description")}
          />
          <FieldError errors={[errors.description]} />
        </Field>

        <Controller
          control={control}
          name="embeddingModelArn"
          render={({ field, fieldState }) => (
            <Field>
              <FieldTitle>
                <label htmlFor="kb-embedding-model">Embedding model</label>
              </FieldTitle>
              <Select
                onValueChange={(value) => {
                  field.onChange(value ?? "")
                  const known = dimensionsForModelArn(value ?? "")

                  if (known) {
                    setValue("dimensions", known)
                  }
                }}
                value={field.value}
              >
                <SelectTrigger
                  aria-invalid={!!fieldState.error}
                  className="w-full"
                  id="kb-embedding-model"
                >
                  <SelectValue placeholder="Select an embedding model" />
                </SelectTrigger>
                <SelectContent>
                  {embeddingModels.map((model) => (
                    <SelectItem
                      key={model.modelArn}
                      value={model.modelArn ?? ""}
                    >
                      {model.modelName ?? model.modelId}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <FieldError errors={[fieldState.error]} />
            </Field>
          )}
        />

        <Field>
          <FieldTitle>
            <label htmlFor="kb-dimensions">Dimensions</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.dimensions}
            id="kb-dimensions"
            min={1}
            type="number"
            {...register("dimensions", { valueAsNumber: true })}
          />
          <FieldDescription>
            Vector size the chosen embedding model produces.
          </FieldDescription>
          <FieldError errors={[errors.dimensions]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-role-arn">Execution role ARN</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.roleArn}
            id="kb-role-arn"
            placeholder="arn:aws:iam::123456789012:role/kb-role"
            {...register("roleArn")}
          />
          <FieldDescription>
            The role must trust bedrock.amazonaws.com, and you need iam:PassRole
            on it. Vectors are stored as a database role with the same name as
            this role.
          </FieldDescription>
          <FieldError errors={[errors.roleArn]} />
        </Field>

        {dbInstances.length > 0 && (
          <Field>
            <FieldTitle>
              <label htmlFor="kb-db-instance-pick">Choose a DB instance</label>
            </FieldTitle>
            <Select
              onValueChange={(value) => {
                setValue("dbInstanceArn", value ?? "", {
                  shouldValidate: true,
                })
              }}
              value={values.dbInstanceArn ?? ""}
            >
              <SelectTrigger className="w-full" id="kb-db-instance-pick">
                <SelectValue placeholder="Select a DB instance" />
              </SelectTrigger>
              <SelectContent>
                {dbInstances.map((instance) => (
                  <SelectItem
                    key={instance.DBInstanceArn}
                    value={instance.DBInstanceArn ?? ""}
                  >
                    {instance.DBInstanceIdentifier}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
        )}

        <Field>
          <FieldTitle>
            <label htmlFor="kb-db-instance-arn">DB instance ARN</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.dbInstanceArn}
            id="kb-db-instance-arn"
            placeholder="arn:aws:rds:us-east-1:123456789012:db:my-db"
            {...register("dbInstanceArn")}
          />
          <FieldError errors={[errors.dbInstanceArn]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-database">Database</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.databaseName}
            id="kb-database"
            {...register("databaseName")}
          />
          <FieldError errors={[errors.databaseName]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-table">Table</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.tableName}
            id="kb-table"
            placeholder="schema.table"
            {...register("tableName")}
          />
          <FieldDescription>
            The table must already exist in the database. Create Knowledge Base
            checks it and does not create it.
          </FieldDescription>
          <FieldError errors={[errors.tableName]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-primary-key-field">Primary key field</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.primaryKeyField}
            id="kb-primary-key-field"
            {...register("primaryKeyField")}
          />
          <FieldError errors={[errors.primaryKeyField]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-vector-field">Vector field</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.vectorField}
            id="kb-vector-field"
            {...register("vectorField")}
          />
          <FieldError errors={[errors.vectorField]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-text-field">Text field</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.textField}
            id="kb-text-field"
            {...register("textField")}
          />
          <FieldError errors={[errors.textField]} />
        </Field>

        <Field>
          <FieldTitle>
            <label htmlFor="kb-metadata-field">Metadata field</label>
          </FieldTitle>
          <Input
            aria-invalid={!!errors.metadataField}
            id="kb-metadata-field"
            {...register("metadataField")}
          />
          <FieldError errors={[errors.metadataField]} />
        </Field>

        <CliCommandPanel commands={buildCreateKnowledgeBaseCommands(values)} />

        <FormActions
          error={createKnowledgeBase.error}
          errorMsg="Failed to create the knowledge base"
          isPending={createKnowledgeBase.isPending}
          isSubmitting={isSubmitting}
          onCancel={() => {
            onClose()
          }}
          pendingLabel="Creating…"
          submitLabel="Create Knowledge Base"
        />
      </FormLock>
    </form>
  )
}

// The configuration nests too deeply for flags, so the request goes as one
// JSON document, the same input the console sends. The CLI requires a secret
// ARN that Spinifex refuses, so the profile must turn validation off.
function buildCreateKnowledgeBaseCommands(
  values: DeepPartialSkipArrayKey<KnowledgeBaseFormData>,
): CliCommand[] {
  const input = formToCreateKnowledgeBaseInput({
    ...EMPTY_KB_FORM_DEFAULTS,
    ...values,
    name: values.name || "<Name>",
    embeddingModelArn: values.embeddingModelArn || "<EmbeddingModelArn>",
  })

  return [
    {
      label: "Create knowledge base",
      parts: [
        {
          type: "comment",
          value:
            "# The AWS CLI profile needs parameter_validation = false, else the CLI\n# refuses this request before it sends it.\n",
        },
        {
          type: "bin",
          value: "AWS_PROFILE=spinifex aws bedrock-agent create-knowledge-base",
        },
        { type: "flag", value: " --cli-input-json" },
        { type: "value", value: ` ${shellSingleQuote(JSON.stringify(input))}` },
      ],
    },
  ]
}
