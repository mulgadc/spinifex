import {
  ArrowRight,
  CircleCheck,
  Cloud,
  Download,
  ExternalLink,
  KeyRound,
} from "lucide-react"
import { useState } from "react"

import { PanelField, PanelFields } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { FieldLabel, TextField } from "@/components/form-fields"
import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Field, FieldDescription } from "@/components/ui/field"
import { Textarea } from "@/components/ui/textarea"
import { sampleConnectionCode } from "@/lib/migration/mock-client"
import {
  useCreateConnection,
  useVerifyConnection,
} from "@/lib/migration/queries"
import type { Connection } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"

function NameStep() {
  const [name, setName] = useState("spinny-shop")
  const create = useCreateConnection()

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle variant="icon">
          <Cloud className="size-3.5" />
          Connect an AWS account
        </CardTitle>
        <CardDescription>
          Spinifex reads the account with a role that one CloudFormation stack
          creates. There are no access keys to paste, and you can delete the
          stack at any time to remove the access.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {create.error && (
            <ErrorBanner
              error={create.error}
              msg="Could not create the connection"
            />
          )}
          <TextField
            description="A name for this connection, such as the workload it moves."
            id="connection-name"
            label="Connection name"
            onChange={(event) => {
              setName(event.target.value)
            }}
            value={name}
          />
          <div>
            <Button
              disabled={name.trim() === "" || create.isPending}
              onClick={() => {
                create.mutate(name.trim())
              }}
            >
              Create connection
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function StackStep({ connection }: { connection: Connection }) {
  return (
    <Card className="max-w-2xl" data-testid="stack-step">
      <CardHeader>
        <CardTitle>1. Create the stack in AWS</CardTitle>
        <CardDescription>
          Sign in to the AWS account you want to move, open the quick-create
          link, and create the stack. When the stack is complete, open its
          Outputs tab and copy ConnectionCode.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          <PanelFields>
            <PanelField label="Stack name" mono>
              spinifex-migration-{connection.ConnectionId}
            </PanelField>
            <PanelField label="Access">
              Read-only discovery, and snapshot reads for the data copy
            </PanelField>
          </PanelFields>
          <div className="flex flex-wrap items-center gap-2">
            <Button disabled>
              <ExternalLink data-icon="inline-start" />
              Open quick-create link
            </Button>
            <Button disabled variant="outline">
              <Download data-icon="inline-start" />
              Download template
            </Button>
            <span className="text-muted-foreground">
              Available when the migration API ships.
            </span>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function CodeStep({ connection }: { connection: Connection }) {
  const [code, setCode] = useState("")
  const verify = useVerifyConnection()

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle variant="icon">
          <KeyRound className="size-3.5" />
          2. Paste the connection code
        </CardTitle>
        <CardDescription>
          The code holds the AWS account, the Region and the role ARNs. You do
          not type the account ID.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {verify.error && (
            <ErrorBanner error={verify.error} msg="The code was not accepted" />
          )}
          <Field>
            <FieldLabel id="connection-code" label="Connection code" />
            <Textarea
              aria-invalid={verify.isError}
              id="connection-code"
              onChange={(event) => {
                setCode(event.target.value)
              }}
              placeholder="spxmig1...."
              rows={4}
              value={code}
              variant="code"
            />
            <FieldDescription>
              From the stack&apos;s Outputs tab, key ConnectionCode.
            </FieldDescription>
          </Field>
          <div className="flex flex-wrap gap-2">
            <Button
              disabled={code.trim() === "" || verify.isPending}
              onClick={() => {
                verify.mutate({
                  ConnectionId: connection.ConnectionId,
                  ConnectionCode: code,
                })
              }}
            >
              Verify connection
            </Button>
            <Button
              onClick={() => {
                setCode(sampleConnectionCode(connection.ConnectionId))
                verify.reset()
              }}
              variant="outline"
            >
              Fill sample code (mock)
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Connected({ connection }: { connection: Connection }) {
  const navigate = useMigrateNavigate()

  return (
    <Card className="max-w-2xl" data-testid="connected">
      <CardHeader>
        <CardTitle variant="icon">
          <CircleCheck className="size-3.5 text-success" />
          Connected
        </CardTitle>
        <CardDescription>
          The connection is bound to this account. A code from another account
          is refused.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          <PanelFields>
            <PanelField label="AWS account" mono>
              {connection.AwsAccountId}
            </PanelField>
            <PanelField label="Region" mono>
              {connection.Region}
            </PanelField>
            <PanelField label="Status">
              <StatusBadge tone="success">{connection.Status}</StatusBadge>
            </PanelField>
            <PanelField label="Discovery role" mono>
              {connection.DiscoveryRoleArn}
            </PanelField>
            <PanelField label="Data-copy role" mono>
              {connection.DataRoleArn}
            </PanelField>
            <PanelField label="Connection ID" mono>
              {connection.ConnectionId}
            </PanelField>
          </PanelFields>
          <div>
            <Button
              onClick={() => {
                navigate("/migrate/assessment")
              }}
            >
              Assess the account
              <ArrowRight data-icon="inline-end" />
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

export function ConnectPage() {
  return (
    <MigratePage
      step="connect"
      subtitle="Give Spinifex read access to the AWS account that runs the workload."
      title="Connect"
    >
      {({ connection }) => {
        if (!connection || connection.Status === "deleted") {
          return <NameStep />
        }

        if (connection.Status === "active") {
          return <Connected connection={connection} />
        }

        return (
          <div className="flex flex-col gap-4">
            <StackStep connection={connection} />
            <CodeStep connection={connection} />
          </div>
        )
      }}
    </MigratePage>
  )
}
