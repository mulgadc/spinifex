import type { RouteTable } from "@aws-sdk/client-ec2"
import { zodResolver } from "@hookform/resolvers/zod"
import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import { Link2, Unlink } from "lucide-react"
import { useState } from "react"
import { Controller, useForm } from "react-hook-form"

import { DeleteConfirmationDialog } from "@/components/delete-confirmation-dialog"
import { PanelSection } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { pickerNotice, PickerNoticeText } from "@/components/picker-notice"
import { StateBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import { Field, FieldError, FieldTitle } from "@/components/ui/field"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { getNameTag } from "@/lib/utils"
import {
  useAssociateRouteTable,
  useDisassociateRouteTable,
} from "@/mutations/ec2"
import { ec2InternetGatewaysQueryOptions } from "@/queries/ec2"
import {
  type AssociateEdgeGatewayFormData,
  associateEdgeGatewaySchema,
} from "@/types/ec2"

interface PendingRemoval {
  associationId: string
  gatewayId: string
}

// The table's edge association: traffic that enters the VPC through the
// internet gateway follows this table, so it can pass an appliance first.
export function RouteTableEdgeAssociations({ rtb }: { rtb: RouteTable }) {
  const routeTableId = rtb.RouteTableId ?? ""
  const igws = useQuery(ec2InternetGatewaysQueryOptions)
  const associate = useAssociateRouteTable()
  const disassociate = useDisassociateRouteTable()
  const [toRemove, setToRemove] = useState<PendingRemoval | null>(null)

  const form = useForm<AssociateEdgeGatewayFormData>({
    resolver: zodResolver(associateEdgeGatewaySchema),
    defaultValues: { gatewayId: "" },
  })

  const associations = (rtb.Associations ?? []).filter((a) => a.GatewayId)

  const attached = (igws.data?.InternetGateways ?? []).filter((igw) =>
    igw.Attachments?.some((att) => att.VpcId === rtb.VpcId),
  )

  const notice = pickerNotice(igws, attached.length === 0, {
    loading: "Loading internet gateways…",
    failed: "Could not load internet gateways",
    empty: "No internet gateway is attached to this VPC.",
  })

  const error = associate.error ?? disassociate.error

  async function onAssociate(values: AssociateEdgeGatewayFormData) {
    try {
      await associate.mutateAsync({
        routeTableId,
        gatewayId: values.gatewayId,
      })
    } catch {
      // Shown by the banner above the form.
      return
    }

    form.reset()
  }

  async function onDisassociate() {
    if (!toRemove) {
      return
    }

    try {
      await disassociate.mutateAsync(toRemove.associationId)
    } catch {
      // Shown by the banner above the form.
    } finally {
      setToRemove(null)
    }
  }

  return (
    <PanelSection title={`Edge associations (${associations.length})`}>
      <div className="flex flex-col gap-4">
        {error && (
          <ErrorBanner error={error} msg="Failed to update edge association" />
        )}

        {associations.length === 0 ? (
          <form
            className="flex items-end gap-2"
            onSubmit={form.handleSubmit(onAssociate)}
          >
            <Field className="min-w-0 flex-1">
              <FieldTitle>
                <label htmlFor="edgeGatewayId">
                  Associate internet gateway
                </label>
              </FieldTitle>
              <Controller
                control={form.control}
                name="gatewayId"
                render={({ field }) =>
                  notice ? (
                    <PickerNoticeText notice={notice} />
                  ) : (
                    <Select onValueChange={field.onChange} value={field.value}>
                      <SelectTrigger
                        aria-invalid={!!form.formState.errors.gatewayId}
                        className="w-full"
                        id="edgeGatewayId"
                      >
                        <SelectValue placeholder="Select an internet gateway" />
                      </SelectTrigger>
                      <SelectContent>
                        {attached.map((igw) => {
                          const id = igw.InternetGatewayId ?? ""
                          const name = getNameTag(igw.Tags)

                          return (
                            <SelectItem key={id} value={id}>
                              {name ? `${id} (${name})` : id}
                            </SelectItem>
                          )
                        })}
                      </SelectContent>
                    </Select>
                  )
                }
              />
              <FieldError errors={[form.formState.errors.gatewayId]} />
            </Field>
            <Button
              disabled={associate.isPending || notice !== undefined}
              size="sm"
              type="submit"
            >
              <Link2 data-icon="inline-start" />
              Associate
            </Button>
          </form>
        ) : (
          <ul className="flex flex-col gap-2">
            {associations.map((assoc) => {
              const associationId = assoc.RouteTableAssociationId
              const gatewayId = assoc.GatewayId ?? ""

              return (
                <li
                  className="flex items-center justify-between gap-3 rounded-md border px-2 py-1 text-sm"
                  key={associationId}
                >
                  <Link
                    className="truncate font-mono text-xs text-primary hover:underline"
                    params={{ id: gatewayId }}
                    to="/ec2/describe-internet-gateways/$id"
                  >
                    {gatewayId}
                  </Link>
                  <div className="flex items-center gap-2">
                    <StateBadge state={assoc.AssociationState?.State} />
                    <Button
                      aria-label={`Disassociate ${gatewayId}`}
                      disabled={!associationId || disassociate.isPending}
                      onClick={() => {
                        if (associationId) {
                          setToRemove({ associationId, gatewayId })
                        }
                      }}
                      size="icon-sm"
                      variant="ghost"
                    >
                      <Unlink />
                    </Button>
                  </div>
                </li>
              )
            })}
          </ul>
        )}

        <p className="text-xs text-muted-foreground">
          Traffic that enters the VPC through the gateway uses this table. Each
          route must name a subnet&apos;s CIDR block as its destination.
        </p>
      </div>

      <DeleteConfirmationDialog
        confirmLabel="Disassociate"
        description={`Disassociate "${toRemove?.gatewayId}" from "${routeTableId}"? Traffic that enters the VPC through the gateway stops using this table's routes.`}
        isPending={disassociate.isPending}
        onConfirm={() => {
          void onDisassociate()
        }}
        onOpenChange={(open) => {
          if (!open) {
            setToRemove(null)
          }
        }}
        open={toRemove !== null}
        pendingLabel="Disassociating…"
        title="Disassociate internet gateway"
      />
    </PanelSection>
  )
}
