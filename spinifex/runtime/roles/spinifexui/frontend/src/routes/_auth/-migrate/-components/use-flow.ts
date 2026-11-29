import { currentFlow, useLocalFlow } from "@/lib/migration/flow"
import {
  useAssessments,
  useConnections,
  useCopyTasks,
} from "@/lib/migration/queries"

export function useMigrationFlow() {
  const connections = useConnections()
  const assessments = useAssessments()
  const copyTasks = useCopyTasks()
  const local = useLocalFlow()

  return {
    flow: currentFlow(
      connections.data ?? [],
      assessments.data ?? [],
      copyTasks.data ?? [],
      local,
    ),
    isPending:
      connections.isPending || assessments.isPending || copyTasks.isPending,
    error: connections.error ?? assessments.error ?? copyTasks.error,
  }
}
