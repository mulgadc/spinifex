import type { ListFoundationModelsCommandOutput } from "@aws-sdk/client-bedrock"
import { CreateKnowledgeBaseCommand } from "@aws-sdk/client-bedrock-agent"
import { screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() =>
  vi.fn().mockResolvedValue({
    knowledgeBase: { knowledgeBaseId: "kb-new" },
  }),
)

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

import { foundationModelsQueryOptions } from "@/queries/bedrock"
import { createTestQueryClient, renderWithClient } from "@/test/render"

import { KnowledgeBaseFormPage } from "./knowledge-base-form-page"

const MODELS: ListFoundationModelsCommandOutput = {
  $metadata: {},
  modelSummaries: [
    {
      modelArn: "arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5",
      modelId: "nomic-embed-text-v1.5",
      modelName: "Nomic Embed Text v1.5",
      outputModalities: ["EMBEDDING"],
    },
    {
      modelArn: "arn:aws:bedrock:local::foundation-model/meta.llama3-2-1b",
      modelId: "meta.llama3-2-1b",
      modelName: "Llama 3.2 1B Instruct",
      outputModalities: ["TEXT"],
    },
  ],
}

const ROLE_ARN = "arn:aws:iam::123456789012:role/kb-role"
const DB_ARN = "arn:aws:rds:us-east-1:123456789012:db:kb-db"

async function fillRequired(user: ReturnType<typeof userEvent.setup>) {
  await user.type(screen.getByLabelText("Name"), "docs-kb")
  await user.click(screen.getByLabelText("Embedding model"))
  await user.click(
    screen.getByRole("option", { name: "Nomic Embed Text v1.5" }),
  )
  await user.type(screen.getByLabelText("Execution role ARN"), ROLE_ARN)
  await user.type(screen.getByLabelText("DB instance ARN"), DB_ARN)
  await user.type(screen.getByLabelText("Database"), "kb")
  await user.type(screen.getByLabelText("Table"), "public.chunks")
}

function renderCreate(onClose = vi.fn()) {
  const queryClient = createTestQueryClient()
  queryClient.setQueryData(foundationModelsQueryOptions.queryKey, MODELS)

  renderWithClient(<KnowledgeBaseFormPage onClose={onClose} />, queryClient)

  return onClose
}

describe("KnowledgeBaseFormPage", () => {
  it("renders the required fields", () => {
    renderCreate()
    expect(screen.getByLabelText("Name")).toBeInTheDocument()
    expect(screen.getByLabelText("Embedding model")).toBeInTheDocument()
    expect(screen.getByLabelText("Dimensions")).toBeInTheDocument()
    expect(
      screen.getByRole("button", { name: "Create Knowledge Base" }),
    ).toBeInTheDocument()
  })

  it("notes that data sources are added after the knowledge base is created", () => {
    renderCreate()
    expect(
      screen.getByText(/add one or more S3 data sources to it/),
    ).toBeInTheDocument()
  })

  it("only offers models with an EMBEDDING output modality", async () => {
    const user = userEvent.setup()
    renderCreate()

    await user.click(screen.getByLabelText("Embedding model"))
    expect(
      screen.getByRole("option", { name: "Nomic Embed Text v1.5" }),
    ).toBeInTheDocument()
    expect(
      screen.queryByRole("option", { name: "Llama 3.2 1B Instruct" }),
    ).toBeNull()
  })

  it("submits CreateKnowledgeBaseCommand and opens the new knowledge base", async () => {
    const user = userEvent.setup()
    const onClose = renderCreate()

    await fillRequired(user)
    await user.click(
      screen.getByRole("button", { name: "Create Knowledge Base" }),
    )

    await screen.findByRole("button", { name: "Create Knowledge Base" })
    expect(mockSend).toHaveBeenCalled()
    const sent: unknown[] = mockSend.mock.calls.flat()
    const command = sent.find(
      (call): call is CreateKnowledgeBaseCommand =>
        call instanceof CreateKnowledgeBaseCommand,
    )
    const input = command?.input
    expect(input?.name).toBe("docs-kb")
    expect(input?.roleArn).toBe(ROLE_ARN)
    expect(input?.storageConfiguration?.type).toBe("RDS")
    expect(input?.storageConfiguration?.rdsConfiguration).toMatchObject({
      resourceArn: DB_ARN,
      databaseName: "kb",
      tableName: "public.chunks",
    })
    expect(JSON.stringify(input)).not.toContain("credentialsSecretArn")
    expect(
      input?.knowledgeBaseConfiguration?.vectorKnowledgeBaseConfiguration
        ?.embeddingModelArn,
    ).toBe("arn:aws:bedrock:local::foundation-model/nomic-embed-text-v1.5")
    expect(onClose).toHaveBeenCalledWith("kb-new")
  })

  it("blocks submit while a required field is empty", async () => {
    const user = userEvent.setup()
    renderCreate()
    mockSend.mockClear()

    await fillRequired(user)
    await user.clear(screen.getByLabelText("Execution role ARN"))
    await user.click(
      screen.getByRole("button", { name: "Create Knowledge Base" }),
    )

    await expect(
      screen.findByText("Execution role ARN is required"),
    ).resolves.toBeInTheDocument()
    expect(mockSend).not.toHaveBeenCalled()
  })

  it("prefills the AWS default field names", () => {
    renderCreate()
    expect(screen.getByLabelText("Primary key field")).toHaveValue("id")
    expect(screen.getByLabelText("Vector field")).toHaveValue("embedding")
    expect(screen.getByLabelText("Text field")).toHaveValue("chunks")
    expect(screen.getByLabelText("Metadata field")).toHaveValue("metadata")
  })

  it("states the role trust, PassRole and existing-table requirements", () => {
    renderCreate()
    expect(screen.getByText(/trust bedrock.amazonaws.com/)).toBeInTheDocument()
    expect(screen.getByText(/iam:PassRole/)).toBeInTheDocument()
    expect(screen.getByText(/must already exist/)).toBeInTheDocument()
  })

  it("prefills dimensions with the known value for the selected model", async () => {
    const user = userEvent.setup()
    renderCreate()

    await user.click(screen.getByLabelText("Embedding model"))
    await user.click(
      screen.getByRole("option", { name: "Nomic Embed Text v1.5" }),
    )

    expect(screen.getByLabelText("Dimensions")).toHaveValue(768)
  })

  it("shows an AWS CLI create command built from the RDS fields", async () => {
    const user = userEvent.setup()
    renderCreate()

    await fillRequired(user)
    await user.click(screen.getByRole("button", { name: /AWS CLI/ }))

    const text = screen.getByRole("code").textContent
    expect(text).toContain("parameter_validation = false")
    expect(text).toContain("aws bedrock-agent create-knowledge-base")
    expect(text).toContain("--cli-input-json")
    expect(text).toContain(DB_ARN)
    expect(text).toContain('"type":"RDS"')
    expect(text).not.toContain("credentialsSecretArn")
  })

  it("closes the panel on cancel", async () => {
    const user = userEvent.setup()
    const onClose = renderCreate()

    await user.click(screen.getByRole("button", { name: "Cancel" }))

    expect(onClose).toHaveBeenCalledWith()
  })
})
