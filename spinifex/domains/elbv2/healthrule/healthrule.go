// Package healthrule holds the target health rules that every health checker
// of ELBv2 shares: the threshold decision and the success code matcher.
package healthrule

import (
	"fmt"
	"strconv"
	"strings"
)

// Target health states that the threshold decision reads and returns.
const (
	StateInitial   = "initial"
	StateHealthy   = "healthy"
	StateUnhealthy = "unhealthy"
)

// Thresholds used when a target group leaves them at zero.
const (
	DefaultHealthyThreshold   = 5
	DefaultUnhealthyThreshold = 2
)

// Counter tracks consecutive pass and fail counts for the threshold decision.
type Counter struct {
	Healthy   int64
	Unhealthy int64
}

// Record adds one check result and resets the opposite run.
func (c *Counter) Record(ok bool) {
	if ok {
		c.Healthy++
		c.Unhealthy = 0
		return
	}
	c.Unhealthy++
	c.Healthy = 0
}

// Evaluate applies threshold logic to determine a target's new state.
// From "initial", one healthy probe transitions to healthy (AWS fast-start);
// from "healthy"/"unhealthy", full threshold counts are required.
func Evaluate(current string, ctr *Counter, healthyThreshold, unhealthyThreshold int64) (string, string) {
	if healthyThreshold == 0 {
		healthyThreshold = DefaultHealthyThreshold
	}
	if unhealthyThreshold == 0 {
		unhealthyThreshold = DefaultUnhealthyThreshold
	}

	switch current {
	case StateInitial:
		if ctr.Healthy >= 1 {
			return StateHealthy, "Target is healthy"
		}
		if ctr.Unhealthy >= unhealthyThreshold {
			return StateUnhealthy, "Health check failed"
		}
		return current, "Target registration is in progress"

	case StateHealthy:
		if ctr.Unhealthy >= unhealthyThreshold {
			return StateUnhealthy, "Health check failed"
		}
		return current, "Target is healthy"

	case StateUnhealthy:
		if ctr.Healthy >= healthyThreshold {
			return StateHealthy, "Target is healthy"
		}
		return current, "Health check failed"

	default:
		return current, ""
	}
}

// Matcher holds the HTTP codes that count as a successful check.
type Matcher struct {
	ranges [][2]int
}

// ParseMatcher reads a success code list such as "200", "200,202" or
// "200-299". Each code is from 100 to 599.
func ParseMatcher(s string) (Matcher, error) {
	var m Matcher
	for part := range strings.SplitSeq(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		from, err := parseCode(lo)
		if err != nil {
			return Matcher{}, fmt.Errorf("matcher %q: %w", s, err)
		}
		to := from
		if isRange {
			if to, err = parseCode(hi); err != nil {
				return Matcher{}, fmt.Errorf("matcher %q: %w", s, err)
			}
			if to < from {
				return Matcher{}, fmt.Errorf("matcher %q: range %s is reversed", s, part)
			}
		}
		m.ranges = append(m.ranges, [2]int{from, to})
	}
	return m, nil
}

func parseCode(s string) (int, error) {
	c, err := strconv.Atoi(s)
	if err != nil || c < 100 || c > 599 {
		return 0, fmt.Errorf("code %q is not from 100 to 599", s)
	}
	return c, nil
}

// Match reports whether code is a success code.
func (m Matcher) Match(code int) bool {
	for _, r := range m.ranges {
		if code >= r[0] && code <= r[1] {
			return true
		}
	}
	return false
}
