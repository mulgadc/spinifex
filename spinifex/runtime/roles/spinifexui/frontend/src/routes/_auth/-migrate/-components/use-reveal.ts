import { useEffect, useState } from "react"

const TICK_MS = 60

// A count that climbs to `total` over `durationMs` once `active` is true. It
// starts at `total` when the step was already finished on load.
export function useReveal(
  total: number,
  active: boolean,
  durationMs: number,
  finished: boolean,
): number {
  const [count, setCount] = useState(finished ? Infinity : 0)

  useEffect(() => {
    const step = Math.max(1, Math.round((total * TICK_MS) / durationMs))

    const timer = window.setInterval(() => {
      if (active) {
        setCount((n) => Math.min(total, n + step))
      }
    }, TICK_MS)

    return () => {
      window.clearInterval(timer)
    }
  }, [active, durationMs, total])

  return Math.min(count, total)
}
