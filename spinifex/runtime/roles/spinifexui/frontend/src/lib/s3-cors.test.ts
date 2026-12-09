import { describe, expect, it } from "vitest"

import { corsRulesJson, parseCorsRules } from "./s3-cors"

// The two JSON examples in the S3 user guide's "Elements of a CORS
// configuration".
const AWS_THREE_RULES = `[
  {"AllowedHeaders": ["*"], "AllowedMethods": ["PUT", "POST", "DELETE"],
   "AllowedOrigins": ["http://www.example1.com"], "ExposeHeaders": []},
  {"AllowedHeaders": ["*"], "AllowedMethods": ["PUT", "POST", "DELETE"],
   "AllowedOrigins": ["http://www.example2.com"], "ExposeHeaders": []},
  {"AllowedHeaders": [], "AllowedMethods": ["GET"],
   "AllowedOrigins": ["*"], "ExposeHeaders": []}
]`

const AWS_MAX_AGE = `[
  {"AllowedHeaders": ["*"], "AllowedMethods": ["PUT", "POST", "DELETE"],
   "AllowedOrigins": ["http://www.example.com"],
   "ExposeHeaders": ["x-amz-server-side-encryption", "x-amz-request-id", "x-amz-id-2"],
   "MaxAgeSeconds": 3000}
]`

function refusal(text: string): string {
  const parsed = parseCorsRules(text)

  if (parsed.ok) {
    throw new Error(`expected a refusal for ${text}`)
  }

  return parsed.message
}

describe("parseCorsRules", () => {
  it("accepts the AWS examples", () => {
    const three = parseCorsRules(AWS_THREE_RULES)
    const maxAge = parseCorsRules(AWS_MAX_AGE)

    expect(three.ok && three.rules).toHaveLength(3)
    expect(maxAge.ok && maxAge.rules[0]?.MaxAgeSeconds).toBe(3000)
  })

  it.each([
    ["text that is not JSON", "[{", /valid JSON/u],
    ["an object at the top level", '{"CORSRules": []}', /JSON array/u],
    ["an item that is not an object", '[["GET"]]', /Rule 1 must be an object/u],
    [
      "an unknown key",
      '[{"AllowedOrigin": ["*"], "AllowedMethods": ["GET"]}]',
      /unknown key "AllowedOrigin"/u,
    ],
    [
      "a string where a list goes",
      '[{"AllowedOrigins": "*", "AllowedMethods": ["GET"]}]',
      /AllowedOrigins must be a list of strings/u,
    ],
    [
      "a MaxAgeSeconds that is a string",
      '[{"AllowedOrigins": ["*"], "AllowedMethods": ["GET"], "MaxAgeSeconds": "3000"}]',
      /MaxAgeSeconds must be a whole number/u,
    ],
    [
      "a MaxAgeSeconds with a fraction",
      '[{"AllowedOrigins": ["*"], "AllowedMethods": ["GET"], "MaxAgeSeconds": 1.5}]',
      /MaxAgeSeconds must be a whole number/u,
    ],
    [
      "a MaxAgeSeconds that JSON.parse rounds",
      '[{"AllowedOrigins": ["*"], "AllowedMethods": ["GET"], "MaxAgeSeconds": 9007199254740993}]',
      /MaxAgeSeconds must be a whole number/u,
    ],
    [
      "an ID that is not a string",
      '[{"ID": 7, "AllowedOrigins": ["*"], "AllowedMethods": ["GET"]}]',
      /ID must be a string/u,
    ],
  ])("refuses %s", (_, text, message) => {
    expect(refusal(text)).toMatch(message)
  })

  it("names the rule that is wrong", () => {
    expect(
      refusal('[{"AllowedOrigins": ["*"], "AllowedMethods": ["GET"]}, 1]'),
    ).toMatch(/^Rule 2 /u)
  })

  it("leaves an empty list and a rule with no method to the server", () => {
    expect(parseCorsRules("[]")).toStrictEqual({ ok: true, rules: [] })
    expect(parseCorsRules('[{"AllowedOrigins": ["*"]}]')).toStrictEqual({
      ok: true,
      rules: [{ AllowedMethods: undefined, AllowedOrigins: ["*"] }],
    })
  })
})

describe("corsRulesJson", () => {
  it("puts the keys in the console's order and leaves out absent ones", () => {
    const json = corsRulesJson([
      {
        ID: "web",
        MaxAgeSeconds: 600,
        AllowedOrigins: ["https://app.example.com"],
        AllowedMethods: ["GET"],
      },
    ])

    expect(json.match(/"\w+":/gu)).toStrictEqual([
      '"AllowedMethods":',
      '"AllowedOrigins":',
      '"MaxAgeSeconds":',
      '"ID":',
    ])
  })

  it("gives text that parses back to the same rules", () => {
    const parsed = parseCorsRules(AWS_MAX_AGE)

    if (!parsed.ok) {
      throw new Error(parsed.message)
    }

    expect(parseCorsRules(corsRulesJson(parsed.rules))).toStrictEqual(parsed)
  })
})
