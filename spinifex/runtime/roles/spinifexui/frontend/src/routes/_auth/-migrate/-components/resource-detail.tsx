import { X } from "lucide-react"

import { PanelField, PanelFields } from "@/components/detail-panel"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardAction,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { displayName, linksOf } from "@/lib/migration/resource-map"
import type { AssessedResource, ResourceLink } from "@/lib/migration/types"

import { ResourceStatusBadge } from "./resource-status"

const MAX_ATTRIBUTES = 8

export function ResourceDetail({
  resource,
  resources,
  links,
  checked,
  onClose,
}: {
  resource: AssessedResource
  resources: AssessedResource[]
  links: ResourceLink[]
  checked: boolean
  onClose: () => void
}) {
  const related = linksOf(resource.AwsId, resources, links)

  const attributes = Object.entries(resource.Attributes).slice(
    0,
    MAX_ATTRIBUTES,
  )

  return (
    <Card data-testid="resource-detail" size="sm">
      <CardHeader>
        <CardTitle>
          <div className="truncate">{displayName(resource)}</div>
        </CardTitle>
        <CardAction>
          <Button
            aria-label="Close details"
            onClick={onClose}
            size="icon-sm"
            variant="ghost"
          >
            <X />
          </Button>
        </CardAction>
        {checked && (
          <div>
            <ResourceStatusBadge status={resource.Status} />
          </div>
        )}
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {checked && resource.Differences.length > 0 && (
            <div className="flex flex-col gap-1">
              <h3 className="font-medium">Differences</h3>
              <ul className="list-disc pl-4 text-sm">
                {resource.Differences.map((d) => (
                  <li key={d}>{d}</li>
                ))}
              </ul>
            </div>
          )}
          <PanelFields>
            <PanelField copy={resource.AwsId} label="AWS ID" mono>
              {resource.AwsId}
            </PanelField>
            <PanelField label="Terraform type" mono>
              {resource.TerraformType}
            </PanelField>
            {resource.AvailabilityZone && (
              <PanelField label="Zone" mono>
                {resource.AvailabilityZone}
              </PanelField>
            )}
            {attributes.map(([key, value]) => (
              <PanelField key={key} label={key} mono>
                {value}
              </PanelField>
            ))}
          </PanelFields>
          {related.length > 0 && (
            <div className="flex flex-col gap-1">
              <h3 className="font-medium">Links</h3>
              <ul className="flex flex-col gap-0.5 text-xs">
                {related.map((link) => (
                  <li
                    key={`${link.direction}-${link.type}-${link.other}-${link.detail ?? ""}`}
                  >
                    {link.direction === "to" ? (
                      <>
                        <span className="text-muted-foreground">
                          {link.type}
                        </span>{" "}
                        {link.other}
                      </>
                    ) : (
                      <>
                        {link.other}{" "}
                        <span className="text-muted-foreground">
                          {link.type} this
                        </span>
                      </>
                    )}
                    {link.detail && (
                      <span className="text-muted-foreground">
                        {" "}
                        ({link.detail})
                      </span>
                    )}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {checked && resource.Evidence.length > 0 && (
            <p className="text-xs text-muted-foreground">
              Evidence: {resource.Evidence.join("; ")}
            </p>
          )}
        </div>
      </CardContent>
    </Card>
  )
}
