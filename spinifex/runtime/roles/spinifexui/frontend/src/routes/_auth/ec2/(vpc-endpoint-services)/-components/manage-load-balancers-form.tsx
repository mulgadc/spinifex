import type { ServiceConfiguration } from "@aws-sdk/client-ec2"
import { useSuspenseQuery } from "@tanstack/react-query"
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
import { SwitchList } from "@/components/switch-list"
import { Field, FieldDescription, FieldTitle } from "@/components/ui/field"
import { offerableGatewayLoadBalancers } from "@/lib/vpc-endpoint-services"
import { routeTableChanges } from "@/lib/vpc-endpoints"
import { useModifyVpcEndpointServiceConfiguration } from "@/mutations/ec2"
import { elbv2LoadBalancersQueryOptions } from "@/queries/elbv2"

import { loadBalancerItems } from "./create-vpc-endpoint-service-page"

function buildCommands(
  serviceId: string,
  add: string[],
  remove: string[],
): CliCommand[] {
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
          "\\\n  --add-gateway-load-balancer-arns",
          add.join(" "),
        ),
        ...optionalFlag(
          "\\\n  --remove-gateway-load-balancer-arns",
          remove.join(" "),
        ),
      ],
    },
  ]
}

// Chooses the Gateway Load Balancers a service offers, sent as one modify that
// adds and removes only the difference.
export function ManageLoadBalancersForm({
  service,
  onClose,
}: {
  service: ServiceConfiguration
  onClose: () => void
}) {
  const id = service.ServiceId ?? ""
  const { data } = useSuspenseQuery(elbv2LoadBalancersQueryOptions)
  // The set the form opened on, so a refresh cannot turn into a removal.
  // oxlint-disable-next-line react/hook-use-state -- the opening set never changes
  const [opening] = useState(() => service.GatewayLoadBalancerArns ?? [])
  const [selected, setSelected] = useState<string[]>(opening)
  const modify = useModifyVpcEndpointServiceConfiguration()
  const { add, remove } = routeTableChanges(opening, selected)

  // The service's own load balancers stay listed even when no longer active.
  const lbs = data.LoadBalancers ?? []
  const offered = offerableGatewayLoadBalancers(lbs)

  const choices = [
    ...lbs.filter(
      (lb) =>
        opening.includes(lb.LoadBalancerArn ?? "") && !offered.includes(lb),
    ),
    ...offered,
  ]

  async function onSubmit() {
    try {
      await modify.mutateAsync({
        serviceId: id,
        addGatewayLoadBalancerArns: add,
        removeGatewayLoadBalancerArns: remove,
      })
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
      title="Associate or disassociate load balancers"
    >
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void onSubmit()
        }}
      >
        <FormLock className="space-y-6" locked={modify.isPending}>
          <Field>
            <FieldTitle>Gateway Load Balancers</FieldTitle>
            <SwitchList
              emptyText="No active Gateway Load Balancers."
              itemLabel="Load balancer"
              items={loadBalancerItems(choices)}
              mono={false}
              onChange={setSelected}
              scroll
              selected={selected}
            />
            <FieldDescription>
              A service keeps at least one load balancer. EC2 refuses to remove
              a load balancer that a pending or available endpoint connection
              uses.
            </FieldDescription>
          </Field>
          <CliCommandPanel commands={buildCommands(id, add, remove)} />
          <FormActions
            error={modify.error}
            errorMsg="Failed to change load balancers"
            isPending={modify.isPending}
            isSubmitting={false}
            onCancel={onClose}
            pendingLabel="Saving…"
            submitDisabled={
              selected.length === 0 || (add.length === 0 && remove.length === 0)
            }
            submitLabel="Save load balancers"
          />
        </FormLock>
      </form>
    </FormPanel>
  )
}
