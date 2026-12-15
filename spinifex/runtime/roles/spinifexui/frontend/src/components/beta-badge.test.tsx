import { render, screen } from "@testing-library/react"
import { describe, expect, it } from "vitest"

import { BetaBadge } from "./beta-badge"

describe("BetaBadge", () => {
  it("reads Beta in the caution tone and explains itself on hover", () => {
    render(<BetaBadge />)

    const badge = screen.getByTestId("beta-badge")

    expect(badge).toHaveTextContent("Beta")
    expect(badge).toHaveAttribute("title", expect.stringMatching(/beta/iu))
    expect(screen.getByText("Beta")).toHaveAttribute("data-tone", "caution")
  })
})
