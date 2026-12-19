import { z } from "zod"

import { tagSchema } from "@/types/tags"

const LB_TG_NAME_REGEX = /^(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])$/

const lbNameField = z
  .string()
  .min(1, "Name is required")
  .max(32, "Name must be 32 characters or less")
  .regex(
    LB_TG_NAME_REGEX,
    "Name may contain only letters, digits, and hyphens; must start and end with alphanumeric",
  )
  .refine(
    (value) => !value.startsWith("internal-"),
    "Name cannot start with 'internal-'",
  )

const tgNameField = z
  .string()
  .min(1, "Name is required")
  .max(32, "Name must be 32 characters or less")
  .regex(
    LB_TG_NAME_REGEX,
    "Name may contain only letters, digits, and hyphens; must start and end with alphanumeric",
  )

const portField = z
  .number()
  .int("Port must be a whole number")
  .min(1, "Port must be at least 1")
  .max(65_535, "Port must be at most 65535")

export const HEALTH_CHECK_PROTOCOLS = ["HTTP", "HTTPS", "TCP"] as const

export type HealthCheckProtocol = (typeof HEALTH_CHECK_PROTOCOLS)[number]

export const healthCheckSchema = z.object({
  protocol: z.enum(HEALTH_CHECK_PROTOCOLS),
  path: z.string().min(1, "Path is required").max(1024),
  port: z.string().min(1),
  intervalSeconds: z.number().int().min(5).max(300),
  timeoutSeconds: z.number().int().min(2).max(120),
  healthyThresholdCount: z.number().int().min(2).max(10),
  unhealthyThresholdCount: z.number().int().min(2).max(10),
  matcher: z
    .string()
    .regex(
      /^\d{3}(?:[-,]\d{3})*$/,
      "Matcher must be HTTP codes like 200 or 200-299 or 200,201",
    ),
})

// A GENEVE target group takes only this port, for the group and each target.
export const GENEVE_PORT = 6081

export const TARGET_GROUP_PROTOCOLS = [
  "HTTP",
  "HTTPS",
  "TCP",
  "UDP",
  "TLS",
  "TCP_UDP",
  "GENEVE",
] as const

export const createTargetGroupSchema = z
  .object({
    name: tgNameField,
    protocol: z.enum(TARGET_GROUP_PROTOCOLS),
    port: portField,
    vpcId: z.string().min(1, "VPC is required"),
    healthCheck: healthCheckSchema,
    tags: z.array(tagSchema),
  })
  .superRefine((data, ctx) => {
    if (data.protocol === "GENEVE" && data.port !== GENEVE_PORT) {
      ctx.addIssue({
        code: "custom",
        path: ["port"],
        message: "Port must be 6081 for GENEVE target groups.",
      })
    }
  })

export type CreateTargetGroupFormData = z.infer<typeof createTargetGroupSchema>

export type TargetGroupProtocol = CreateTargetGroupFormData["protocol"]

type TargetGroupProtocolFields = Pick<
  CreateTargetGroupFormData,
  "port" | "healthCheck"
>

// The health check a new target group starts with.
export const DEFAULT_HEALTH_CHECK: CreateTargetGroupFormData["healthCheck"] = {
  protocol: "HTTP",
  path: "/",
  port: "traffic-port",
  intervalSeconds: 30,
  timeoutSeconds: 5,
  healthyThresholdCount: 5,
  unhealthyThresholdCount: 2,
  matcher: "200",
}

// AWS passes codes 200-399 for an HTTP check of a layer 4 or GENEVE group.
const LAYER4_MATCHER = "200-399"

// AWS probes a GENEVE group's targets with TCP on port 80 every 10 seconds.
export const GENEVE_HEALTH_CHECK: CreateTargetGroupFormData["healthCheck"] = {
  ...DEFAULT_HEALTH_CHECK,
  protocol: "TCP",
  port: "80",
  intervalSeconds: 10,
  matcher: LAYER4_MATCHER,
}

export function isHttpHealthCheck(protocol: string | undefined): boolean {
  return protocol === "HTTP" || protocol === "HTTPS"
}

// The port and health check that a protocol change implies. GENEVE fixes the
// port at 6081 and has its own health-check defaults; the others keep the port
// and probe with HTTP for a layer 7 group and with TCP for a layer 4 one.
export function targetGroupProtocolFields(
  next: TargetGroupProtocol,
  current: Pick<CreateTargetGroupFormData, "protocol" | "port" | "healthCheck">,
): TargetGroupProtocolFields {
  if (next === "GENEVE") {
    return { port: GENEVE_PORT, healthCheck: { ...GENEVE_HEALTH_CHECK } }
  }

  const layer7 = isHttpHealthCheck(next)
  const healthCheck =
    current.protocol === "GENEVE"
      ? { ...DEFAULT_HEALTH_CHECK }
      : { ...current.healthCheck }
  // Leaving GENEVE starts from the layer 7 default above.
  const fromLayer7 =
    current.protocol === "GENEVE" || isHttpHealthCheck(current.protocol)
  let { matcher } = healthCheck
  if (layer7 !== fromLayer7) {
    matcher = layer7 ? DEFAULT_HEALTH_CHECK.matcher : LAYER4_MATCHER
  }

  return {
    port: current.protocol === "GENEVE" ? 80 : current.port,
    healthCheck: { ...healthCheck, protocol: layer7 ? "HTTP" : "TCP", matcher },
  }
}

// Default SSL policy applied when an HTTPS listener leaves the policy unset;
// mirrors the server's DefaultSslPolicy constant.
export const DEFAULT_SSL_POLICY = "ELBSecurityPolicy-2016-08"

// Load balancer types and the listener protocols each supports, mirroring the
// server's validation: ALBs speak HTTP/HTTPS, NLBs speak TCP/UDP/TLS/TCP_UDP,
// and a gateway listener has no protocol and no port.
export const LB_TYPES = ["application", "network", "gateway"] as const

export type LbType = (typeof LB_TYPES)[number]

export function lbTypeOf(type: string | undefined): LbType {
  return LB_TYPES.find((t) => t === type) ?? "application"
}

export const ALB_PROTOCOLS = ["HTTP", "HTTPS"] as const
export const NLB_PROTOCOLS = ["TCP", "UDP", "TLS", "TCP_UDP"] as const
const GATEWAY_PROTOCOLS = [] as const

export const ALL_LISTENER_PROTOCOLS = [
  ...ALB_PROTOCOLS,
  ...NLB_PROTOCOLS,
] as const

export type ListenerProtocolValue = (typeof ALL_LISTENER_PROTOCOLS)[number]

export function protocolsForType(
  type: LbType,
): readonly ListenerProtocolValue[] {
  if (type === "gateway") {
    return GATEWAY_PROTOCOLS
  }

  return type === "network" ? NLB_PROTOCOLS : ALB_PROTOCOLS
}

// A gateway forwards only to GENEVE groups, and the other types never do.
export function targetGroupFitsType(
  type: LbType,
  protocol: string | undefined,
): boolean {
  return (protocol === "GENEVE") === (type === "gateway")
}

export function defaultProtocolForType(type: LbType): ListenerProtocolValue {
  return type === "network" ? "TCP" : "HTTP"
}

// Secure protocols require a certificate; only HTTPS additionally takes an SSL
// policy (NLB TLS policies are not modelled server-side — ssl_policies.go).
export function isSecureProtocol(protocol: string): boolean {
  return protocol === "HTTPS" || protocol === "TLS"
}

export const createListenerSchema = z
  .object({
    protocol: z.enum(ALL_LISTENER_PROTOCOLS),
    port: portField,
    defaultTargetGroupArn: z.string().min(1, "Target group is required"),
    certificateArn: z.string().optional(),
    sslPolicy: z.string().optional(),
  })
  .superRefine((data, ctx) => {
    if (isSecureProtocol(data.protocol) && !data.certificateArn) {
      ctx.addIssue({
        code: "custom",
        path: ["certificateArn"],
        message: "A certificate is required for HTTPS and TLS",
      })
    }
  })

export type CreateListenerFormData = z.infer<typeof createListenerSchema>

// printable non-whitespace ASCII
const RULE_VALUE_REGEX = /^[!-~]+$/

export const RULE_CONDITION_FIELDS = [
  "path-pattern",
  "host-header",
  "http-header",
  "http-request-method",
  "source-ip",
  "query-string",
] as const

export type RuleConditionField = (typeof RULE_CONDITION_FIELDS)[number]

export const ruleConditionSchema = z
  .object({
    field: z.enum(RULE_CONDITION_FIELDS),
    httpHeaderName: z.string().max(40).optional(),
    rawValues: z
      .string()
      .min(1, "At least one value is required")
      .max(640, "Too many values"),
  })
  .superRefine((data, ctx) => {
    if (data.field === "http-header" && !data.httpHeaderName) {
      ctx.addIssue({
        code: "custom",
        path: ["httpHeaderName"],
        message: "Header name is required",
      })
    }

    const values = data.rawValues
      .split(/[\n,]/)
      .map((v) => v.trim())
      .filter((v) => v.length > 0)

    if (values.length === 0 || values.length > 5) {
      ctx.addIssue({
        code: "custom",
        path: ["rawValues"],
        message: "Enter 1 to 5 values, comma or newline separated",
      })

      return
    }

    for (const v of values) {
      if (!RULE_VALUE_REGEX.test(v)) {
        ctx.addIssue({
          code: "custom",
          path: ["rawValues"],
          message: `Value "${v}" contains whitespace or non-ASCII characters`,
        })

        return
      }
    }
  })

export type RuleConditionFormData = z.infer<typeof ruleConditionSchema>

export const createRuleSchema = z.object({
  priority: z
    .number()
    .int("Priority must be a whole number")
    .min(1, "Priority must be at least 1")
    .max(50_000, "Priority must be at most 50000"),
  conditions: z
    .array(ruleConditionSchema)
    .min(1, "At least one condition is required")
    .max(5, "Up to 5 conditions per rule"),
  forwardTargetGroupArn: z.string().min(1, "Target group is required"),
})

export type CreateRuleFormData = z.infer<typeof createRuleSchema>

// LB wizard form. The inline "new target group" option is driven by a separate
// `useForm<CreateTargetGroupFormData>` instance at the route level, so this
// schema only validates the existing-TG branch. See create-load-balancer.tsx.
export const createLoadBalancerSchema = z
  .object({
    name: lbNameField,
    type: z.enum(LB_TYPES),
    scheme: z.enum(["internet-facing", "internal"]),
    vpcId: z.string().min(1, "VPC is required"),
    subnetIds: z.array(z.string()).min(1, "At least 1 subnet is required"),
    securityGroupIds: z.array(z.string()),
    tags: z.array(tagSchema),
    listener: z
      .object({
        protocol: z.enum(ALL_LISTENER_PROTOCOLS),
        port: portField,
        targetGroupMode: z.enum(["new", "existing"]),
        existingTargetGroupArn: z.string().optional(),
        certificateArn: z.string().optional(),
        sslPolicy: z.string().optional(),
      })
      .superRefine((value, ctx) => {
        if (
          value.targetGroupMode === "existing" &&
          !value.existingTargetGroupArn
        ) {
          ctx.addIssue({
            code: "custom",
            path: ["existingTargetGroupArn"],
            message: "Target group is required",
          })
        }

        if (isSecureProtocol(value.protocol) && !value.certificateArn) {
          ctx.addIssue({
            code: "custom",
            path: ["certificateArn"],
            message: "A certificate is required for HTTPS/TLS",
          })
        }
      }),
  })
  .refine((value) => value.type !== "gateway" || value.subnetIds.length <= 1, {
    path: ["subnetIds"],
    message: "A Gateway Load Balancer takes 1 subnet",
  })

export type CreateLoadBalancerFormData = z.infer<
  typeof createLoadBalancerSchema
>
