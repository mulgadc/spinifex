import { useQuery } from "@tanstack/react-query"
import { X } from "lucide-react"
import { useState } from "react"

import { Button } from "@/components/ui/button"
import { useAdmin } from "@/hooks/use-admin"
import { adminUpdateStatusQueryOptions } from "@/queries/admin"

// Tells the operator of the admin account that a newer release exists. Closing
// it hides it until the next page load; tenants never request the status.
export function UpdateBanner() {
  const { isAdmin } = useAdmin()
  const [closed, setClosed] = useState(false)
  const { data } = useQuery({
    ...adminUpdateStatusQueryOptions,
    enabled: isAdmin,
  })

  if (!isAdmin || closed || !data?.updateAvailable) {
    return null
  }

  return (
    <output
      className="flex items-center gap-3 border-b border-warning-border bg-warning-subtle px-4 py-2 text-sm"
      data-testid="update-banner"
    >
      <p className="flex-1">
        Spinifex {data.latest} is available. You are on {data.current}.{" "}
        <a
          className="font-medium underline underline-offset-4"
          href={data.changelogUrl}
          rel="noopener noreferrer"
          target="_blank"
        >
          See the changelog
        </a>
      </p>
      <Button
        aria-label="Close"
        onClick={() => {
          setClosed(true)
        }}
        size="icon-xs"
        variant="ghost"
      >
        <X />
      </Button>
    </output>
  )
}
