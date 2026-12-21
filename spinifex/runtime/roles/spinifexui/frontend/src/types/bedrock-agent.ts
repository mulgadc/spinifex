import type {
  CreateDataSourceCommandInput,
  CreateKnowledgeBaseCommandInput,
  RdsConfiguration,
} from "@aws-sdk/client-bedrock-agent"
import { z } from "zod"

// Vector dimensions Ochre's self-hosted embedders are known to produce,
// keyed by the model id segment of the embedding model ARN (the part after
// `foundation-model/`). Anything else leaves the dimensions field blank for
// the user to fill in.
export const KNOWN_EMBEDDING_DIMENSIONS = {
  "nomic-embed-text-v1.5": 768,
  "bge-base-en-v1.5": 768,
} satisfies Record<string, number>

const embeddingDimensionsById = new Map(
  Object.entries(KNOWN_EMBEDDING_DIMENSIONS),
)

export function dimensionsForModelArn(
  embeddingModelArn: string,
): number | undefined {
  const [, modelId] = embeddingModelArn.split("foundation-model/")

  return modelId ? embeddingDimensionsById.get(modelId) : undefined
}

const MIN_DIMENSIONS = 1

export const kbFormSchema = z.object({
  name: z.string().min(1, "Name is required"),
  description: z.string(),
  embeddingModelArn: z.string().min(1, "Embedding model is required"),
  dimensions: z
    .number()
    .int("Dimensions must be a whole number")
    .min(MIN_DIMENSIONS, "Dimensions must be greater than 0"),
  roleArn: z.string().min(1, "Execution role ARN is required"),
  dbInstanceArn: z.string().min(1, "DB instance ARN is required"),
  databaseName: z.string().min(1, "Database is required"),
  tableName: z.string().min(1, "Table is required"),
  primaryKeyField: z.string().min(1, "Primary key field is required"),
  vectorField: z.string().min(1, "Vector field is required"),
  textField: z.string().min(1, "Text field is required"),
  metadataField: z.string().min(1, "Metadata field is required"),
})

export type KnowledgeBaseFormData = z.infer<typeof kbFormSchema>

export const EMPTY_KB_FORM_DEFAULTS: KnowledgeBaseFormData = {
  name: "",
  description: "",
  embeddingModelArn: "",
  dimensions: 0,
  roleArn: "",
  dbInstanceArn: "",
  databaseName: "",
  tableName: "",
  primaryKeyField: "id",
  vectorField: "embedding",
  textField: "chunks",
  metadataField: "metadata",
}

// An optional string field is sent only when it carries something: an empty
// string is still a value as far as the SDK is concerned.
function optional(value: string): string | undefined {
  return value.length > 0 ? value : undefined
}

export function formToCreateKnowledgeBaseInput(
  data: KnowledgeBaseFormData,
): CreateKnowledgeBaseCommandInput {
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: the SDK type requires a secret ARN that the gateway refuses, so it is left out
  const rdsConfiguration = {
    resourceArn: data.dbInstanceArn,
    databaseName: data.databaseName,
    tableName: data.tableName,
    fieldMapping: {
      primaryKeyField: data.primaryKeyField,
      vectorField: data.vectorField,
      textField: data.textField,
      metadataField: data.metadataField,
    },
  } as RdsConfiguration

  return {
    name: data.name,
    description: optional(data.description),
    roleArn: data.roleArn,
    knowledgeBaseConfiguration: {
      type: "VECTOR",
      vectorKnowledgeBaseConfiguration: {
        embeddingModelArn: data.embeddingModelArn,
        embeddingModelConfiguration: {
          bedrockEmbeddingModelConfiguration: {
            dimensions: data.dimensions,
          },
        },
      },
    },
    storageConfiguration: { type: "RDS", rdsConfiguration },
  }
}

// AWS's own S3 bucket ARN shape: no region or account segment.
const S3_BUCKET_ARN_PATTERN = /^arn:aws:s3:::\S+$/

const MIN_MAX_TOKENS = 1
const MIN_OVERLAP_PERCENTAGE = 0
const MAX_OVERLAP_PERCENTAGE = 99
const DEFAULT_MAX_TOKENS = 300
const DEFAULT_OVERLAP_PERCENTAGE = 20

export const dataSourceFormSchema = z.object({
  name: z.string().min(1, "Name is required"),
  bucketArn: z
    .string()
    .min(1, "Bucket ARN is required")
    .regex(S3_BUCKET_ARN_PATTERN, "Must be an S3 bucket ARN"),
  inclusionPrefix: z.string(),
  chunkingEnabled: z.boolean(),
  maxTokens: z
    .number()
    .int("Max tokens must be a whole number")
    .min(MIN_MAX_TOKENS, "Max tokens must be greater than 0"),
  overlapPercentage: z
    .number()
    .int("Overlap must be a whole number")
    .min(MIN_OVERLAP_PERCENTAGE, "Overlap must be between 0 and 99")
    .max(MAX_OVERLAP_PERCENTAGE, "Overlap must be between 0 and 99"),
})

export type DataSourceFormData = z.infer<typeof dataSourceFormSchema>

export const EMPTY_DATA_SOURCE_FORM_DEFAULTS: DataSourceFormData = {
  name: "",
  bucketArn: "",
  inclusionPrefix: "",
  chunkingEnabled: false,
  maxTokens: DEFAULT_MAX_TOKENS,
  overlapPercentage: DEFAULT_OVERLAP_PERCENTAGE,
}

export function formToCreateDataSourceInput(
  knowledgeBaseId: string,
  data: DataSourceFormData,
): CreateDataSourceCommandInput {
  return {
    knowledgeBaseId,
    name: data.name,
    dataSourceConfiguration: {
      type: "S3",
      s3Configuration: {
        bucketArn: data.bucketArn,
        inclusionPrefixes: optional(data.inclusionPrefix)
          ? [data.inclusionPrefix]
          : undefined,
      },
    },
    vectorIngestionConfiguration: data.chunkingEnabled
      ? {
          chunkingConfiguration: {
            chunkingStrategy: "FIXED_SIZE",
            fixedSizeChunkingConfiguration: {
              maxTokens: data.maxTokens,
              overlapPercentage: data.overlapPercentage,
            },
          },
        }
      : undefined,
  }
}
