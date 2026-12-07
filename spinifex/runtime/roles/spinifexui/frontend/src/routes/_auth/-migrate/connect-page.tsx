import {
  ArrowRight,
  CircleCheck,
  Check,
  Cloud,
  Copy,
  Download,
  ExternalLink,
  SquareTerminal,
  TriangleAlert,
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
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@/components/ui/collapsible"
import { Field } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { useCopyToClipboard } from "@/hooks/use-copy-to-clipboard"
import {
  cloudShellUrl,
  saveTextFile,
  useCloudShellCommand,
  useConnectionTemplate,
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

export const CONNECT_INSTRUCTIONS =
  "Upload the downloaded template, create the stack, then paste the ConnectionCode output above."

export const ROLES_NOTE =
  "The stack creates two read-only roles: discovery, and data copy that may only create and delete its own tagged snapshots."

// The AWS console list of stacks, where the customer chooses Update.
export const STACKS_URL =
  "https://console.aws.amazon.com/cloudformation/home#/stacks"

// A connection made before the stack had a data-copy role.
export function needsDataRole(connection: Connection | undefined): boolean {
  return connection?.Status === "active" && !connection.DataRoleArn
}

export function PasteCode({ connection }: { connection: Connection }) {
  const [code, setCode] = useState("")
  const verify = useVerifyConnection()

  return (
    <div className="flex flex-col gap-3" data-testid="paste-code">
      {verify.error && (
        <ErrorBanner
          className="mb-0"
          error={verify.error}
          msg="The code was not accepted"
        />
      )}
      <Field>
        <FieldLabel id="connection-code" label="Connection code" />
        <Textarea
          aria-invalid={verify.isError}
          id="connection-code"
          onChange={(event) => {
            setCode(event.target.value)
          }}
          placeholder="spxmig1. ... (stack Outputs tab, key ConnectionCode)"
          rows={3}
          value={code}
          variant="code"
        />
      </Field>
      <div>
        <Button
          data-testid="verify-code"
          disabled={code.trim() === "" || verify.isPending}
          onClick={() => {
            verify.mutate({
              ConnectionId: connection.ConnectionId,
              ConnectionCode: code,
            })
          }}
          size="sm"
        >
          {verify.isPending ? "Verifying with AWS..." : "Verify code"}
        </Button>
      </div>
    </div>
  )
}

export const REGIONS = [
  "us-east-1",
  "us-east-2",
  "us-west-2",
  "eu-west-1",
  "eu-central-1",
  "ap-southeast-1",
  "ap-southeast-2",
  "ap-northeast-1",
]

const REGION_PATTERN = /^[a-z]{2}(?:-[a-z]+)+-\d$/u

function CloudShellSetup({ connection }: { connection: Connection }) {
  const [region, setRegion] = useState(connection.Region ?? "us-east-1")
  const { copied, copy } = useCopyToClipboard()

  const valid = REGION_PATTERN.test(region)

  const command = useCloudShellCommand(
    connection.ConnectionId,
    valid ? region : "",
  )

  return (
    <div className="flex flex-col gap-3" data-testid="cloudshell-setup">
      <p className="text-sm">
        Open AWS CloudShell, paste the command and press Enter. Then paste the
        code it prints below.
      </p>
      <div className="flex flex-wrap items-end gap-3">
        <Field className="w-44">
          <FieldLabel id="cloudshell-region" label="AWS region" />
          <Input
            id="cloudshell-region"
            list="cloudshell-regions"
            onChange={(event) => {
              setRegion(event.target.value.trim())
            }}
            value={region}
          />
          <datalist id="cloudshell-regions">
            {REGIONS.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </datalist>
        </Field>
        <Button
          data-testid="open-cloudshell"
          disabled={!valid}
          onClick={() => {
            window.open(cloudShellUrl(region), "_blank", "noopener,noreferrer")
          }}
          size="sm"
        >
          <SquareTerminal data-icon="inline-start" />
          Open AWS CloudShell
        </Button>
      </div>
      {!valid && (
        <p className="text-xs text-destructive">
          Enter an AWS region such as us-east-1.
        </p>
      )}
      {command.error && (
        <ErrorBanner
          className="mb-0"
          error={command.error}
          msg="Could not build the command"
        />
      )}
      {command.data?.CloudShellCommand && valid && (
        <div className="rounded-md border border-border">
          <div className="flex items-center justify-between border-b border-border px-3 py-1.5">
            <span className="text-2xs text-muted-foreground">
              Run in CloudShell (safe to run again)
            </span>
            <Button
              data-testid="copy-command"
              onClick={async () => {
                await copy(command.data.CloudShellCommand ?? "")
              }}
              size="xs"
              type="button"
              variant="ghost"
            >
              {copied ? (
                <Check className="size-2.5" />
              ) : (
                <Copy className="size-2.5" />
              )}
              {copied ? "Copied" : "Copy command"}
            </Button>
          </div>
          <pre
            className="max-h-24 overflow-hidden p-3 font-mono text-xs break-all whitespace-pre-wrap"
            data-testid="cloudshell-command"
          >
            {command.data.CloudShellCommand}
          </pre>
        </div>
      )}
    </div>
  )
}

function Waiting({ connection }: { connection: Connection }) {
  const template = useConnectionTemplate()

  return (
    <div className="flex flex-col gap-4" data-testid="connect-waiting">
      <CloudShellSetup connection={connection} />
      <div className="border-t pt-4">
        <PasteCode connection={connection} />
      </div>
      <Collapsible>
        <CollapsibleTrigger variant="link">
          Use the CloudFormation console instead
        </CollapsibleTrigger>
        <CollapsibleContent>
          <div
            className="mt-2 flex flex-col gap-3"
            data-testid="console-fallback"
          >
            <p className="text-sm text-muted-foreground">
              {CONNECT_INSTRUCTIONS}
            </p>
            <ol className="list-decimal space-y-1 pl-5 text-sm text-muted-foreground">
              <li>
                Download <code>{connection.TemplateFileName}</code>, then open
                the AWS console and choose{" "}
                <strong>Upload a template file</strong>.
              </li>
              <li>
                Choose <strong>Next</strong>, enter a stack name, accept that
                the stack creates IAM resources, and choose{" "}
                <strong>Submit</strong>.
              </li>
              <li>
                When the stack is <strong>CREATE_COMPLETE</strong>, open its{" "}
                <strong>Outputs</strong> tab and copy the{" "}
                <strong>ConnectionCode</strong> value.
              </li>
            </ol>
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs">
              <button
                className="inline-flex items-center gap-1 text-muted-foreground underline-offset-4 hover:underline"
                data-testid="download-template"
                disabled={template.isPending}
                onClick={() => {
                  template.mutate(connection.ConnectionId, {
                    onSuccess: (out) => {
                      saveTextFile(
                        out.Connection.TemplateFileName,
                        out.TemplateBody,
                      )
                    },
                  })
                }}
                type="button"
              >
                <Download aria-hidden className="size-3" />
                Download the template
              </button>
              <a
                className="inline-flex items-center gap-1 text-muted-foreground underline-offset-4 hover:underline"
                href={connection.CreateStackUrl}
                rel="noopener noreferrer"
                target="_blank"
              >
                <ExternalLink aria-hidden className="size-3" />
                Open the AWS console
              </a>
            </div>
            {template.error && (
              <ErrorBanner
                className="mb-0"
                error={template.error}
                msg="Could not read the template"
              />
            )}
          </div>
        </CollapsibleContent>
      </Collapsible>
      <p className="text-xs text-muted-foreground">
        Spinifex signs in to AWS as {connection.CertificateSubject}.
      </p>
    </div>
  )
}

function VerifiedRole({ label, arn }: { label: string; arn?: string }) {
  return (
    <li className="flex items-center gap-1.5 text-muted-foreground">
      <CircleCheck aria-hidden className="size-3 text-success-foreground" />
      <span className="font-medium text-foreground">{label} role</span> verified
      by AWS: <code className="break-all">{arn}</code>
    </li>
  )
}

// Shown when a connection has only the discovery role: the customer updates
// the existing stack with the new template and pastes the new code.
export function DataRoleUpdate({ connection }: { connection: Connection }) {
  const template = useConnectionTemplate()

  return (
    <div
      className="flex flex-col gap-3 rounded-md border border-warning-border bg-warning-subtle p-4"
      data-testid="data-role-update"
    >
      <p className="flex items-center gap-2 text-sm font-medium">
        <TriangleAlert aria-hidden className="size-4 text-warning-foreground" />
        This connection has no data-copy role yet
      </p>
      <p className="text-sm text-muted-foreground">
        The stack was made from an older template that created only the
        discovery role. Update the stack with the new template; it adds the
        data-copy role and keeps the discovery role.
      </p>
      <ol className="list-decimal space-y-1 pl-5 text-sm text-muted-foreground">
        <li>Download the updated template.</li>
        <li>
          In the AWS console, select the stack, choose <strong>Update</strong>,
          then <strong>Replace existing template</strong>, and upload{" "}
          <code>{connection.TemplateFileName}</code>.
        </li>
        <li>
          When the stack is <strong>UPDATE_COMPLETE</strong>, copy the new{" "}
          <strong>ConnectionCode</strong> output and paste it below.
        </li>
      </ol>
      <div className="flex flex-wrap items-center gap-3">
        <Button
          data-testid="download-updated-template"
          disabled={template.isPending}
          onClick={() => {
            template.mutate(connection.ConnectionId, {
              onSuccess: (out) => {
                saveTextFile(out.Connection.TemplateFileName, out.TemplateBody)
              },
            })
          }}
          size="sm"
        >
          <Download data-icon="inline-start" />
          Download updated template
        </Button>
        <a
          className="inline-flex items-center gap-1 text-xs text-muted-foreground underline-offset-4 hover:underline"
          href={STACKS_URL}
          rel="noopener noreferrer"
          target="_blank"
        >
          <ExternalLink aria-hidden className="size-3" />
          Open the AWS stacks
        </a>
      </div>
      {template.error && (
        <ErrorBanner
          className="mb-0"
          error={template.error}
          msg="Could not read the template"
        />
      )}
      <PasteCode connection={connection} />
    </div>
  )
}

function Connected({ connection }: { connection: Connection }) {
  const navigate = useMigrateNavigate()

  return (
    <div className="flex flex-col gap-3">
      <div
        className="flex flex-wrap items-center justify-between gap-4"
        data-testid="connected"
      >
        <div className="flex items-center gap-2 rounded-md bg-success-subtle px-3 py-2 text-sm font-medium text-success-foreground">
          <CircleCheck aria-hidden className="size-4" />
          Connected: {formatAccount(connection.AwsAccountId)},{" "}
          {connection.Region}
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
      {needsDataRole(connection) ? (
        <DataRoleUpdate connection={connection} />
      ) : (
        <ul className="space-y-1 text-xs" data-testid="verified-roles">
          <VerifiedRole arn={connection.DiscoveryRoleArn} label="Discovery" />
          <VerifiedRole arn={connection.DataRoleArn} label="Data copy" />
        </ul>
      )}
      <p className="text-xs text-muted-foreground">
        Discover reads this account; Migrate copies its data into Spinifex.
      </p>
    </div>
  )
}

function Start() {
  const create = useCreateConnection()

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
          Spinifex gives you one command for AWS CloudShell. It creates one
          CloudFormation stack that grants read-only access.
        </p>
        <Button
          data-testid="connect-aws"
          disabled={create.isPending}
          onClick={() => {
            create.mutate("aws-account")
          }}
        >
          Connect
        </Button>
      </div>
      <p className="text-xs text-muted-foreground" data-testid="roles-note">
        {ROLES_NOTE}
      </p>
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
                Read-only. No access keys. Delete the stack to revoke.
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
