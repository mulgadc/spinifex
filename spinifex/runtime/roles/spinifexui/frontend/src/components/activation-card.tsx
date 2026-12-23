import { useState } from "react"

import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Field, FieldGroup, FieldTitle } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import {
  type ActivationAction,
  type ActivationStatus,
  postActivation,
} from "@/lib/activation"

// The activation window shown in place of the sign-in form until the admin
// email is confirmed. It cannot be closed; it refreshes when `onChange` runs.
export function ActivationCard({
  status,
  onChange,
}: {
  status: ActivationStatus
  onChange: () => void
}) {
  const [editing, setEditing] = useState(status.state === "no-email")
  const [code, setCode] = useState("")
  const [email, setEmail] = useState("")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [notice, setNotice] = useState<string | null>(null)

  async function run(
    a: ActivationAction,
    done: string | null,
  ): Promise<boolean> {
    setBusy(true)
    setError(null)
    setNotice(null)
    const r = await postActivation(a)
    setBusy(false)
    if (!r.ok) {
      setError(r.error ?? "The request failed. Try again.")
      return false
    }
    setNotice(done)
    onChange()
    return true
  }

  async function submitEmail() {
    if (await run({ action: "email", email }, `Code sent to ${email}.`)) {
      setEditing(false)
    }
  }

  return (
    <Card data-testid="activation-card">
      <CardHeader>
        <CardTitle>Activate this cluster</CardTitle>
        <CardDescription>
          Spinifex runs critical infrastructure. Confirm a security contact to
          receive security advisories and critical patches. The console opens
          when the email is confirmed.
        </CardDescription>
      </CardHeader>
      <CardContent>
        {!status.reachable && (
          <output className="mb-4 block rounded-md border border-warning-border bg-warning-subtle p-3 text-sm">
            Cannot reach the activation service. Retrying every few seconds.
          </output>
        )}
        {error && (
          <p className="mb-4 rounded-md bg-destructive/10 p-3 text-sm text-destructive">
            {error}
          </p>
        )}
        {notice && !error && (
          <output className="mb-4 block rounded-md bg-muted p-3 text-sm text-muted-foreground">
            {notice}
          </output>
        )}

        {editing ? (
          <form
            onSubmit={(e) => {
              e.preventDefault()
              void submitEmail()
            }}
          >
            <FieldGroup>
              <Field>
                <FieldTitle>
                  <label htmlFor="activationEmail">Admin email</label>
                </FieldTitle>
                <Input
                  autoComplete="email"
                  id="activationEmail"
                  onChange={(e) => {
                    setEmail(e.target.value)
                  }}
                  placeholder="security@example.com"
                  required
                  type="email"
                  value={email}
                />
              </Field>
              <Button
                className="w-full"
                disabled={busy || !email}
                type="submit"
              >
                {busy ? "Sending..." : "Send activation code"}
              </Button>
              {status.state !== "no-email" && (
                <Button
                  className="w-full"
                  onClick={() => {
                    setEditing(false)
                  }}
                  type="button"
                  variant="ghost"
                >
                  Cancel
                </Button>
              )}
            </FieldGroup>
          </form>
        ) : (
          <form
            onSubmit={(e) => {
              e.preventDefault()
              void run({ action: "code", code }, null)
            }}
          >
            <FieldGroup>
              <p className="text-sm">
                We sent a 6-digit code and a confirmation link to{" "}
                <span className="font-medium">{status.emailMasked}</span>.
              </p>
              <Field>
                <FieldTitle>
                  <label htmlFor="activationCode">Activation code</label>
                </FieldTitle>
                <Input
                  autoComplete="one-time-code"
                  variant="code"
                  id="activationCode"
                  inputMode="numeric"
                  maxLength={6}
                  onChange={(e) => {
                    setCode(e.target.value.replaceAll(/\D/g, ""))
                  }}
                  placeholder="000000"
                  value={code}
                />
              </Field>
              <Button
                className="w-full"
                disabled={busy || code.length !== 6}
                type="submit"
              >
                {busy ? "Activating..." : "Activate"}
              </Button>
              <div className="flex justify-between">
                <Button
                  disabled={busy}
                  onClick={() => {
                    void run({ action: "resend" }, "A new code is on its way.")
                  }}
                  type="button"
                  variant="link-muted"
                >
                  Resend code
                </Button>
                <Button
                  disabled={busy}
                  onClick={() => {
                    setEditing(true)
                  }}
                  type="button"
                  variant="link-muted"
                >
                  Change email
                </Button>
              </div>
            </FieldGroup>
          </form>
        )}
        <p className="mt-4 text-xs text-muted-foreground">
          From a node: <code className="font-mono">spx admin activate</code>.
          The AWS API and CLI work while activation is pending.
        </p>
      </CardContent>
    </Card>
  )
}
