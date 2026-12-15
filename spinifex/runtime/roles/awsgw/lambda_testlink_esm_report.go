//go:build lambdatestlink

package awsgw

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sqs"
)

var errBatchReport = errors.New("invalid partial batch response")

// batchItemFailures reads one event's ReportBatchItemFailures response. Empty or
// null responses and failure lists report none; any other shape, unknown or
// repeated field, or identifier outside the event makes the report invalid.
func batchItemFailures(payload []byte, msgs []*sqs.Message) (map[string]bool, error) {
	failed := map[string]bool{}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
		return failed, nil
	}
	top, err := objectFields(payload)
	if err != nil {
		return nil, err
	}
	list, ok := top["batchItemFailures"]
	if len(top) > 1 || (len(top) == 1 && !ok) {
		return nil, errBatchReport
	}
	if !ok || bytes.Equal(list, []byte("null")) {
		return failed, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(list, &items); err != nil {
		return nil, errBatchReport
	}
	ids := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		ids[aws.StringValue(m.MessageId)] = true
	}
	for _, raw := range items {
		item, err := objectFields(raw)
		if err != nil {
			return nil, err
		}
		v, ok := item["itemIdentifier"]
		if !ok || len(item) != 1 {
			return nil, errBatchReport
		}
		var id string
		if bytes.Equal(v, []byte("null")) || json.Unmarshal(v, &id) != nil || id == "" || !ids[id] {
			return nil, errBatchReport
		}
		failed[id] = true
	}
	return failed, nil
}

// objectFields decodes one JSON object and refuses a repeated member name,
// which encoding/json would otherwise resolve silently.
func objectFields(raw []byte) (map[string]json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, errBatchReport
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errBatchReport
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, errBatchReport
		}
		k, _ := t.(string)
		if _, dup := out[k]; dup {
			return nil, errBatchReport
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errBatchReport
		}
		out[k] = v
	}
	return out, nil
}
