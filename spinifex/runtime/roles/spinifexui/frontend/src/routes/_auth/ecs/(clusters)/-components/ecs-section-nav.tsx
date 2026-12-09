import { SectionNav, SectionNavLink } from "@/components/section-nav"

// EcsSectionNav mirrors the AWS ECS console's top-level sections (Clusters and
// Task definitions are account-scoped siblings, not nested under a cluster).
export function EcsSectionNav() {
  return (
    <SectionNav label="ECS sections">
      <SectionNavLink to="/ecs/list-clusters">Clusters</SectionNavLink>
      <SectionNavLink to="/ecs/task-definitions">
        Task definitions
      </SectionNavLink>
    </SectionNav>
  )
}
