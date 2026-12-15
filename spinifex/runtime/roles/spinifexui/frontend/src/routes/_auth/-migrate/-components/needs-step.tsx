import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import type { MigratePath } from "@/lib/migration/flow"

import { useMigrateNavigate } from "./links"

export function NeedsStep({
  title,
  description,
  to,
  action,
}: {
  title: string
  description: string
  to: MigratePath
  action: string
}) {
  const navigate = useMigrateNavigate()

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle>{title}</CardTitle>
        <CardDescription>{description}</CardDescription>
      </CardHeader>
      <CardContent>
        <Button
          onClick={() => {
            navigate(to)
          }}
        >
          {action}
        </Button>
      </CardContent>
    </Card>
  )
}
