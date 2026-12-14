import type { CORSRule } from "@aws-sdk/client-s3"
import { z } from "zod"

// The keys of a rule in the S3 console's JSON, in the order it shows them.
const LIST_KEYS = [
  "AllowedHeaders",
  "AllowedMethods",
  "AllowedOrigins",
  "ExposeHeaders",
] as const satisfies readonly (keyof CORSRule)[]

const RULE_KEYS = [...LIST_KEYS, "MaxAgeSeconds", "ID"].join(", ")

function stringList(key: string) {
  return z
    .array(z.string(), { error: `${key} must be a list of strings.` })
    .optional()
}

// Only the shape the SDK can send: it drops an unknown key without an error.
// The rule count, methods and wildcards are left to the server.
const corsDocument = z.array(
  z.strictObject(
    {
      AllowedHeaders: stringList("AllowedHeaders"),
      AllowedMethods: stringList("AllowedMethods"),
      AllowedOrigins: stringList("AllowedOrigins"),
      ExposeHeaders: stringList("ExposeHeaders"),
      // z.int() takes safe integers only, so a value JSON.parse rounded fails.
      MaxAgeSeconds: z
        .int({ error: "MaxAgeSeconds must be a whole number." })
        .optional(),
      ID: z.string({ error: "ID must be a string." }).optional(),
    },
    {
      error: (issue) =>
        issue.code === "unrecognized_keys"
          ? `has an unknown key "${issue.keys.join('", "')}". The keys are ${RULE_KEYS}.`
          : "must be an object.",
    },
  ),
  { error: "The CORS configuration must be a JSON array of rules." },
)

export type CorsParse =
  | { ok: true; rules: CORSRule[] }
  | { ok: false; message: string }

// A message for the first problem, naming the rule it is in.
function problem(issue: z.core.$ZodIssue): string {
  const [index, key] = issue.path

  if (index === undefined) {
    return issue.message
  }

  const rule = `Rule ${Number(index) + 1}`

  return key === undefined
    ? `${rule} ${issue.message}`
    : `${rule}: ${issue.message}`
}

export function parseCorsRules(text: string): CorsParse {
  let document: unknown

  try {
    document = JSON.parse(text)
  } catch {
    return { ok: false, message: "The CORS configuration must be valid JSON." }
  }

  const parsed = corsDocument.safeParse(document)

  if (!parsed.success) {
    const [first] = parsed.error.issues

    return {
      ok: false,
      message: first ? problem(first) : "The CORS configuration is not valid.",
    }
  }

  return {
    ok: true,
    rules: parsed.data.map((rule) => ({
      ...rule,
      AllowedMethods: rule.AllowedMethods,
      AllowedOrigins: rule.AllowedOrigins,
    })),
  }
}

// The rules as the S3 console shows them, without the keys a rule lacks.
export function corsRulesJson(rules: readonly CORSRule[]): string {
  const shown = rules.map((rule) => {
    const entry = new Map<string, string[] | number | string>()

    for (const key of LIST_KEYS) {
      const value = rule[key]

      if (value) {
        entry.set(key, value)
      }
    }

    if (rule.MaxAgeSeconds !== undefined) {
      entry.set("MaxAgeSeconds", rule.MaxAgeSeconds)
    }

    if (rule.ID !== undefined) {
      entry.set("ID", rule.ID)
    }

    return Object.fromEntries(entry)
  })

  return JSON.stringify(shown, null, 2)
}
