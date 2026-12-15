import {
  CreateGuardrailCommand,
  type GuardrailStatus,
  UpdateGuardrailCommand,
} from "@aws-sdk/client-bedrock"
import { screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() =>
  vi.fn().mockResolvedValue({ guardrailId: "gr-new" }),
)

const mockNavigate = vi.hoisted(() => vi.fn())

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal, { navigate: mockNavigate })
})

import { createTestQueryClient, renderWithClient } from "@/test/render"
import {
  EMPTY_GUARDRAIL_FORM_DEFAULTS,
  type GuardrailFormData,
} from "@/types/bedrock"

import { GuardrailFormPage } from "./guardrail-form-page"

function renderCreate(onClose = vi.fn()) {
  renderWithClient(
    <GuardrailFormPage
      defaultValues={EMPTY_GUARDRAIL_FORM_DEFAULTS}
      mode="create"
      onClose={onClose}
    />,
    createTestQueryClient(),
  )

  return onClose
}

async function fillRequired(user: ReturnType<typeof userEvent.setup>) {
  await user.type(screen.getByLabelText("Name"), "content-safety")
  await user.type(
    screen.getByLabelText("Blocked input message"),
    "Blocked input.",
  )
  await user.type(
    screen.getByLabelText("Blocked output message"),
    "Blocked output.",
  )
}

// Paste keeps the input to one event, so the test stays fast on a loaded host.
async function pasteInto(
  user: ReturnType<typeof userEvent.setup>,
  element: HTMLElement,
  value: string,
) {
  await user.click(element)
  await user.paste(value)
}

const EDIT_DEFAULTS: GuardrailFormData = {
  ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
  name: "content-safety",
  blockedInputMessaging: "Blocked input.",
  blockedOutputsMessaging: "Blocked output.",
}

function renderEdit(status?: GuardrailStatus) {
  return renderWithClient(
    <GuardrailFormPage
      defaultValues={EDIT_DEFAULTS}
      guardrailId="gr-1"
      mode="edit"
      status={status}
    />,
    createTestQueryClient(),
  )
}

// The settings the backend refuses must never reach CreateGuardrail or UpdateGuardrail.
function expectOnlySupportedSettingsSent() {
  const input = mockSend.mock.calls.at(-1)?.[0].input
  expect(input.contentPolicyConfig).toBeUndefined()
  expect(input.contextualGroundingPolicyConfig).toBeUndefined()
  expect(input.kmsKeyId).toBeUndefined()
  expect(input.tags).toBeUndefined()
  expect(input.wordPolicyConfig?.managedWordListsConfig).toBeUndefined()
}

async function optionsOf(
  user: ReturnType<typeof userEvent.setup>,
  label: string,
): Promise<(string | null)[]> {
  await user.click(screen.getByLabelText(label))
  const options = await screen.findAllByRole("option")
  const texts = options.map((option) => option.textContent)
  await user.keyboard("{Escape}")

  return texts
}

function expectNoUnsupportedControls() {
  expect(screen.queryByText("Tags")).toBeNull()
  expect(screen.queryByLabelText("KMS key ARN")).toBeNull()
  expect(screen.queryByText("Content filters")).toBeNull()
  expect(screen.queryByText("Contextual grounding")).toBeNull()
  expect(screen.queryByRole("switch", { name: "Block profanity" })).toBeNull()
}

describe("GuardrailFormPage create mode", () => {
  it("renders the required fields and the create submit label", () => {
    renderCreate()
    expect(screen.getByLabelText("Name")).toBeInTheDocument()
    expect(screen.getByLabelText("Blocked input message")).toBeInTheDocument()
    expect(screen.getByLabelText("Blocked output message")).toBeInTheDocument()
    expect(
      screen.getByRole("button", { name: "Create Guardrail" }),
    ).toBeInTheDocument()
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("shows the supported filters and hides the unsupported ones", () => {
    renderCreate()
    expect(screen.getByText("Denied topics")).toBeInTheDocument()
    expect(screen.getByText("Word filters")).toBeInTheDocument()
    expect(screen.getByText("Sensitive information")).toBeInTheDocument()
    expect(
      screen.getByText(/can miss values that are written in a different form/),
    ).toBeInTheDocument()
    expectNoUnsupportedControls()
  })

  it("offers only supported PII types and actions and states each pattern", async () => {
    const user = userEvent.setup()
    renderCreate()

    await user.click(screen.getByRole("button", { name: "Add PII entity" }))

    await expect(optionsOf(user, "PII type")).resolves.toStrictEqual([
      "AWS_ACCESS_KEY",
      "AWS_SECRET_KEY",
      "CREDIT_DEBIT_CARD_NUMBER",
      "EMAIL",
      "IP_ADDRESS",
      "PHONE",
      "URL",
      "US_SOCIAL_SECURITY_NUMBER",
    ])
    await expect(optionsOf(user, "Action")).resolves.toStrictEqual([
      "BLOCK",
      "ANONYMIZE",
    ])
    expect(
      screen.getByText(/^Matches: name@domain addresses/),
    ).toBeInTheDocument()
  })

  it("sends only supported settings for a word and an anonymized PII entity", async () => {
    const user = userEvent.setup()
    const onClose = renderCreate()

    await pasteInto(user, screen.getByLabelText("Name"), "gr")
    await pasteInto(user, screen.getByLabelText("Blocked input message"), "in")
    await pasteInto(
      user,
      screen.getByLabelText("Blocked output message"),
      "out",
    )
    await user.click(screen.getByRole("button", { name: "Add word" }))
    await pasteInto(
      user,
      screen.getByPlaceholderText("Blocked word or phrase"),
      "forbiddenword",
    )
    await user.click(screen.getByRole("button", { name: "Add PII entity" }))
    await user.click(screen.getByLabelText("Action"))
    await user.click(await screen.findByRole("option", { name: "ANONYMIZE" }))
    await user.click(screen.getByRole("button", { name: "Create Guardrail" }))

    await waitFor(() => {
      expect(onClose).toHaveBeenCalledWith("gr-new")
    })
    const command = mockSend.mock.calls
      .map((call): unknown => call[0])
      .findLast(
        (sent): sent is CreateGuardrailCommand =>
          sent instanceof CreateGuardrailCommand,
      )
    expect(command).toBeDefined()
    const input = command?.input
    expect(input?.wordPolicyConfig).toStrictEqual({
      wordsConfig: [{ text: "forbiddenword" }],
    })
    expect(
      input?.sensitiveInformationPolicyConfig?.piiEntitiesConfig,
    ).toStrictEqual([{ type: "EMAIL", action: "ANONYMIZE" }])
    expectOnlySupportedSettingsSent()
  })

  it("submits CreateGuardrailCommand and opens the new guardrail", async () => {
    const user = userEvent.setup()
    const onClose = renderCreate()

    await fillRequired(user)
    await user.click(screen.getByRole("button", { name: "Create Guardrail" }))

    await screen.findByRole("button", { name: "Create Guardrail" })
    expect(mockSend).toHaveBeenCalled()
    const input = mockSend.mock.calls[0]?.[0].input
    expect(input.name).toBe("content-safety")
    expect(onClose).toHaveBeenCalledWith("gr-new")
  })

  it("keeps the form open with the error when the create fails", async () => {
    mockSend.mockRejectedValueOnce(new Error("quota reached"))
    const user = userEvent.setup()
    const onClose = renderCreate()

    await fillRequired(user)
    await user.click(screen.getByRole("button", { name: "Create Guardrail" }))

    await expect(
      screen.findByText("Failed to create the guardrail"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByLabelText("Name")).toBeEnabled()
    expect(onClose).not.toHaveBeenCalled()
  })

  it("closes the panel on cancel", async () => {
    const user = userEvent.setup()
    const onClose = renderCreate()

    await user.click(screen.getByRole("button", { name: "Cancel" }))

    expect(onClose).toHaveBeenCalledWith()
  })
})

describe("GuardrailFormPage edit mode", () => {
  it("prefills the form from defaultValues and hides unsupported settings", () => {
    renderEdit()
    expect(screen.getByLabelText("Name")).toHaveValue("content-safety")
    expectNoUnsupportedControls()
    expect(
      screen.getByRole("button", { name: "Save Changes" }),
    ).toBeInTheDocument()
  })

  it("submits UpdateGuardrailCommand with the guardrail id and navigates to the detail route", async () => {
    const user = userEvent.setup()
    renderEdit()

    await user.click(screen.getByRole("button", { name: "Save Changes" }))

    await screen.findByRole("button", { name: "Save Changes" })
    expect(mockSend).toHaveBeenCalled()
    const input = mockSend.mock.calls[0]?.[0].input
    expect(input.guardrailIdentifier).toBe("gr-1")
    expect(mockNavigate).toHaveBeenCalledWith({
      params: { guardrailId: "gr-1" },
      to: "/bedrock/list-guardrails/$guardrailId",
    })
  })

  it("saves an edit without any unsupported setting", async () => {
    const user = userEvent.setup()
    renderEdit()

    await user.click(screen.getByRole("button", { name: "Add word" }))
    await user.type(
      screen.getByPlaceholderText("Blocked word or phrase"),
      "otherword",
    )
    await user.click(screen.getByRole("button", { name: "Save Changes" }))

    await screen.findByRole("button", { name: "Save Changes" })
    const input = mockSend.mock.calls.at(-1)?.[0].input
    expect(input.wordPolicyConfig).toStrictEqual({
      wordsConfig: [{ text: "otherword" }],
    })
    expectOnlySupportedSettingsSent()
  })

  it("keeps the Save Changes action without a notice for a ready draft", () => {
    renderEdit("READY")
    expect(screen.queryByRole("alert")).toBeNull()
    expect(
      screen.getByRole("button", { name: "Save Changes" }),
    ).toBeInTheDocument()
    expect(
      screen.queryByRole("button", { name: "Replace Draft Configuration" }),
    ).toBeNull()
  })

  it("explains that saving a failed draft replaces it, and sends the displayed settings only on save", async () => {
    const user = userEvent.setup()
    renderEdit("FAILED")

    const notice = screen.getByRole("alert")
    expect(notice).toHaveTextContent("Ochre cannot apply this draft")
    expect(notice).toHaveTextContent(
      /the settings on this page replace the full draft configuration/,
    )
    expect(screen.queryByRole("button", { name: "Save Changes" })).toBeNull()
    expectNoUnsupportedControls()
    expect(mockSend).not.toHaveBeenCalled()

    await user.click(
      screen.getByRole("button", { name: "Replace Draft Configuration" }),
    )

    await waitFor(() => {
      expect(mockNavigate).toHaveBeenCalledWith({
        params: { guardrailId: "gr-1" },
        to: "/bedrock/list-guardrails/$guardrailId",
      })
    })
    const command = mockSend.mock.calls
      .map((call): unknown => call[0])
      .findLast(
        (sent): sent is UpdateGuardrailCommand =>
          sent instanceof UpdateGuardrailCommand,
      )
    expect(command?.input.guardrailIdentifier).toBe("gr-1")
    expect(command?.input.name).toBe("content-safety")
    expect(command?.input.blockedInputMessaging).toBe("Blocked input.")
    expectOnlySupportedSettingsSent()
  })

  it("cancels back to the guardrail detail route", async () => {
    const user = userEvent.setup()
    renderEdit()

    await user.click(screen.getByRole("button", { name: "Cancel" }))

    expect(mockNavigate).toHaveBeenCalledWith({
      params: { guardrailId: "gr-1" },
      to: "/bedrock/list-guardrails/$guardrailId",
    })
  })
})
