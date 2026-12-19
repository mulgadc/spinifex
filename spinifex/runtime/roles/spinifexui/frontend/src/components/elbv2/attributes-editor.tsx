import { useState } from "react"

import { EditorShell } from "@/components/editor-shell"
import { Field, FieldError, FieldTitle } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"

interface AttributeSpecBase {
  key: string
  label: string
  description?: string
  // Keys that must always hold the same value as this one; a change sends all.
  alsoSets?: readonly string[]
}

export type AttributeSpec =
  | (AttributeSpecBase & {
      type: "bool"
      // Shown but not editable, for a value the server refuses to change.
      readOnly?: boolean
    })
  | (AttributeSpecBase & {
      type: "int"
      min?: number
      max?: number
    })
  | (AttributeSpecBase & {
      type: "text"
      placeholder?: string
    })
  | (AttributeSpecBase & {
      type: "select"
      options: readonly string[]
    })

export interface AttributesEditorAttribute {
  Key?: string
  Value?: string
}

// Keyed by attribute key, which the caller's specs name rather than this type.
type AttributeValues = Record<string, string>

interface AttributesEditorProps {
  specs: AttributeSpec[]
  attributes: AttributesEditorAttribute[]
  onSubmit: (changed: { key: string; value: string }[]) => void
  isPending: boolean
  error?: Error | null
  isSuccess?: boolean
}

// The editor is driven by its specs, so the initial values carry one entry per
// spec key, defaulting to empty for an attribute the load balancer has not set.
function buildInitial(
  specs: AttributeSpec[],
  attributes: AttributesEditorAttribute[],
): AttributeValues {
  const byKey = new Map<string, string>()

  for (const attr of attributes) {
    if (attr.Key !== undefined) {
      byKey.set(attr.Key, attr.Value ?? "")
    }
  }

  return Object.fromEntries(
    specs.map((spec) => [spec.key, byKey.get(spec.key) ?? ""]),
  )
}

function validate(spec: AttributeSpec, value: string): string | undefined {
  if (spec.type === "int") {
    if (value.trim() === "") {
      return "Value is required"
    }

    if (!/^-?\d+$/u.test(value)) {
      return "Must be a whole number"
    }

    const n = Number(value)

    if (spec.min !== undefined && n < spec.min) {
      return `Must be at least ${spec.min}`
    }

    if (spec.max !== undefined && n > spec.max) {
      return `Must be at most ${spec.max}`
    }
  }

  return undefined
}

export function AttributesEditor({
  specs,
  attributes,
  onSubmit,
  isPending,
  error,
  isSuccess,
}: AttributesEditorProps) {
  const initial = buildInitial(specs, attributes)
  const [values, setValues] = useState(initial)

  const setValue = (key: string, value: string) => {
    setValues((prev) => ({ ...prev, [key]: value }))
  }

  const errors: Record<string, string | undefined> = {}

  for (const spec of specs) {
    errors[spec.key] = validate(spec, values[spec.key] ?? "")
  }

  const hasError = Object.values(errors).some(Boolean)

  const changedSpecs = specs.filter(
    (s) => (values[s.key] ?? "") !== (initial[s.key] ?? ""),
  )
  const changed = changedSpecs.flatMap((s) => {
    const value = values[s.key] ?? ""

    return [s.key, ...(s.alsoSets ?? [])].map((key) => ({ key, value }))
  })

  const handleReset = () => {
    setValues(initial)
  }

  return (
    <EditorShell
      dirty={changedSpecs.length > 0}
      dirtyLabel={`${changedSpecs.length} change${changedSpecs.length === 1 ? "" : "s"} pending`}
      error={error}
      errorMsg="Failed to save attributes"
      invalid={hasError}
      isPending={isPending}
      isSuccess={isSuccess}
      onReset={handleReset}
      onSave={() => {
        onSubmit(changed)
      }}
      successMsg="Attributes saved."
    >
      <div className="flex flex-col gap-4 p-4">
        {specs.map((spec) => {
          const id = `attr-${spec.key}`
          const value = values[spec.key] ?? ""
          const fieldError = errors[spec.key]

          if (spec.type === "bool") {
            return (
              <Field key={spec.key}>
                <div className="flex items-center justify-between gap-4">
                  <FieldTitle>
                    <label htmlFor={id}>{spec.label}</label>
                  </FieldTitle>
                  <Switch
                    aria-label={spec.label}
                    checked={value === "true"}
                    disabled={spec.readOnly}
                    id={id}
                    onCheckedChange={(checked) => {
                      setValue(spec.key, checked ? "true" : "false")
                    }}
                  />
                </div>
                {spec.description && (
                  <p className="text-xs text-muted-foreground">
                    {spec.description}
                  </p>
                )}
              </Field>
            )
          }

          return (
            <Field key={spec.key}>
              <FieldTitle>
                <label htmlFor={id}>{spec.label}</label>
              </FieldTitle>
              {spec.type === "int" && (
                <Input
                  aria-invalid={!!fieldError}
                  id={id}
                  inputMode="numeric"
                  onChange={(e) => {
                    setValue(spec.key, e.target.value)
                  }}
                  value={value}
                />
              )}
              {spec.type === "text" && (
                <Input
                  id={id}
                  onChange={(e) => {
                    setValue(spec.key, e.target.value)
                  }}
                  placeholder={spec.placeholder}
                  value={value}
                />
              )}
              {spec.type === "select" && (
                <Select
                  onValueChange={(v) => {
                    setValue(spec.key, v ?? "")
                  }}
                  value={value}
                >
                  <SelectTrigger className="w-full" id={id}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {spec.options.map((opt) => (
                      <SelectItem key={opt} value={opt}>
                        {opt}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
              {spec.description && (
                <p className="text-xs text-muted-foreground">
                  {spec.description}
                </p>
              )}
              <FieldError
                errors={[fieldError ? { message: fieldError } : undefined]}
              />
            </Field>
          )
        })}
      </div>
    </EditorShell>
  )
}

// Spec: DefaultLoadBalancerAttributes ALB subset. Keys must match
// domains/elbv2/types.go:DefaultLoadBalancerAttributes or handler returns
// ValidationError.
export const albAttributeSpecs: AttributeSpec[] = [
  {
    key: "deletion_protection.enabled",
    label: "Deletion protection",
    type: "bool",
  },
  {
    key: "load_balancing.cross_zone.enabled",
    label: "Cross-zone load balancing",
    type: "bool",
  },
  {
    key: "idle_timeout.timeout_seconds",
    label: "Idle timeout (s)",
    type: "int",
    min: 1,
    max: 4000,
  },
  {
    key: "client_keep_alive.seconds",
    label: "Client keep-alive (s)",
    type: "int",
    min: 60,
    max: 604_800,
  },
  { key: "routing.http2.enabled", label: "HTTP/2", type: "bool" },
  {
    key: "routing.http.drop_invalid_header_fields.enabled",
    label: "Drop invalid header fields",
    type: "bool",
  },
  {
    key: "routing.http.preserve_host_header.enabled",
    label: "Preserve host header",
    type: "bool",
  },
  {
    key: "routing.http.xff_client_port.enabled",
    label: "XFF client port",
    type: "bool",
  },
  {
    key: "routing.http.xff_header_processing.mode",
    label: "XFF header processing",
    type: "select",
    options: ["append", "preserve", "remove"] as const,
  },
  {
    key: "routing.http.desync_mitigation_mode",
    label: "Desync mitigation mode",
    type: "select",
    options: ["defensive", "strictest", "monitor"] as const,
  },
  {
    key: "routing.http.x_amzn_tls_version_and_cipher_suite.enabled",
    label: "Add TLS version & cipher headers",
    type: "bool",
  },
  { key: "waf.fail_open.enabled", label: "WAF fail open", type: "bool" },
  {
    key: "zonal_shift.config.enabled",
    label: "Zonal shift",
    type: "bool",
  },
  {
    key: "access_logs.s3.enabled",
    label: "Access logs: enabled",
    type: "bool",
  },
  {
    key: "access_logs.s3.bucket",
    label: "Access logs: S3 bucket",
    type: "text",
  },
  {
    key: "access_logs.s3.prefix",
    label: "Access logs: S3 prefix",
    type: "text",
  },
  {
    key: "connection_logs.s3.enabled",
    label: "Connection logs: enabled",
    type: "bool",
  },
  {
    key: "connection_logs.s3.bucket",
    label: "Connection logs: S3 bucket",
    type: "text",
  },
  {
    key: "connection_logs.s3.prefix",
    label: "Connection logs: S3 prefix",
    type: "text",
  },
  {
    key: "health_check_logs.s3.enabled",
    label: "Health check logs: enabled",
    type: "bool",
  },
  {
    key: "health_check_logs.s3.bucket",
    label: "Health check logs: S3 bucket",
    type: "text",
  },
  {
    key: "health_check_logs.s3.prefix",
    label: "Health check logs: S3 prefix",
    type: "text",
  },
]

// A Gateway Load Balancer reports only these two keys.
export const gatewayAttributeSpecs: AttributeSpec[] = [
  {
    key: "deletion_protection.enabled",
    label: "Deletion protection",
    type: "bool",
  },
  {
    key: "load_balancing.cross_zone.enabled",
    label: "Cross-zone load balancing",
    type: "bool",
  },
]

// A GENEVE target group's keys. The two failover keys must be equal, so one
// control sets both; the server refuses to turn on a TCP reset.
export const geneveTargetGroupAttributeSpecs: AttributeSpec[] = [
  {
    key: "deregistration_delay.timeout_seconds",
    label: "Deregistration delay (s)",
    type: "int",
    min: 0,
    max: 3600,
  },
  { key: "stickiness.enabled", label: "Stickiness", type: "bool" },
  {
    key: "stickiness.type",
    label: "Stickiness type",
    description:
      "source_ip_dest_ip_proto keeps a flow on one target by its 3-tuple, source_ip_dest_ip by its 2-tuple.",
    type: "select",
    options: ["source_ip_dest_ip_proto", "source_ip_dest_ip"] as const,
  },
  {
    key: "target_failover.on_unhealthy",
    alsoSets: ["target_failover.on_deregistration"],
    label: "Target failover",
    description:
      "For a target that is unhealthy or deregistered: no_rebalance keeps its existing flows on it, rebalance moves them.",
    type: "select",
    options: ["no_rebalance", "rebalance"] as const,
  },
  {
    key: "send_tcp_reset.on_unhealthy.enabled",
    label: "TCP reset on unhealthy target",
    description: "This release cannot send a TCP reset.",
    type: "bool",
    readOnly: true,
  },
  {
    key: "send_tcp_reset.on_deregistration.enabled",
    label: "TCP reset on deregistration",
    description: "This release cannot send a TCP reset.",
    type: "bool",
    readOnly: true,
  },
]

// Spec: DefaultTargetGroupAttributes. Keys must match
// domains/elbv2/types.go:DefaultTargetGroupAttributes.
export const targetGroupAttributeSpecs: AttributeSpec[] = [
  {
    key: "deregistration_delay.timeout_seconds",
    label: "Deregistration delay (s)",
    type: "int",
    min: 0,
    max: 3600,
  },
  { key: "stickiness.enabled", label: "Stickiness", type: "bool" },
  {
    key: "stickiness.type",
    label: "Stickiness type",
    type: "select",
    options: ["lb_cookie", "source_ip"] as const,
  },
  {
    key: "stickiness.lb_cookie.duration_seconds",
    label: "Stickiness lb_cookie duration (s)",
    type: "int",
    min: 1,
    max: 604_800,
  },
  {
    key: "load_balancing.cross_zone.enabled",
    label: "Cross-zone load balancing",
    type: "select",
    options: ["true", "false", "use_load_balancer_configuration"] as const,
  },
  {
    key: "load_balancing.algorithm.type",
    label: "Load balancing algorithm",
    type: "select",
    options: ["round_robin", "least_outstanding_requests"] as const,
  },
  {
    key: "slow_start.duration_seconds",
    label: "Slow start duration (s)",
    type: "int",
    min: 0,
    max: 900,
  },
]
