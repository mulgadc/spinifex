import {
  ArrowRight,
  CircleCheck,
  Cloud,
  ExternalLink,
  LoaderCircle,
} from "lucide-react"
import { useState } from "react"

import { ErrorBanner } from "@/components/error-banner"
import { FieldLabel } from "@/components/form-fields"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Field } from "@/components/ui/field"
import { Textarea } from "@/components/ui/textarea"
import { sampleConnectionCode } from "@/lib/migration/mock-client"
import {
  useCreateConnection,
  useVerifyConnection,
} from "@/lib/migration/queries"
import type { Connection } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"

// 111122223333 reads as 1111-2222-3333, as the AWS console shows it.
export function formatAccount(id: string | undefined): string {
  return id?.replaceAll(/(?<group>\d{4})(?=\d)/gu, "$<group>-") ?? ""
}

const SETUP_TEXT: Record<NonNullable<Connection["SetupStage"]>, string> = {
  "waiting-for-stack":
    "Waiting for the stack. Choose Create stack in the AWS tab; this card updates by itself.",
  "stack-creating": "AWS is creating the stack.",
  verifying: "Verifying read-only access.",
}

function PasteCode({ connection }: { connection: Connection }) {
  const [code, setCode] = useState("")
  const verify = useVerifyConnection()

  return (
    <div className="flex flex-col gap-3 border-t pt-4" data-testid="paste-code">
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
          placeholder="From the stack's Outputs tab, key ConnectionCode"
          rows={3}
          value={code}
          variant="code"
        />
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
          size="sm"
        >
          Verify code
        </Button>
        <Button
          onClick={() => {
            setCode(sampleConnectionCode(connection.ConnectionId))
            verify.reset()
          }}
          size="sm"
          variant="outline"
        >
          Fill sample code (mock)
        </Button>
      </div>
    </div>
  )
}

function Waiting({ connection }: { connection: Connection }) {
  const [paste, setPaste] = useState(false)
  const stage = connection.SetupStage ?? "waiting-for-stack"

  return (
    <div className="flex flex-col gap-3">
      <div
        className="flex items-center gap-2 text-sm"
        data-testid="connect-waiting"
      >
        <LoaderCircle
          aria-hidden
          className="size-4 animate-spin text-muted-foreground"
        />
        {SETUP_TEXT[stage]}
      </div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs">
        {stage === "waiting-for-stack" && (
          <a
            className="inline-flex items-center gap-1 text-muted-foreground underline-offset-4 hover:underline"
            href={connection.QuickCreateUrl}
            rel="opener"
            target="_blank"
          >
            <ExternalLink aria-hidden className="size-3" />
            Open the AWS page again
          </a>
        )}
        {!paste && (
          <button
            className="text-muted-foreground underline-offset-4 hover:underline"
            onClick={() => {
              setPaste(true)
            }}
            type="button"
          >
            Can&apos;t connect automatically? Paste a connection code
          </button>
        )}
      </div>
      {paste && <PasteCode connection={connection} />}
    </div>
  )
}

function Connected({ connection }: { connection: Connection }) {
  const navigate = useMigrateNavigate()

  return (
    <div
      className="flex flex-wrap items-center justify-between gap-4"
      data-testid="connected"
    >
      <div className="flex items-center gap-2 rounded-md bg-success-subtle px-3 py-2 text-sm font-medium text-success-foreground">
        <CircleCheck aria-hidden className="size-4" />
        Connected: {formatAccount(connection.AwsAccountId)}, {connection.Region}
      </div>
      <Button
        onClick={() => {
          navigate("/migrate/discover")
        }}
      >
        Continue
        <ArrowRight data-icon="inline-end" />
      </Button>
    </div>
  )
}

function Start() {
  const create = useCreateConnection()

  // The tab opens inside the click, so the browser does not block it, and
  // goes to the stack page once the connection exists.
  function connect() {
    const tab = window.open("", "_blank")

    create.mutate("aws-account", {
      onSuccess: ({ Connection: created }) => {
        if (tab) {
          tab.location.href = created.QuickCreateUrl
        }
      },
      onError: () => {
        tab?.close()
      },
    })
  }

  return (
    <div className="flex flex-col gap-3">
      {create.error && (
        <ErrorBanner
          error={create.error}
          msg="Could not create the connection"
        />
      )}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <p className="text-sm text-muted-foreground">
          A new tab opens AWS, where one CloudFormation stack grants read-only
          access.
        </p>
        <Button
          data-testid="connect-aws"
          disabled={create.isPending}
          onClick={connect}
        >
          Connect
        </Button>
      </div>
    </div>
  )
}

export function ConnectPage() {
  return (
    <MigratePage step="connect">
      {({ connection }) => {
        const live =
          connection && connection.Status !== "deleted" ? connection : undefined

        return (
          <Card className="max-w-2xl" data-testid="connect-card">
            <CardHeader>
              <CardTitle variant="icon">
                <Cloud className="size-3.5" />
                Connect AWS account
              </CardTitle>
              <CardDescription>
                Read-only. No access keys. Revoke at any time.
              </CardDescription>
            </CardHeader>
            <CardContent>
              {!live && <Start />}
              {live?.Status === "pending" && <Waiting connection={live} />}
              {live?.Status === "active" && <Connected connection={live} />}
            </CardContent>
          </Card>
        )
      }}
    </MigratePage>
  )
}
