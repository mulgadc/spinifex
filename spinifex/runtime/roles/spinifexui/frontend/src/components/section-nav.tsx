import { Link, type LinkProps } from "@tanstack/react-router"
import type { ReactNode } from "react"

const BASE = "-mb-px border-b-2 px-3 py-2 text-sm font-medium transition-colors"
const ACTIVE = { className: "border-primary text-foreground" }

const INACTIVE = {
  className: "border-transparent text-muted-foreground hover:text-foreground",
}

// A strip of links to sibling pages, such as a bucket's Objects and
// Properties. Each tab is a route, so it has an address and Back works.
export function SectionNav({
  label,
  children,
}: {
  label: string
  children: ReactNode
}) {
  return (
    <nav aria-label={label} className="mb-6 flex gap-1 border-b">
      {children}
    </nav>
  )
}

interface SectionNavLinkProps extends Omit<LinkProps, "children"> {
  children: string
}

// Active on its route and on every route below it.
export function SectionNavLink({
  children,
  ...linkProps
}: SectionNavLinkProps) {
  return (
    <Link
      activeOptions={{ exact: false }}
      activeProps={ACTIVE}
      className={BASE}
      inactiveProps={INACTIVE}
      {...linkProps}
    >
      {children}
    </Link>
  )
}
