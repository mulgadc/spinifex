import { currentFlow, useLocalFlow } from "@/lib/migration/flow"
import {
  useAssessments,
  useConnections,
  useMigrations,
} from "@/lib/migration/queries"

export function useMigrationFlow() {
  const connections = useConnections()
  const assessments = useAssessments()
  const migrations = useMigrations()
  const local = useLocalFlow()

  return {
    flow: currentFlow(
      connections.data ?? [],
      assessments.data ?? [],
      migrations.data ?? [],
      local,
    ),
    isPending:
      connections.isPending || assessments.isPending || migrations.isPending,
    error: connections.error ?? assessments.error ?? migrations.error,
  }
}
