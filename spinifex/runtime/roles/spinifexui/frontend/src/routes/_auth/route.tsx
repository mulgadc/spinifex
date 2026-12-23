import { createFileRoute, Outlet, redirect } from "@tanstack/react-router"

import { UploadProgressDialog } from "@/components/upload-progress-dialog"
import { isBlocked, readActivation } from "@/lib/activation"
import { getCredentials } from "@/lib/auth"
import { loadHostedSession } from "@/lib/hosted-session"

export const Route = createFileRoute("/_auth")({
  beforeLoad: async ({ context }) => {
    // A stored session does not get past a cluster that is not activated.
    const activation = await readActivation(context.queryClient)
    if (isBlocked(activation)) {
      throw redirect({ to: "/login" })
    }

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
