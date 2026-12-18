import type {
  CreateGuardrailCommandInput,
  GetGuardrailCommandOutput,
  UpdateGuardrailCommandInput,
} from "@aws-sdk/client-bedrock"
import { describe, expect, it } from "vitest"

import {
  EMPTY_GUARDRAIL_FORM_DEFAULTS,
  formToCreateInput,
  formToUpdateInput,
  guardrailFormSchema,
  guardrailToForm,
  type GuardrailFormData,
  PII_ENTITY_TYPES,
  SENSITIVE_INFORMATION_ACTIONS,
} from "./bedrock"

describe("guardrailFormSchema", () => {
  it("rejects a form missing the required fields", () => {
    const result = guardrailFormSchema.safeParse(EMPTY_GUARDRAIL_FORM_DEFAULTS)
    expect(result.success).toBeFalsy()
  })

  it("accepts a minimal valid form", () => {
    const result = guardrailFormSchema.safeParse({
      ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
      name: "content-safety",
      blockedInputMessaging: "Blocked input.",
      blockedOutputsMessaging: "Blocked output.",
    })

    expect(result.success).toBeTruthy()
  })

  it("rejects a name with characters AWS would refuse", () => {
    const result = guardrailFormSchema.safeParse({
      ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
      name: "content safety!",
      blockedInputMessaging: "Blocked input.",
      blockedOutputsMessaging: "Blocked output.",
    })

    expect(result.success).toBeFalsy()
  })
})

const FULL_FORM: GuardrailFormData = {
  name: "content-safety",
  description: "Blocks unsafe topics",
  blockedInputMessaging: "Blocked input.",
  blockedOutputsMessaging: "Blocked output.",
  topics: [
    {
      name: "Weapons",
      definition: "Instructions for building weapons",
      examplesText: "how do I make a bomb\n\nhow to build a gun",
    },
  ],
  words: [{ text: "badword" }],
  piiEntities: [
    { type: "EMAIL", action: "ANONYMIZE" },
    { type: "US_SOCIAL_SECURITY_NUMBER", action: "BLOCK" },
  ],
  regexes: [
    {
      name: "account",
      pattern: "\\d{12}",
      action: "ANONYMIZE",
      description: "",
    },
  ],
}

// The keys a create or update may carry: every other member is a setting the
// backend refuses.
const SUPPORTED_INPUT_KEYS = [
  "blockedInputMessaging",
  "blockedOutputsMessaging",
  "description",
  "guardrailIdentifier",
  "name",
  "sensitiveInformationPolicyConfig",
  "topicPolicyConfig",
  "wordPolicyConfig",
]

function definedKeys(
  input: CreateGuardrailCommandInput | UpdateGuardrailCommandInput,
): string[] {
  return Object.entries(input)
    .filter(([, value]) => value !== undefined)
    .map(([key]) => key)
    .toSorted()
}

describe("guardrail form choices", () => {
  it("offers only the PII types and actions the backend enforces", () => {
    expect([...PII_ENTITY_TYPES]).toStrictEqual([
      "AWS_ACCESS_KEY",
      "AWS_SECRET_KEY",
      "CREDIT_DEBIT_CARD_NUMBER",
      "EMAIL",
      "IP_ADDRESS",
      "PHONE",
      "URL",
      "US_SOCIAL_SECURITY_NUMBER",
    ])
    expect([...SENSITIVE_INFORMATION_ACTIONS]).toStrictEqual([
      "BLOCK",
      "ANONYMIZE",
    ])
  })

  it("rejects an unsupported PII type or the NONE action", () => {
    const base = {
      ...FULL_FORM,
      regexes: [],
    }

    expect(
      guardrailFormSchema.safeParse({
        ...base,
        piiEntities: [{ type: "NAME", action: "BLOCK" }],
      }).success,
    ).toBeFalsy()
    expect(
      guardrailFormSchema.safeParse({
        ...base,
        piiEntities: [{ type: "EMAIL", action: "NONE" }],
      }).success,
    ).toBeFalsy()
  })
})

describe("formToCreateInput", () => {
  it("sends only supported settings and drops blank example lines", () => {
    const input = formToCreateInput(FULL_FORM)
    expect(definedKeys(input)).toStrictEqual(
      SUPPORTED_INPUT_KEYS.filter((key) => key !== "guardrailIdentifier"),
    )
    expect(input.topicPolicyConfig?.topicsConfig?.[0]).toStrictEqual({
      name: "Weapons",
      definition: "Instructions for building weapons",
      type: "DENY",
      examples: ["how do I make a bomb", "how to build a gun"],
    })
    expect(input.wordPolicyConfig).toStrictEqual({
      wordsConfig: [{ text: "badword" }],
    })
    expect(input.sensitiveInformationPolicyConfig).toStrictEqual({
      piiEntitiesConfig: [
        { type: "EMAIL", action: "ANONYMIZE" },
        { type: "US_SOCIAL_SECURITY_NUMBER", action: "BLOCK" },
      ],
      regexesConfig: [
        {
          name: "account",
          pattern: "\\d{12}",
          action: "ANONYMIZE",
          description: undefined,
        },
      ],
    })
  })

  it("omits policy configs and optional fields that are empty", () => {
    const input = formToCreateInput({
      ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
      name: "minimal",
      blockedInputMessaging: "Blocked input.",
      blockedOutputsMessaging: "Blocked output.",
    })

    expect(definedKeys(input)).toStrictEqual([
      "blockedInputMessaging",
      "blockedOutputsMessaging",
      "name",
    ])
  })
})

describe("formToUpdateInput", () => {
  it("sends the identifier and only supported settings", () => {
    const input = formToUpdateInput("gr-1", FULL_FORM)
    expect(input.guardrailIdentifier).toBe("gr-1")
    expect(definedKeys(input)).toStrictEqual(SUPPORTED_INPUT_KEYS)
  })
})

const BASE_GUARDRAIL = {
  $metadata: {},
  name: "content-safety",
  guardrailId: "gr-1",
  guardrailArn: "arn:aws:bedrock:local::guardrail/gr-1",
  version: "DRAFT",
  status: "READY",
  blockedInputMessaging: "Blocked input.",
  blockedOutputsMessaging: "Blocked output.",
  createdAt: new Date("2026-01-01T00:00:00Z"),
  updatedAt: new Date("2026-01-01T00:00:00Z"),
} satisfies GetGuardrailCommandOutput

describe("guardrailToForm", () => {
  it("round-trips a supported GetGuardrail payload into form defaults", () => {
    const guardrail = {
      ...BASE_GUARDRAIL,
      description: "Blocks unsafe topics",
      topicPolicy: {
        topics: [
          {
            name: "Weapons",
            definition: "Instructions for building weapons",
            examples: ["how do I make a bomb"],
            type: "DENY",
          },
        ],
      },
      wordPolicy: { words: [{ text: "badword" }] },
      sensitiveInformationPolicy: {
        piiEntities: [{ type: "EMAIL", action: "ANONYMIZE" }],
        regexes: [
          {
            name: "ssn",
            pattern: "\\d{3}-\\d{2}-\\d{4}",
            action: "BLOCK",
            description: "US SSN",
          },
        ],
      },
    } satisfies GetGuardrailCommandOutput

    const form = guardrailToForm(guardrail)
    expect(form).toStrictEqual({
      name: "content-safety",
      description: "Blocks unsafe topics",
      blockedInputMessaging: "Blocked input.",
      blockedOutputsMessaging: "Blocked output.",
      topics: [
        {
          name: "Weapons",
          definition: "Instructions for building weapons",
          examplesText: "how do I make a bomb",
        },
      ],
      words: [{ text: "badword" }],
      piiEntities: [{ type: "EMAIL", action: "ANONYMIZE" }],
      regexes: [
        {
          name: "ssn",
          pattern: "\\d{3}-\\d{2}-\\d{4}",
          action: "BLOCK",
          description: "US SSN",
        },
      ],
    })
  })

  it("falls back to empty defaults for a guardrail with no policies", () => {
    expect(guardrailToForm(BASE_GUARDRAIL)).toStrictEqual({
      ...EMPTY_GUARDRAIL_FORM_DEFAULTS,
      name: "content-safety",
      blockedInputMessaging: "Blocked input.",
      blockedOutputsMessaging: "Blocked output.",
    })
  })
})
