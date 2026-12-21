//go:build lambdatestlink

//test:in-package — the poller's acknowledgement path and its report parser
// are unexported test-link internals.
package awsgw

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/aws/aws-sdk-go/service/sqs/sqsiface"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/stretchr/testify/require"
)

func partialMapping() eventsource.Mapping {
	m := esmMapping("u1")
	m.FormatVersion = eventsource.FormatPartialBatch
	return m
}

// processOnce runs one received batch through process and returns the deleted
// receipts, the number of delete requests and process's result.
func processOnce(t *testing.T, m eventsource.Mapping, inv *esmInvokes, msgs []*sqs.Message) ([]string, int, error) {
	t.Helper()
	q := &esmQueue{}
	r, _, _ := newTestESM(t, q, inv)
	err := r.process(context.Background(), m, func() (sqsiface.SQSAPI, error) { return q, nil }, "url", msgs)
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.deleted...), q.deletes, err
}

func reported(payload string) *esmInvokes {
	return &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST", Payload: []byte(payload)}}
}

// Verifies: ADR-0009:S16
func TestESM_PartialBatchDeletesOnlyUnreportedMessages(t *testing.T) {
	three := func() []*sqs.Message { return []*sqs.Message{msg("m1", "a"), msg("m2", "b"), msg("m3", "c")} }
	mixed := `{"batchItemFailures":[{"itemIdentifier":"m2"}]}`
	cases := []struct {
		name    string
		payload string
		deleted []string
	}{
		{"mixed", mixed, []string{"rh-m1", "rh-m3"}},
		{"repeated id is one failure", `{"batchItemFailures":[{"itemIdentifier":"m2"},{"itemIdentifier":"m2"}]}`, []string{"rh-m1", "rh-m3"}},
		{"empty payload", ``, []string{"rh-m1", "rh-m2", "rh-m3"}},
		{"null payload", `null`, []string{"rh-m1", "rh-m2", "rh-m3"}},
		{"padded null payload", " \t\r\nnull \t\r\n", []string{"rh-m1", "rh-m2", "rh-m3"}},
		{"padded mixed", " \t\r\n" + mixed + " \t\r\n", []string{"rh-m1", "rh-m3"}},
		{"empty object", `{}`, []string{"rh-m1", "rh-m2", "rh-m3"}},
		{"empty list", `{"batchItemFailures":[]}`, []string{"rh-m1", "rh-m2", "rh-m3"}},
		{"null list", `{"batchItemFailures":null}`, []string{"rh-m1", "rh-m2", "rh-m3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := reported(tc.payload)
			deleted, calls, err := processOnce(t, partialMapping(), inv, three())
			require.NoError(t, err, "a valid report does not back off")
			require.Equal(t, tc.deleted, deleted)
			require.Equal(t, 1, calls)
		})
	}

	t.Run("flag off acknowledges the whole event", func(t *testing.T) {
		deleted, _, err := processOnce(t, esmMapping("u1"), reported(mixed), three())
		require.NoError(t, err)
		require.Equal(t, []string{"rh-m1", "rh-m2", "rh-m3"}, deleted)
	})

	t.Run("all failed sends no delete", func(t *testing.T) {
		all := `{"batchItemFailures":[{"itemIdentifier":"m1"},{"itemIdentifier":"m2"},{"itemIdentifier":"m3"}]}`
		deleted, calls, err := processOnce(t, partialMapping(), reported(all), three())
		require.NoError(t, err)
		require.Empty(t, deleted)
		require.Zero(t, calls)
	})

	t.Run("function error keeps every message and backs off", func(t *testing.T) {
		inv := &esmInvokes{result: awsapi.SyncResult{ExecutedVersion: "$LATEST", FunctionError: "Unhandled", Payload: []byte(mixed)}}
		deleted, calls, err := processOnce(t, partialMapping(), inv, three())
		require.Error(t, err)
		require.Empty(t, deleted)
		require.Zero(t, calls)
	})
}

// Verifies: ADR-0009:S16
func TestESM_InvalidPartialBatchReportDeletesNothing(t *testing.T) {
	two := func() []*sqs.Message { return []*sqs.Message{msg("Ab", "a"), msg("m2", "b")} }
	cases := map[string]string{
		"malformed json":            `{"batchItemFailures":[`,
		"whitespace only":           " \t\r\n",
		"form feed alone":           "\f",
		"form feed before null":     "\fnull",
		"nbsp before null":          "\u00a0null",
		"not an object":             `[]`,
		"string":                    `"ok"`,
		"list not an array":         `{"batchItemFailures":{}}`,
		"item not an object":        `{"batchItemFailures":["Ab"]}`,
		"identifier case differs":   `{"batchItemFailures":[{"itemIdentifier":"ab"}]}`,
		"valid then wrong key":      `{"batchItemFailures":[{"itemIdentifier":"Ab"},{"itemidentifier":"m2"}]}`,
		"missing identifier":        `{"batchItemFailures":[{}]}`,
		"null identifier":           `{"batchItemFailures":[{"itemIdentifier":null}]}`,
		"empty identifier":          `{"batchItemFailures":[{"itemIdentifier":""}]}`,
		"numeric identifier":        `{"batchItemFailures":[{"itemIdentifier":1}]}`,
		"unknown identifier":        `{"batchItemFailures":[{"itemIdentifier":"m9"}]}`,
		"extra item field":          `{"batchItemFailures":[{"itemIdentifier":"Ab","reason":"x"}]}`,
		"extra top-level field":     `{"batchItemFailures":[{"itemIdentifier":"Ab"}],"status":"x"}`,
		"only an unknown field":     `{"status":"x"}`,
		"repeated list member":      `{"batchItemFailures":[],"batchItemFailures":[{"itemIdentifier":"Ab"}]}`,
		"repeated identifier field": `{"batchItemFailures":[{"itemIdentifier":"Ab","itemIdentifier":"m2"}]}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			deleted, calls, err := processOnce(t, partialMapping(), reported(payload), two())
			require.NoError(t, err, "an invalid report keeps the messages without backing off")
			require.Empty(t, deleted)
			require.Zero(t, calls)
		})
	}

	t.Run("empty message id and empty identifier", func(t *testing.T) {
		msgs := []*sqs.Message{msg("", "a"), msg("m2", "b")}
		deleted, calls, err := processOnce(t, partialMapping(), reported(`{"batchItemFailures":[{"itemIdentifier":""}]}`), msgs)
		require.NoError(t, err)
		require.Empty(t, deleted)
		require.Zero(t, calls)
	})
}

// A report naming a message of a sibling split event is invalid for its own
// event; the sibling still finishes on its own valid report.
//
// Verifies: ADR-0009:S16
func TestESM_PartialBatchReportIsScopedToItsSplitEvent(t *testing.T) {
	body := strings.Repeat(`"`, 1024*1024) // each byte encodes as two
	m := partialMapping()
	m.BatchSize = 4
	msgs := []*sqs.Message{msg("a", body), msg("b", body), msg("c", body), msg("d", body)}
	events, oversized := splitEvents(m, msgs)
	require.Empty(t, oversized)
	require.Len(t, events, 2)
	ids := func(ev esmEvent) []string {
		var out []string
		for _, rec := range ev.Messages {
			out = append(out, aws.StringValue(rec.MessageId))
		}
		return out
	}
	require.Equal(t, []string{"a", "b"}, ids(events[0]))
	require.Equal(t, []string{"c", "d"}, ids(events[1]))

	inv := &esmInvokes{respond: func(payload string) awsapi.SyncResult {
		report := `{"batchItemFailures":[{"itemIdentifier":"d"}]}`
		if strings.Contains(payload, `"messageId":"a"`) {
			report = `{"batchItemFailures":[{"itemIdentifier":"c"}]}` // c is in the second event
		}
		return awsapi.SyncResult{ExecutedVersion: "$LATEST", Payload: []byte(report)}
	}}
	deleted, calls, err := processOnce(t, m, inv, msgs)
	require.NoError(t, err)
	require.Equal(t, 2, inv.count(), "the invalid first report does not stop the second event")
	require.Equal(t, []string{"rh-c"}, deleted)
	require.Equal(t, 1, calls)
}
