import {
  Box,
  FolderOpen,
  Globe,
  HardDrive,
  IdCard,
  Image,
  Key,
  MapPin,
  Network,
  Router,
  Server,
  Shield,
  Waypoints,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"
import type { ReactNode } from "react"

import {
  displayName,
  type MapMember,
  type ResourceMapModel,
} from "@/lib/migration/resource-map"
import type { AssessedResource } from "@/lib/migration/types"
import { cn } from "@/lib/utils"

import { ResourceStatusBadge } from "./resource-status"

const ICONS = new Map<string, LucideIcon>([
  ["vpc", Network],
  ["internet_gateway", Globe],
  ["nat_gateway", Router],
  ["load_balancer", Waypoints],
  ["instance", Server],
  ["ebs_volume", HardDrive],
  ["s3_bucket", FolderOpen],
  ["eip", MapPin],
  ["key_pair", Key],
  ["ami", Image],
  ["iam_role", IdCard],
  ["iam_policy", Shield],
  ["instance_profile", IdCard],
  ["security_group", Shield],
])

function detail(resource: AssessedResource): string {
  const a = resource.Attributes

  switch (resource.Kind) {
    case "instance": {
      return [a.instance_type, a.private_ip].filter(Boolean).join(", ")
    }

    case "ebs_volume": {
      return `${a.size ?? "?"} GiB ${a.type ?? ""}`.trim()
    }

    case "load_balancer": {
      return `${a.type ?? ""} load balancer`.trim()
    }

    case "nat_gateway": {
      return "NAT gateway"
    }

    case "internet_gateway": {
      return "internet gateway"
    }

    default: {
      return resource.TerraformType
    }
  }
}

interface MapProps {
  model: ResourceMapModel
  // The map draws node by node, and each node gets its badge once the
  // compatibility check has reached it.
  isShown: (id: string) => boolean
  isChecked: (id: string) => boolean
  selected?: string
  onSelect: (id: string) => void
}

function reveal(shown: boolean): string {
  return cn(
    "transition-opacity duration-300",
    shown ? "opacity-100" : "pointer-events-none opacity-0",
  )
}

function Node({
  resource,
  props,
  children,
  className,
}: {
  resource: AssessedResource
  props: MapProps
  children?: ReactNode
  className?: string
}) {
  const kind = { icon: ICONS.get(resource.Kind) ?? Box }
  const checked = props.isChecked(resource.AwsId)
  const differs = checked && resource.Status !== "supported"

  return (
    <button
      aria-pressed={props.selected === resource.AwsId}
      className={cn(
        "flex w-full flex-col gap-0.5 rounded-md border bg-card p-2 text-left transition-colors hover:border-ring",
        differs &&
          resource.Status === "supported-with-differences" &&
          "border-caution-border",
        differs &&
          resource.Status === "not-supported" &&
          "border-danger-border bg-danger-subtle",
        props.selected === resource.AwsId && "ring-2 ring-ring/40",
        reveal(props.isShown(resource.AwsId)),
        className,
      )}
      data-map-node={resource.AwsId}
      onClick={() => {
        props.onSelect(resource.AwsId)
      }}
      type="button"
    >
      <span className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
        <span className="flex min-w-24 flex-1 items-center gap-2">
          <kind.icon
            aria-hidden
            className="size-4 shrink-0 text-muted-foreground"
          />
          <span className="truncate text-sm font-medium">
            {displayName(resource)}
          </span>
        </span>
        {checked && <ResourceStatusBadge status={resource.Status} />}
      </span>
      <span className="text-xs text-muted-foreground">{detail(resource)}</span>
      {children}
    </button>
  )
}

function Member({ member, props }: { member: MapMember; props: MapProps }) {
  return (
    <div className="flex flex-col gap-1">
      <Node props={props} resource={member.resource}>
        {member.targets.length > 0 && (
          <span className="text-xs text-muted-foreground">
            targets {member.targets.join(", ")}
          </span>
        )}
      </Node>
      {member.volumes.map((volume) => (
        <div
          className="flex items-center gap-1 pl-4"
          key={volume.resource.AwsId}
        >
          <span aria-hidden className="text-muted-foreground">
            └
          </span>
          <Node className="py-1" props={props} resource={volume.resource}>
            <span className="text-xs text-muted-foreground">
              attached at {volume.device}
            </span>
          </Node>
        </div>
      ))}
    </div>
  )
}

// The account drawn as AWS draws a VPC: zones, then subnets, then what runs in
// each subnet. Regional resources stand in a column beside it.
export function ResourceMap(props: MapProps) {
  const { model } = props

  return (
    <div
      className="flex flex-col gap-4 lg:flex-row lg:items-start"
      data-testid="resource-map"
    >
      <div className="flex min-w-0 flex-1 flex-col gap-4">
        {model.vpcs.map((group) => (
          <div
            className="flex flex-col gap-3 rounded-lg border p-3"
            key={group.vpc.AwsId}
          >
            <Node props={props} resource={group.vpc}>
              <span className="text-xs text-muted-foreground">
                {group.vpc.Attributes.cidr_block}
              </span>
            </Node>
            <div className="grid gap-2 sm:grid-cols-2">
              {group.gateways.map((gateway) => (
                <Node key={gateway.AwsId} props={props} resource={gateway} />
              ))}
              {group.securityGroups.length > 0 && (
                <div className="rounded-md border border-dashed p-2 text-xs text-muted-foreground">
                  {group.securityGroups.length} security groups:{" "}
                  {group.securityGroups.map((sg) => displayName(sg)).join(", ")}
                </div>
              )}
            </div>
            {group.zones.map((zone) => (
              <div className="flex flex-col gap-2" key={zone.zone}>
                <span className="text-xs font-medium tracking-wide text-muted-foreground uppercase">
                  {zone.zone}
                </span>
                <div className="grid gap-3 xl:grid-cols-2">
                  {zone.subnets.map((subnet) => (
                    <div
                      className="flex flex-col gap-2 rounded-md border border-dashed p-2"
                      key={subnet.subnet.AwsId}
                    >
                      <button
                        className={cn(
                          "flex flex-wrap items-center justify-between gap-2 text-left text-xs",
                          reveal(props.isShown(subnet.subnet.AwsId)),
                        )}
                        data-map-node={subnet.subnet.AwsId}
                        onClick={() => {
                          props.onSelect(subnet.subnet.AwsId)
                        }}
                        type="button"
                      >
                        <span className="font-medium">
                          {displayName(subnet.subnet)}{" "}
                          <span className="text-muted-foreground">
                            {subnet.subnet.Attributes.cidr_block}
                          </span>
                        </span>
                        {props.isChecked(subnet.subnet.AwsId) && (
                          <ResourceStatusBadge status={subnet.subnet.Status} />
                        )}
                      </button>
                      {subnet.routeTable && (
                        <span className="text-xs text-muted-foreground">
                          route table {displayName(subnet.routeTable)}
                        </span>
                      )}
                      {subnet.members.map((m) => (
                        <Member
                          key={m.resource.AwsId}
                          member={m}
                          props={props}
                        />
                      ))}
                    </div>
                  ))}
                </div>
              </div>
            ))}
          </div>
        ))}
      </div>
      <div className="flex w-full shrink-0 flex-col gap-2 lg:w-72">
        <span className="text-xs font-medium tracking-wide text-muted-foreground uppercase">
          Regional
        </span>
        {model.regional.map((resource) => (
          <Node key={resource.AwsId} props={props} resource={resource} />
        ))}
        {model.hidden > 0 && (
          <span className="text-xs text-muted-foreground">
            {model.hidden} more, such as rules, route tables and listeners, in
            the list.
          </span>
        )}
      </div>
    </div>
  )
}
