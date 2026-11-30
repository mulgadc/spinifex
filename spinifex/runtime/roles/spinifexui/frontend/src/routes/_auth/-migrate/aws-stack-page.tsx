import { CircleCheck, LoaderCircle } from "lucide-react"
import { useEffect, useState } from "react"

import { PanelField, PanelFields } from "@/components/detail-panel"
import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Label } from "@/components/ui/label"
import { MOCK_STACK_CHANNEL } from "@/lib/migration/mock-client"
import { SPIKE_FIXTURE } from "@/lib/migration/spike-fixture"

import { formatAccount } from "./connect-page"

const STACK_RESOURCES = [
  ["RolesAnywhereTrustAnchor", "Trusts the Spinifex certificate authority"],
  ["RolesAnywhereProfile", "15-minute sessions for this connection"],
  ["SpinifexMigrationDiscovery", "IAM role: read-only, no object data"],
  ["SpinifexMigrationData", "IAM role: reads EBS snapshots and the bucket"],
  ["RegisterWithSpinifex", "Sends the ARNs to Spinifex once"],
] as const

const EVENT_MS = 700

// A stand-in for the AWS CloudFormation quick-create page, so the preview can
// show the connect step without an AWS account. It covers the console shell.
export function AwsStackPage() {
  const connectionId =
    new URLSearchParams(window.location.search).get("connection") ?? ""

  const [acknowledged, setAcknowledged] = useState(false)
  const [created, setCreated] = useState(false)
  const [events, setEvents] = useState(0)

  useEffect(() => {
    const timer = window.setInterval(() => {
      if (created) {
        setEvents((n) => Math.min(STACK_RESOURCES.length + 1, n + 1))
      }
    }, EVENT_MS)

    return () => {
      window.clearInterval(timer)
    }
  }, [created])

  function createStack() {
    setCreated(true)
    const channel = new BroadcastChannel(MOCK_STACK_CHANNEL)

    // oxlint-disable-next-line unicorn/require-post-message-target-origin -- a BroadcastChannel takes no target origin
    channel.postMessage({ connectionId })
    channel.close()
  }

  const complete = events > STACK_RESOURCES.length

  return (
    <div
      className="fixed inset-0 z-50 overflow-y-auto bg-background"
      data-testid="aws-stack-page"
    >
      <header className="flex items-center justify-between gap-4 border-b bg-muted/60 px-6 py-3 text-sm">
        <span className="font-semibold">AWS CloudFormation</span>
        <span className="flex items-center gap-3 text-muted-foreground">
          Account {formatAccount(SPIKE_FIXTURE.Source.AwsAccountId)},{" "}
          {SPIKE_FIXTURE.Source.Region}
          <StatusBadge tone="caution">simulated AWS page</StatusBadge>
        </span>
      </header>
      <main className="mx-auto flex max-w-3xl flex-col gap-4 p-6">
        <h1 className="text-xl font-semibold">Quick create stack</h1>
        <Card>
          <CardHeader>
            <CardTitle>Trust Spinifex (read-only)</CardTitle>
            <CardDescription>
              Spinifex filled in every value. Nothing here needs editing.
            </CardDescription>
          </CardHeader>
          <CardContent>
            <PanelFields>
              <PanelField label="Stack name" mono>
                spinifex-migration-{connectionId}
              </PanelField>
              <PanelField label="Template" mono>
                connect-v1.yaml (published by Mulga)
              </PanelField>
              <PanelField label="CertificateAuthority" mono>
                -----BEGIN CERTIFICATE----- MIIBkTCCATeg…
              </PanelField>
              <PanelField label="RegistrationUrl" mono>
                One-time upload URL, valid for 1 hour
              </PanelField>
            </PanelFields>
          </CardContent>
        </Card>
        <Card>
          <CardHeader>
            <CardTitle>Resources</CardTitle>
          </CardHeader>
          <CardContent>
            <ul className="flex flex-col gap-2 text-sm">
              {STACK_RESOURCES.map(([name, purpose], index) => (
                <li
                  className="flex items-center justify-between gap-4"
                  key={name}
                >
                  <span>
                    <span className="font-mono">{name}</span>
                    <span className="text-muted-foreground"> {purpose}</span>
                  </span>
                  {created &&
                    (index < events ? (
                      <StatusBadge tone="success">CREATE_COMPLETE</StatusBadge>
                    ) : (
                      <StatusBadge tone="progress">
                        CREATE_IN_PROGRESS
                      </StatusBadge>
                    ))}
                </li>
              ))}
            </ul>
          </CardContent>
        </Card>
        {created ? (
          <div
            className="flex items-center gap-2 text-sm"
            data-testid="aws-stack-status"
          >
            {complete ? (
              <CircleCheck aria-hidden className="size-4 text-success" />
            ) : (
              <LoaderCircle aria-hidden className="size-4 animate-spin" />
            )}
            {complete
              ? "Stack created. Close this tab and go back to Spinifex."
              : "Creating the stack. Spinifex detects it by itself."}
          </div>
        ) : (
          <div className="flex flex-col gap-3">
            <div className="flex items-center gap-2">
              <Checkbox
                checked={acknowledged}
                id="aws-ack-iam"
                onCheckedChange={(checked) => {
                  setAcknowledged(checked)
                }}
              />
              <Label htmlFor="aws-ack-iam">
                I acknowledge that AWS CloudFormation might create IAM resources
                with custom names.
              </Label>
            </div>
            <div>
              <Button
                data-testid="aws-create-stack"
                disabled={!acknowledged || connectionId === ""}
                onClick={createStack}
              >
                Create stack
              </Button>
            </div>
          </div>
        )}
      </main>
    </div>
  )
}
