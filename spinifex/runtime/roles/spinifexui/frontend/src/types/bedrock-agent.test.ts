import { describe, expect, it } from "vitest"

import {
  dataSourceFormSchema,
  type DataSourceFormData,
  dimensionsForModelArn,
  EMPTY_DATA_SOURCE_FORM_DEFAULTS,
  EMPTY_KB_FORM_DEFAULTS,
  formToCreateDataSourceInput,
  formToCreateKnowledgeBaseInput,
  kbFormSchema,
  type KnowledgeBaseFormData,
} from "./bedrock-agent"

const RDS_FIELDS = {
  roleArn: "arn:aws:iam::123456789012:role/kb-role",
  dbInstanceArn: "arn:aws:rds:us-east-1:123456789012:db:kb-db",
  databaseName: "kb",
  tableName: "public.chunks",
}

const FULL_KB_FORM: KnowledgeBaseFormData = {
  ...EMPTY_KB_FORM_DEFAULTS,
  ...RDS_FIELDS,
  name: "docs-kb",
  description: "Product docs",
  embeddingModelArn:
    "arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5",
  dimensions: 768,
}

describe("kbFormSchema", () => {
  it("rejects a form missing the required fields", () => {
    const result = kbFormSchema.safeParse(EMPTY_KB_FORM_DEFAULTS)
    expect(result.success).toBeFalsy()
  })

  it("rejects dimensions that are zero or negative", () => {
    const result = kbFormSchema.safeParse({
      ...EMPTY_KB_FORM_DEFAULTS,
      name: "docs-kb",
      embeddingModelArn:
        "arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5",
      dimensions: 0,
    })

    expect(result.success).toBeFalsy()
  })

  it("accepts a minimal valid form", () => {
    const result = kbFormSchema.safeParse({
      ...EMPTY_KB_FORM_DEFAULTS,
      name: "docs-kb",
      embeddingModelArn:
        "arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5",
      dimensions: 768,
      ...RDS_FIELDS,
    })

    expect(result.success).toBeTruthy()
  })

  it.each([
    "roleArn",
    "dbInstanceArn",
    "databaseName",
    "tableName",
    "primaryKeyField",
    "vectorField",
    "textField",
    "metadataField",
  ] as const)("rejects an empty %s", (field) => {
    const result = kbFormSchema.safeParse({
      ...FULL_KB_FORM,
      [field]: "",
    })

    expect(result.success).toBeFalsy()
  })
})

describe("dimensionsForModelArn", () => {
  it("returns the known dimensions for a self-hosted embedder", () => {
    expect(
      dimensionsForModelArn(
        "arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5",
      ),
    ).toBe(768)
  })

  it("returns undefined for an unknown model", () => {
    expect(
      dimensionsForModelArn(
        "arn:aws:bedrock:local::foundation-model/some-unknown-model",
      ),
    ).toBeUndefined()
  })
})

describe("formToCreateKnowledgeBaseInput", () => {
  it("maps the form to an RDS storageConfiguration with the AWS field defaults", () => {
    const input = formToCreateKnowledgeBaseInput(FULL_KB_FORM)
    expect(input.storageConfiguration).toStrictEqual({
      type: "RDS",
      rdsConfiguration: {
        resourceArn: RDS_FIELDS.dbInstanceArn,
        databaseName: "kb",
        tableName: "public.chunks",
        fieldMapping: {
          primaryKeyField: "id",
          vectorField: "embedding",
          textField: "chunks",
          metadataField: "metadata",
        },
      },
    })
  })

  it("sends no credentialsSecretArn", () => {
    const input = formToCreateKnowledgeBaseInput(FULL_KB_FORM)
    expect(JSON.stringify(input)).not.toContain("credentialsSecretArn")
  })

  it("builds a VECTOR knowledgeBaseConfiguration with the embedding model and dimensions", () => {
    const input = formToCreateKnowledgeBaseInput(FULL_KB_FORM)
    expect(input.knowledgeBaseConfiguration?.type).toBe("VECTOR")

    const vectorConfig =
      input.knowledgeBaseConfiguration?.vectorKnowledgeBaseConfiguration

    expect(vectorConfig?.embeddingModelArn).toBe(FULL_KB_FORM.embeddingModelArn)
    expect(
      vectorConfig?.embeddingModelConfiguration
        ?.bedrockEmbeddingModelConfiguration?.dimensions,
    ).toBe(768)
  })

  it("sends the role ARN the customer entered", () => {
    const input = formToCreateKnowledgeBaseInput(FULL_KB_FORM)

    expect(input.roleArn).toBe(RDS_FIELDS.roleArn)
  })

  it("omits description when blank", () => {
    const input = formToCreateKnowledgeBaseInput({
      ...FULL_KB_FORM,
      description: "",
    })

    expect(input.description).toBeUndefined()
  })
})

describe("dataSourceFormSchema", () => {
  it("rejects a form missing name and bucketArn", () => {
    const result = dataSourceFormSchema.safeParse(
      EMPTY_DATA_SOURCE_FORM_DEFAULTS,
    )

    expect(result.success).toBeFalsy()
  })

  it("rejects a bucketArn that is not an S3 ARN", () => {
    const result = dataSourceFormSchema.safeParse({
      ...EMPTY_DATA_SOURCE_FORM_DEFAULTS,
      name: "s3-docs",
      bucketArn: "not-an-arn",
    })

    expect(result.success).toBeFalsy()
  })

  it("accepts a minimal valid form", () => {
    const result = dataSourceFormSchema.safeParse({
      ...EMPTY_DATA_SOURCE_FORM_DEFAULTS,
      name: "s3-docs",
      bucketArn: "arn:aws:s3:::docs-bucket",
    })

    expect(result.success).toBeTruthy()
  })
})

const FULL_DATA_SOURCE_FORM: DataSourceFormData = {
  ...EMPTY_DATA_SOURCE_FORM_DEFAULTS,
  name: "s3-docs",
  bucketArn: "arn:aws:s3:::docs-bucket",
}

describe("formToCreateDataSourceInput", () => {
  it("builds the S3 dataSourceConfiguration with the knowledge base id", () => {
    const input = formToCreateDataSourceInput("kb-1", FULL_DATA_SOURCE_FORM)
    expect(input.knowledgeBaseId).toBe("kb-1")
    expect(input.dataSourceConfiguration?.type).toBe("S3")
    expect(input.dataSourceConfiguration?.s3Configuration?.bucketArn).toBe(
      "arn:aws:s3:::docs-bucket",
    )
  })

  it("omits inclusionPrefixes when the prefix is blank", () => {
    const input = formToCreateDataSourceInput("kb-1", FULL_DATA_SOURCE_FORM)
    expect(
      input.dataSourceConfiguration?.s3Configuration?.inclusionPrefixes,
    ).toBeUndefined()
  })

  it("sets inclusionPrefixes to a single-element array when provided", () => {
    const input = formToCreateDataSourceInput("kb-1", {
      ...FULL_DATA_SOURCE_FORM,
      inclusionPrefix: "docs/",
    })

    expect(
      input.dataSourceConfiguration?.s3Configuration?.inclusionPrefixes,
    ).toStrictEqual(["docs/"])
  })

  it("omits vectorIngestionConfiguration when chunking is disabled", () => {
    const input = formToCreateDataSourceInput("kb-1", FULL_DATA_SOURCE_FORM)
    expect(input.vectorIngestionConfiguration).toBeUndefined()
  })

  it("builds a FIXED_SIZE chunkingConfiguration when chunking is enabled", () => {
    const input = formToCreateDataSourceInput("kb-1", {
      ...FULL_DATA_SOURCE_FORM,
      chunkingEnabled: true,
      maxTokens: 400,
      overlapPercentage: 15,
    })

    const chunking = input.vectorIngestionConfiguration?.chunkingConfiguration
    expect(chunking?.chunkingStrategy).toBe("FIXED_SIZE")
    expect(chunking?.fixedSizeChunkingConfiguration).toStrictEqual({
      maxTokens: 400,
      overlapPercentage: 15,
    })
  })
})
