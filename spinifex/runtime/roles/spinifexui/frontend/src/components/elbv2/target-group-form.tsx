import type { Vpc } from "@aws-sdk/client-ec2"
import { useState } from "react"
import type { UseFormReturn } from "react-hook-form"
import { Controller, useFormState, useWatch } from "react-hook-form"

import { TagsFieldArray } from "@/components/tags-field-array"
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@/components/ui/collapsible"
import { Field, FieldError, FieldTitle } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { getNameTag } from "@/lib/utils"
import {
  type CreateTargetGroupFormData,
  HEALTH_CHECK_PROTOCOLS,
  isHttpHealthCheck,
  TARGET_GROUP_PROTOCOLS,
  targetGroupProtocolFields,
} from "@/types/elbv2"

interface TargetGroupFormProps {
  form: UseFormReturn<CreateTargetGroupFormData>
  vpcs: Vpc[]
  allowedProtocols?: readonly string[]
}

// A GENEVE group takes only port 6081, so its port cannot be edited.
function PortField({
  form,
  geneve,
}: {
  form: UseFormReturn<CreateTargetGroupFormData>
  geneve: boolean
}) {
  const { errors } = useFormState({ control: form.control })

  return (
    <Field>
      <FieldTitle>
        <label htmlFor="tg-port">Port</label>
      </FieldTitle>
      <Input
        aria-invalid={!!errors.port}
        id="tg-port"
        inputMode="numeric"
        placeholder="80"
        readOnly={geneve}
        type="number"
        {...form.register("port", { valueAsNumber: true })}
      />
      <FieldError errors={[errors.port]} />
      {geneve && (
        <p className="text-xs text-muted-foreground">
          A GENEVE target group uses port 6081.
        </p>
      )}
    </Field>
  )
}

// A GENEVE group can probe with TCP, HTTP or HTTPS; the other protocols take
// the probe that their layer implies.
function HealthCheckProtocolField({
  form,
}: {
  form: UseFormReturn<CreateTargetGroupFormData>
}) {
  return (
    <Field>
      <FieldTitle>
        <label htmlFor="hc-protocol">Health check protocol</label>
      </FieldTitle>
      <Controller
        control={form.control}
        name="healthCheck.protocol"
        render={({ field }) => (
          <Select onValueChange={field.onChange} value={field.value}>
            <SelectTrigger className="w-full" id="hc-protocol">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {HEALTH_CHECK_PROTOCOLS.map((p) => (
                <SelectItem key={p} value={p}>
                  {p}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      />
    </Field>
  )
}

export function TargetGroupForm({
  form,
  vpcs,
  allowedProtocols = TARGET_GROUP_PROTOCOLS,
}: TargetGroupFormProps) {
  const { control, register, setValue, getValues } = form
  // Read through the hook: the compiler memoises this component on `form`,
  // whose identity never changes, so `form.formState` would never re-render it.
  const { errors } = useFormState({ control })
  const [healthCheckOpen, setHealthCheckOpen] = useState(false)

  const protocol = useWatch({ control, name: "protocol" })
  const healthCheckProtocol = useWatch({
    control,
    name: "healthCheck.protocol",
  })
  const geneve = protocol === "GENEVE"
  // Path and matcher apply only to an HTTP or HTTPS health check.
  const httpHealthCheck = isHttpHealthCheck(healthCheckProtocol)

  const handleProtocolChange = (
    next: CreateTargetGroupFormData["protocol"] | null,
  ) => {
    if (!next) {
      return
    }

    const fields = targetGroupProtocolFields(next, getValues())
    setValue("protocol", next)
    setValue("port", fields.port)
    setValue("healthCheck", fields.healthCheck)
  }

  return (
    <>
      <Field>
        <FieldTitle>
          <label htmlFor="tg-name">Name</label>
        </FieldTitle>
        <Input
          aria-invalid={!!errors.name}
          id="tg-name"
          placeholder="my-target-group"
          {...register("name")}
        />
        <FieldError errors={[errors.name]} />
      </Field>

      <Field>
        <FieldTitle>
          <label htmlFor="tg-protocol">Protocol</label>
        </FieldTitle>
        <Controller
          control={control}
          name="protocol"
          render={({ field }) => (
            <Select onValueChange={handleProtocolChange} value={field.value}>
              <SelectTrigger className="w-full" id="tg-protocol">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {allowedProtocols.map((p) => (
                  <SelectItem key={p} value={p}>
                    {p}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        />
      </Field>

      <PortField form={form} geneve={geneve} />

      <Field>
        <FieldTitle>
          <label htmlFor="tg-vpc">VPC</label>
        </FieldTitle>
        <Controller
          control={control}
          name="vpcId"
          render={({ field }) => (
            <Select onValueChange={field.onChange} value={field.value ?? ""}>
              <SelectTrigger
                aria-invalid={!!errors.vpcId}
                className="w-full"
                id="tg-vpc"
              >
                <SelectValue placeholder="Select VPC" />
              </SelectTrigger>
              <SelectContent>
                {vpcs.map((vpc) => {
                  const name = getNameTag(vpc.Tags)

                  return (
                    <SelectItem key={vpc.VpcId} value={vpc.VpcId ?? ""}>
                      {name
                        ? `${vpc.VpcId} (${name})`
                        : `${vpc.VpcId} (${vpc.CidrBlock})`}
                    </SelectItem>
                  )
                })}
              </SelectContent>
            </Select>
          )}
        />
        <FieldError errors={[errors.vpcId]} />
      </Field>

      {/* Held open by an error inside, or Create appears to do nothing. */}
      <Collapsible
        onOpenChange={setHealthCheckOpen}
        open={healthCheckOpen || errors.healthCheck !== undefined}
      >
        <CollapsibleTrigger
          variant="subtle"
          render={<button aria-label="Health check settings" type="button" />}
        >
          Health check settings
        </CollapsibleTrigger>
        <CollapsibleContent className="mt-3" variant="indented">
          {geneve && <HealthCheckProtocolField form={form} />}

          {httpHealthCheck && (
            <Field>
              <FieldTitle>
                <label htmlFor="hc-path">Path</label>
              </FieldTitle>
              <Input
                aria-invalid={!!errors.healthCheck?.path}
                id="hc-path"
                placeholder="/"
                {...register("healthCheck.path")}
              />
              <FieldError errors={[errors.healthCheck?.path]} />
            </Field>
          )}

          <Field>
            <FieldTitle>
              <label htmlFor="hc-port">Port</label>
            </FieldTitle>
            <Input
              aria-invalid={!!errors.healthCheck?.port}
              id="hc-port"
              placeholder="traffic-port or numeric"
              {...register("healthCheck.port")}
            />
            <FieldError errors={[errors.healthCheck?.port]} />
          </Field>

          <Field>
            <FieldTitle>
              <label htmlFor="hc-interval">Interval (seconds)</label>
            </FieldTitle>
            <Input
              aria-invalid={!!errors.healthCheck?.intervalSeconds}
              id="hc-interval"
              inputMode="numeric"
              type="number"
              {...register("healthCheck.intervalSeconds", {
                valueAsNumber: true,
              })}
            />
            <FieldError errors={[errors.healthCheck?.intervalSeconds]} />
          </Field>

          <Field>
            <FieldTitle>
              <label htmlFor="hc-timeout">Timeout (seconds)</label>
            </FieldTitle>
            <Input
              aria-invalid={!!errors.healthCheck?.timeoutSeconds}
              id="hc-timeout"
              inputMode="numeric"
              type="number"
              {...register("healthCheck.timeoutSeconds", {
                valueAsNumber: true,
              })}
            />
            <FieldError errors={[errors.healthCheck?.timeoutSeconds]} />
          </Field>

          <Field>
            <FieldTitle>
              <label htmlFor="hc-healthy">Healthy threshold</label>
            </FieldTitle>
            <Input
              aria-invalid={!!errors.healthCheck?.healthyThresholdCount}
              id="hc-healthy"
              inputMode="numeric"
              type="number"
              {...register("healthCheck.healthyThresholdCount", {
                valueAsNumber: true,
              })}
            />
            <FieldError errors={[errors.healthCheck?.healthyThresholdCount]} />
          </Field>

          <Field>
            <FieldTitle>
              <label htmlFor="hc-unhealthy">Unhealthy threshold</label>
            </FieldTitle>
            <Input
              aria-invalid={!!errors.healthCheck?.unhealthyThresholdCount}
              id="hc-unhealthy"
              inputMode="numeric"
              type="number"
              {...register("healthCheck.unhealthyThresholdCount", {
                valueAsNumber: true,
              })}
            />
            <FieldError
              errors={[errors.healthCheck?.unhealthyThresholdCount]}
            />
          </Field>

          {httpHealthCheck && (
            <Field>
              <FieldTitle>
                <label htmlFor="hc-matcher">Matcher (HTTP codes)</label>
              </FieldTitle>
              <Input
                aria-invalid={!!errors.healthCheck?.matcher}
                id="hc-matcher"
                placeholder="200 or 200-299 or 200,201"
                {...register("healthCheck.matcher")}
              />
              <FieldError errors={[errors.healthCheck?.matcher]} />
            </Field>
          )}
        </CollapsibleContent>
      </Collapsible>

      <TagsFieldArray control={control} name="tags" />
    </>
  )
}
