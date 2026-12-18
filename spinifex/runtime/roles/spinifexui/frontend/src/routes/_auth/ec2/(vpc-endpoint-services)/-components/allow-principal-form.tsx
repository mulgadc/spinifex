import { zodResolver } from "@hookform/resolvers/zod"
import { useForm, useWatch } from "react-hook-form"

import {
  CliCommandPanel,
  type CliCommand,
  commandFlag,
  shellSingleQuote,
} from "@/components/cli-command-panel"
import { FormActions } from "@/components/form-actions"
import { TextField } from "@/components/form-fields"
import { FormLock } from "@/components/form-lock"
import { FormPanel } from "@/components/form-panel"
import { useModifyVpcEndpointServicePermissions } from "@/mutations/ec2"
import { type AllowPrincipalFormData, allowPrincipalSchema } from "@/types/ec2"

export function buildAllowPrincipalCommands(
  serviceId: string,
  principal: string,
): CliCommand[] {
  return [
    {
      label: "Allow principal",
      parts: [
        {
          type: "bin",
          value:
            "AWS_PROFILE=spinifex aws ec2 modify-vpc-endpoint-service-permissions",
        },
        ...commandFlag("\\\n  --service-id", serviceId),
        ...commandFlag(
          "\\\n  --add-allowed-principals",
          principal ? shellSingleQuote(principal) : "<PrincipalArn>",
        ),
      ],
    },
  ]
}

// Lets one more principal find the service and make an endpoint to it.
export function AllowPrincipalForm({
  serviceId,
  onClose,
}: {
  serviceId: string
  onClose: () => void
}) {
  const modify = useModifyVpcEndpointServicePermissions()

  const {
    control,
    handleSubmit,
    register,
    formState: { errors, isSubmitting },
  } = useForm<AllowPrincipalFormData>({
    resolver: zodResolver(allowPrincipalSchema),
    defaultValues: { principal: "" },
  })

  const principal = useWatch({ control, name: "principal" }).trim()

  const onSubmit = async (data: AllowPrincipalFormData) => {
    try {
      await modify.mutateAsync({ serviceId, add: [data.principal] })
    } catch {
      // Shown beside the submit button through the mutation's error.
      return
    }

    onClose()
  }

  return (
    <FormPanel onClose={onClose} subtitle={serviceId} title="Allow principals">
      <form onSubmit={handleSubmit(onSubmit)}>
        <FormLock className="space-y-6" locked={modify.isPending}>
          <TextField
            description="An account's root admits every principal in that account; a role or user ARN admits only that principal. * admits everyone."
            error={errors.principal}
            id="principal"
            label="Principal ARN"
            placeholder="arn:aws:iam::123456789012:root"
            {...register("principal")}
          />
          <CliCommandPanel
            commands={buildAllowPrincipalCommands(serviceId, principal)}
          />
          <FormActions
            error={modify.error}
            errorMsg="Failed to allow principal"
            isPending={modify.isPending}
            isSubmitting={isSubmitting}
            onCancel={onClose}
            pendingLabel="Saving…"
            submitLabel="Allow principal"
          />
        </FormLock>
      </form>
    </FormPanel>
  )
}
