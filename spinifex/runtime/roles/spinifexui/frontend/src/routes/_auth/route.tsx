import { createFileRoute, Outlet, redirect } from "@tanstack/react-router"

import { UploadProgressDialog } from "@/components/upload-progress-dialog"
import { getCredentials } from "@/lib/auth"
import { loadHostedSession } from "@/lib/hosted-session"

export const Route = createFileRoute("/_auth")({
  beforeLoad: async () => {
    if (getCredentials()) {
      return
    }

    if (!(await loadHostedSession())) {
      throw redirect({ to: "/login" })
    }
  },
  component: SignedIn,
})

// Uploads outlive the page that started them, so their dialog lives here.
function SignedIn() {
  return (
    <>
      <Outlet />
      <UploadProgressDialog />
    </>
  )
}
