import type { ServiceConfiguration } from "@aws-sdk/client-ec2"
import { useState } from "react"

import {
  CliCommandPanel,
  type CliCommand,
  commandFlag,
  optionalFlag,
} from "@/components/cli-command-panel"
import { FormActions } from "@/components/form-actions"
import { FormLock } from "@/components/form-lock"
import { FormPanel } from "@/components/form-panel"
import { Field, FieldDescription } from "@/components/ui/field"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { useModifyVpcEndpointServiceConfiguration } from "@/mutations/ec2"

function buildCommands(serviceId: string, required: boolean): CliCommand[] {
  return [
    {
      label: "Modify endpoint service",
      parts: [
        {
          type: "bin",
          value:
            "AWS_PROFILE=spinifex aws ec2 modify-vpc-endpoint-service-configuration",
        },
        ...commandFlag("\\\n  --service-id", serviceId),
        ...optionalFlag(
          required
            ? "\\\n  --acceptance-required"
            : "\\\n  --no-acceptance-required",
          true,
        ),
      ],
    },
  ]
}

// Turns manual acceptance of new endpoint connections on or off. Connections
// that already exist keep their state.
export function ModifyAcceptanceForm({
  service,
  onClose,
}: {
  service: ServiceConfiguration
  onClose: () => void
}) {
  const id = service.ServiceId ?? ""
  // oxlint-disable-next-line react/hook-use-state -- the opening value never changes
  const [opening] = useState(() => service.AcceptanceRequired === true)
  const [required, setRequired] = useState(opening)
  const modify = useModifyVpcEndpointServiceConfiguration()

  async function onSubmit() {
    try {
      await modify.mutateAsync({ serviceId: id, acceptanceRequired: required })
    } catch {
      // Shown beside the submit button through the mutation's error.
      return
    }

    onClose()
  }

  return (
    <FormPanel
      onClose={onClose}
      subtitle={id}
      title="Modify acceptance setting"
    >
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void onSubmit()
        }}
      >
        <FormLock className="space-y-6" locked={modify.isPending}>
          <Field>
            <div className="flex items-center gap-2">
              <Switch
                checked={required}
                id="acceptanceRequired"
                onCheckedChange={setRequired}
              />
              <Label htmlFor="acceptanceRequired">Acceptance required</Label>
            </div>
            <FieldDescription>
              The setting applies to new endpoint connections. Connections that
              exist keep their state.
            </FieldDescription>
          </Field>
          <CliCommandPanel commands={buildCommands(id, required)} />
          <FormActions
            error={modify.error}
            errorMsg="Failed to change the acceptance setting"
            isPending={modify.isPending}
            isSubmitting={false}
            onCancel={onClose}
            pendingLabel="Saving…"
            submitDisabled={required === opening}
            submitLabel="Save"
          />
        </FormLock>
      </form>
    </FormPanel>
  )
}
