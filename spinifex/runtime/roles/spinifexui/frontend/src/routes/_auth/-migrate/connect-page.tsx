import {
  ArrowRight,
  CircleCheck,
  Check,
  Cloud,
  Copy,
  Download,
  ExternalLink,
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { useCopyToClipboard } from "@/hooks/use-copy-to-clipboard"
import { COMMERCIAL_REGIONS } from "@/lib/aws-regions"
import {
  saveTextFile,
  useConnectionTemplate,
  useCreateConnection,
  useQuickCreate,
  useTemplateParameters,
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
  "Upload the downloaded template, enter the parameter values below, create the stack, then paste the ConnectionCode output above."

export const ROLES_NOTE =
  "The stack creates two roles: read-only discovery, and data copy that may only create its own tagged snapshots."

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
          placeholder="spxmig1... (the ConnectionCode value from the stack Outputs tab)"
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

function QuickCreateSetup({ connection }: { connection: Connection }) {
  const [region, setRegion] = useState("")
  const quick = useQuickCreate(connection.ConnectionId, region)
  const url = quick.data?.QuickCreateUrl

  return (
    <div className="flex flex-col gap-3" data-testid="quick-create">
      <ol className="list-decimal space-y-1 pl-5 text-sm">
        <li>Choose the AWS region that holds the resources to migrate.</li>
        <li>
          Open AWS CloudFormation. Tick{" "}
          <strong>
            I acknowledge that AWS CloudFormation might create IAM resources
            with custom names
          </strong>
          , then choose <strong>Create stack</strong>.
        </li>
        <li>
          When the stack is <strong>CREATE_COMPLETE</strong>, copy{" "}
          <strong>ConnectionCode</strong> from its <strong>Outputs</strong> tab
          and paste it below.
        </li>
      </ol>
      <div className="flex flex-wrap items-end gap-3">
        <Field className="w-64 max-w-full">
          <FieldLabel id="aws-region" label="AWS region" />
          <Select
            onValueChange={(value) => {
              setRegion(value ?? "")
            }}
            value={region === "" ? null : region}
          >
            <SelectTrigger className="w-full" id="aws-region">
              <SelectValue placeholder="Select a region" />
            </SelectTrigger>
            <SelectContent>
              {COMMERCIAL_REGIONS.map((r) => (
                <SelectItem key={r.region} value={r.region}>
                  {r.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Field>
        <Button
          data-testid="open-quick-create"
          disabled={!url}
          onClick={() => {
            if (url) {
              window.open(url, "_blank", "noopener,noreferrer")
            }
          }}
          size="sm"
        >
          <ExternalLink data-icon="inline-start" />
          Open in AWS CloudFormation
        </Button>
      </div>
      {quick.error && (
        <ErrorBanner
          className="mb-0"
          error={quick.error}
          msg="Could not build the link"
        />
      )}
      {region !== "" && quick.data && !url && (
        <p
          className="text-xs text-muted-foreground"
          data-testid="no-quick-create"
        >
          This cluster has no hosted template, so there is no link. Use the
          CloudFormation console steps below.
        </p>
      )}
    </div>
  )
}

// The values to enter in the AWS console when the quick-create link is not used.
function ParameterList({ connectionId }: { connectionId: string }) {
  const template = useTemplateParameters(connectionId)
  const { copied, copy } = useCopyToClipboard()

  if (template.error) {
    return (
      <ErrorBanner
        className="mb-0"
        error={template.error}
        msg="Could not read the parameters"
      />
    )
  }

  return (
    <dl
      className="flex flex-col gap-2 rounded-md border border-border p-3 text-xs"
      data-testid="template-parameters"
    >
      <div className="flex flex-col gap-0.5">
        <dt className="text-muted-foreground">Stack name</dt>
        <dd className="font-mono break-all">{template.data?.StackName}</dd>
      </div>
      {template.data?.Parameters.map((p) => (
        <div className="flex flex-col gap-0.5" key={p.ParameterKey}>
          <dt className="flex items-center justify-between gap-2 text-muted-foreground">
            {p.ParameterKey}
            <Button
              onClick={async () => {
                await copy(p.ParameterValue)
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
              Copy
            </Button>
          </dt>
          <dd className="max-h-12 overflow-hidden font-mono break-all">
            {p.ParameterValue}
          </dd>
        </div>
      ))}
    </dl>
  )
}

function Waiting({ connection }: { connection: Connection }) {
  const template = useConnectionTemplate()

  return (
    <div className="flex flex-col gap-4" data-testid="connect-waiting">
      <QuickCreateSetup connection={connection} />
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
                Choose <strong>Next</strong>, enter the stack name and the
                parameter values below, accept that the stack creates IAM
                resources, and choose <strong>Submit</strong>.
              </li>
              <li>
                When the stack is <strong>CREATE_COMPLETE</strong>, open its{" "}
                <strong>Outputs</strong> tab and copy the{" "}
                <strong>ConnectionCode</strong> value.
              </li>
            </ol>
            <ParameterList connectionId={connection.ConnectionId} />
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
          <code>{connection.TemplateFileName}</code>. Enter these values when
          AWS asks for the parameters:
        </li>
        <li>
          When the stack is <strong>UPDATE_COMPLETE</strong>, copy the new{" "}
          <strong>ConnectionCode</strong> output and paste it below.
        </li>
      </ol>
      <ParameterList connectionId={connection.ConnectionId} />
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
          Spinifex opens one prefilled CloudFormation stack in your AWS account.
          It grants Spinifex limited access through two roles.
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
