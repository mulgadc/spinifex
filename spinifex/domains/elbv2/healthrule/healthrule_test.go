package healthrule

import "testing"

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name               string
		current            string
		ctr                Counter
		healthy, unhealthy int64
		want               string
	}{
		{"initial fast start", StateInitial, Counter{Healthy: 1}, 5, 2, StateHealthy},
		{"initial to unhealthy at threshold", StateInitial, Counter{Unhealthy: 2}, 5, 2, StateUnhealthy},
		{"initial below threshold", StateInitial, Counter{Unhealthy: 1}, 5, 2, StateInitial},
		{"healthy to unhealthy", StateHealthy, Counter{Unhealthy: 3}, 5, 3, StateUnhealthy},
		{"healthy below threshold", StateHealthy, Counter{Unhealthy: 2}, 5, 3, StateHealthy},
		{"unhealthy to healthy", StateUnhealthy, Counter{Healthy: 4}, 4, 2, StateHealthy},
		{"unhealthy below threshold", StateUnhealthy, Counter{Healthy: 3}, 4, 2, StateUnhealthy},
		{"unknown state unchanged", "draining", Counter{Healthy: 100}, 5, 2, "draining"},
		{"zero healthy threshold uses default", StateUnhealthy, Counter{Healthy: DefaultHealthyThreshold - 1}, 0, 0, StateUnhealthy},
		{"zero unhealthy threshold uses default", StateHealthy, Counter{Unhealthy: DefaultUnhealthyThreshold}, 0, 0, StateUnhealthy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctr := tc.ctr
			if got, _ := Evaluate(tc.current, &ctr, tc.healthy, tc.unhealthy); got != tc.want {
				t.Fatalf("Evaluate = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCounterRecordResetsTheOppositeRun(t *testing.T) {
	var c Counter
	c.Record(true)
	c.Record(true)
	c.Record(false)
	if c != (Counter{Unhealthy: 1}) {
		t.Fatalf("after pass, pass, fail: %+v", c)
	}
	c.Record(true)
	if c != (Counter{Healthy: 1}) {
		t.Fatalf("after fail, pass: %+v", c)
	}
}

func TestParseMatcher(t *testing.T) {
	cases := []struct {
		in       string
		match    []int
		mismatch []int
	}{
		{"200", []int{200}, []int{201, 199}},
		{"200,202", []int{200, 202}, []int{201}},
		{"200-399", []int{200, 302, 399}, []int{199, 400}},
		{"200-299,404", []int{250, 404}, []int{300, 403}},
	}
	for _, tc := range cases {
		m, err := ParseMatcher(tc.in)
		if err != nil {
			t.Fatalf("ParseMatcher(%q): %v", tc.in, err)
		}
		for _, c := range tc.match {
			if !m.Match(c) {
				t.Errorf("%q does not match %d", tc.in, c)
			}
		}
		for _, c := range tc.mismatch {
			if m.Match(c) {
				t.Errorf("%q matches %d", tc.in, c)
			}
		}
	}
}

func TestParseMatcherRefusesBadLists(t *testing.T) {
	for _, in := range []string{"", "abc", "99", "600", "300-200", "200,", "200-", "-200"} {
		if _, err := ParseMatcher(in); err == nil {
			t.Errorf("ParseMatcher(%q) accepted", in)
		}
	}
}
