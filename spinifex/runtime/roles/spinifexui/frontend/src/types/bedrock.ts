import type {
  CreateGuardrailCommandInput,
  GetGuardrailCommandOutput,
  GuardrailPiiEntityType,
  GuardrailSensitiveInformationAction,
  UpdateGuardrailCommandInput,
} from "@aws-sdk/client-bedrock"
import { z } from "zod"

// Mirrors the field constraints CreateGuardrail/UpdateGuardrail enforce, so the
// form rejects what the backend would reject before the round trip. Value
// lists are pinned to the SDK's own enums via `satisfies` so a mismatch with a
// future SDK bump is a compile error rather than a silently stale dropdown.

// The actions the PII and regex filters enforce. The backend refuses NONE.
export const SENSITIVE_INFORMATION_ACTIONS = [
  "BLOCK",
  "ANONYMIZE",
] as const satisfies readonly GuardrailSensitiveInformationAction[]

// The PII types that have a detector. The backend refuses every other type.
export const PII_ENTITY_TYPES = [
  "AWS_ACCESS_KEY",
  "AWS_SECRET_KEY",
  "CREDIT_DEBIT_CARD_NUMBER",
  "EMAIL",
  "IP_ADDRESS",
  "PHONE",
  "URL",
  "US_SOCIAL_SECURITY_NUMBER",
] as const satisfies readonly GuardrailPiiEntityType[]

export type SupportedPiiEntityType = (typeof PII_ENTITY_TYPES)[number]

// What each detector's fixed pattern matches, so the form can state its limits.
export const PII_ENTITY_PATTERNS: Record<SupportedPiiEntityType, string> = {
  AWS_ACCESS_KEY: "AKIA followed by 16 uppercase letters or digits.",
  AWS_SECRET_KEY:
    "Any 40-character run of letters, digits, + and /. Other 40-character values, such as SHA-1 hashes, also match.",
  CREDIT_DEBIT_CARD_NUMBER:
    "13 to 16 digits in groups of four, with optional spaces or hyphens. There is no checksum test.",
  EMAIL: "name@domain addresses with a top-level domain of 2 or more letters.",
  IP_ADDRESS: "IPv4 addresses and full eight-group IPv6 addresses.",
  PHONE: "North American 10-digit numbers, with an optional +1.",
  URL: "Links that start with http:// or https://.",
  US_SOCIAL_SECURITY_NUMBER: "Numbers written as NNN-NN-NNNN.",
}

export function isSupportedPiiEntityType(
  type: unknown,
): type is SupportedPiiEntityType {
  return PII_ENTITY_TYPES.some((supported) => supported === type)
}

function isSupportedAction(
  action: string | undefined,
): action is (typeof SENSITIVE_INFORMATION_ACTIONS)[number] {
  return SENSITIVE_INFORMATION_ACTIONS.some((supported) => supported === action)
}

const MAX_GUARDRAIL_NAME_LEN = 50

// AWS's own guardrail name constraint: letters, digits, hyphens and
// underscores. Looser rules here would let the form accept a name Create
// would refuse.
export const guardrailNameField = z
  .string()
  .min(1, "Name is required")
  .max(
    MAX_GUARDRAIL_NAME_LEN,
    `Name must be at most ${MAX_GUARDRAIL_NAME_LEN} characters`,
  )
  .regex(
    /^[0-9a-zA-Z-_]+$/,
    "Name may contain only letters, digits, hyphens and underscores",
  )

export const guardrailTopicSchema = z.object({
  name: z.string().min(1, "Topic name is required"),
  definition: z.string().min(1, "Definition is required"),
  // One example prompt per line; blank lines are dropped on submit.
  examplesText: z.string(),
})

export type GuardrailTopicFormData = z.infer<typeof guardrailTopicSchema>

export const guardrailWordSchema = z.object({
  text: z.string().min(1, "Word text is required"),
})

export const guardrailPiiEntitySchema = z.object({
  type: z.enum(PII_ENTITY_TYPES),
  action: z.enum(SENSITIVE_INFORMATION_ACTIONS),
})

export const guardrailRegexSchema = z.object({
  name: z.string().min(1, "Name is required"),
  pattern: z.string().min(1, "Pattern is required"),
  action: z.enum(SENSITIVE_INFORMATION_ACTIONS),
  description: z.string(),
})

export const guardrailFormSchema = z.object({
  name: guardrailNameField,
  description: z.string(),
  blockedInputMessaging: z.string().min(1, "Blocked input message is required"),
  blockedOutputsMessaging: z
    .string()
    .min(1, "Blocked output message is required"),
  topics: z.array(guardrailTopicSchema),
  words: z.array(guardrailWordSchema),
  piiEntities: z.array(guardrailPiiEntitySchema),
  regexes: z.array(guardrailRegexSchema),
})

export type GuardrailFormData = z.infer<typeof guardrailFormSchema>

export const EMPTY_GUARDRAIL_FORM_DEFAULTS: GuardrailFormData = {
  name: "",
  description: "",
  blockedInputMessaging: "",
  blockedOutputsMessaging: "",
  topics: [],
  words: [],
  piiEntities: [],
  regexes: [],
}

// An optional string field is sent only when it carries something: an empty
// string is still a value as far as the SDK is concerned.
function optional(value: string): string | undefined {
  return value.length > 0 ? value : undefined
}

function examplesFromText(text: string): string[] {
  return text
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line.length > 0)
}

function toTopicPolicyConfig(
  topics: GuardrailTopicFormData[],
): CreateGuardrailCommandInput["topicPolicyConfig"] {
  if (topics.length === 0) {
    return undefined
  }

  return {
    topicsConfig: topics.map((topic) => ({
      name: topic.name,
      definition: topic.definition,
      type: "DENY",
      examples: examplesFromText(topic.examplesText),
    })),
  }
}

function toWordPolicyConfig(
  words: GuardrailFormData["words"],
): CreateGuardrailCommandInput["wordPolicyConfig"] {
  if (words.length === 0) {
    return undefined
  }

  return { wordsConfig: words }
}

function toSensitiveInformationPolicyConfig(
  piiEntities: GuardrailFormData["piiEntities"],
  regexes: GuardrailFormData["regexes"],
): CreateGuardrailCommandInput["sensitiveInformationPolicyConfig"] {
  if (piiEntities.length === 0 && regexes.length === 0) {
    return undefined
  }

  return {
    piiEntitiesConfig: piiEntities.length > 0 ? piiEntities : undefined,
    regexesConfig:
      regexes.length > 0
        ? regexes.map((regex) => ({
            name: regex.name,
            pattern: regex.pattern,
            action: regex.action,
            description: optional(regex.description),
          }))
        : undefined,
  }
}

// The form holds only settings the guardrail engine enforces, so create and
// update send no content, grounding, managed word list, KMS key or tags.
export function formToCreateInput(
  data: GuardrailFormData,
): CreateGuardrailCommandInput {
  return {
    name: data.name,
    description: optional(data.description),
    blockedInputMessaging: data.blockedInputMessaging,
    blockedOutputsMessaging: data.blockedOutputsMessaging,
    topicPolicyConfig: toTopicPolicyConfig(data.topics),
    wordPolicyConfig: toWordPolicyConfig(data.words),
    sensitiveInformationPolicyConfig: toSensitiveInformationPolicyConfig(
      data.piiEntities,
      data.regexes,
    ),
  }
}

// UpdateGuardrail mutates the DRAFT version only and replaces its whole config.
export function formToUpdateInput(
  guardrailIdentifier: string,
  data: GuardrailFormData,
): UpdateGuardrailCommandInput {
  return {
    guardrailIdentifier,
    name: data.name,
    description: optional(data.description),
    blockedInputMessaging: data.blockedInputMessaging,
    blockedOutputsMessaging: data.blockedOutputsMessaging,
    topicPolicyConfig: toTopicPolicyConfig(data.topics),
    wordPolicyConfig: toWordPolicyConfig(data.words),
    sensitiveInformationPolicyConfig: toSensitiveInformationPolicyConfig(
      data.piiEntities,
      data.regexes,
    ),
  }
}

// Maps GetGuardrail's read shapes back into the *Config write shapes the edit
// form submits. The form holds only the supported PII types and actions.
export function guardrailToForm(
  guardrail: GetGuardrailCommandOutput,
): GuardrailFormData {
  const topics = guardrail.topicPolicy?.topics ?? []
  const words = guardrail.wordPolicy?.words ?? []
  const piiEntities = guardrail.sensitiveInformationPolicy?.piiEntities ?? []
  const regexes = guardrail.sensitiveInformationPolicy?.regexes ?? []

  return {
    name: guardrail.name ?? "",
    description: guardrail.description ?? "",
    blockedInputMessaging: guardrail.blockedInputMessaging ?? "",
    blockedOutputsMessaging: guardrail.blockedOutputsMessaging ?? "",
    topics: topics.map((topic) => ({
      name: topic.name ?? "",
      definition: topic.definition ?? "",
      examplesText: (topic.examples ?? []).join("\n"),
    })),
    words: words.map((word) => ({ text: word.text ?? "" })),
    piiEntities: piiEntities.flatMap((entity) =>
      isSupportedPiiEntityType(entity.type) && isSupportedAction(entity.action)
        ? [{ type: entity.type, action: entity.action }]
        : [],
    ),
    regexes: regexes.flatMap((regex) =>
      isSupportedAction(regex.action)
        ? [
            {
              name: regex.name ?? "",
              pattern: regex.pattern ?? "",
              action: regex.action,
              description: regex.description ?? "",
            },
          ]
        : [],
    ),
  }
}
