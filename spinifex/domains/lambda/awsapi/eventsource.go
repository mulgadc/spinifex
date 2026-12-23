package awsapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// MappingStore is what the handlers need of the event-source mapping store.
type MappingStore interface {
	Create(ctx context.Context, m eventsource.Mapping) error
	Get(ctx context.Context, uuid string) (eventsource.Mapping, uint64, error)
	List(ctx context.Context) ([]eventsource.Entry, error)
	Page(ctx context.Context, after uint64, maxItems int, match func(eventsource.Mapping) bool) ([]eventsource.Entry, uint64, error)
	Update(ctx context.Context, m eventsource.Mapping, revision uint64) (uint64, error)
}

var _ MappingStore = (*eventsource.Store)(nil)

// SourceChecker reads an SQS queue's visibility timeout as the function's
// execution role, so a queue the role cannot read is refused at create.
type SourceChecker interface {
	QueueVisibilityTimeout(ctx context.Context, rec function.Record, queueARN string) (int64, error)
}

// Batch size bounds for an SQS standard queue without a batching window.
const (
	defaultBatchSize = 10
	maxBatchSize     = 10
)

// mappingCreateFields are the CreateEventSourceMapping members this build
// accepts; every other member is refused rather than ignored.
var mappingCreateFields = map[string]bool{
	"FunctionName": true, "EventSourceArn": true, "BatchSize": true, "Enabled": true,
	"MaximumBatchingWindowInSeconds": true, "FunctionResponseTypes": true,
}

var mappingUUIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func mappingNotFound() error {
	return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "The resource you requested does not exist.")
}

// mappingARN is the IAM resource of one mapping, or "*" for a malformed UUID.
func mappingARN(region, accountID, uuid string) string {
	if region == "" || accountID == "" || !mappingUUIDRE.MatchString(uuid) {
		return "*"
	}
	return fmt.Sprintf("arn:aws:lambda:%s:%s:event-source-mapping:%s", region, accountID, uuid)
}

type mappingCreate struct {
	FunctionName, QueueARN  string
	BatchSize               int64
	ReportBatchItemFailures bool
}

// decodeMappingCreate reads the body strictly and refuses every option this
// build does not implement.
func decodeMappingCreate(body []byte) (*mappingCreate, error) {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		return nil, invalid("The request body could not be parsed as JSON.")
	}
	for k := range raw {
		if !mappingCreateFields[k] {
			return nil, unsupported(k)
		}
	}
	var in struct {
		FunctionName                   *string   `json:"FunctionName"`
		EventSourceArn                 *string   `json:"EventSourceArn"`
		BatchSize                      *int64    `json:"BatchSize"`
		Enabled                        *bool     `json:"Enabled"`
		MaximumBatchingWindowInSeconds *int64    `json:"MaximumBatchingWindowInSeconds"`
		FunctionResponseTypes          []*string `json:"FunctionResponseTypes"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, invalid("The request body could not be parsed as JSON.")
	}
	if in.FunctionName == nil || *in.FunctionName == "" {
		return nil, invalid("1 validation error detected: Value null at 'functionName' failed to satisfy constraint: Member must not be null")
	}
	if in.EventSourceArn == nil || *in.EventSourceArn == "" {
		return nil, invalid("Unrecognized event source, must be kinesis, dynamodb stream or sqs.")
	}
	if in.Enabled != nil && !*in.Enabled {
		return nil, unsupported("Enabled false")
	}
	if in.MaximumBatchingWindowInSeconds != nil && *in.MaximumBatchingWindowInSeconds != 0 {
		return nil, unsupported("MaximumBatchingWindowInSeconds")
	}
	m := &mappingCreate{FunctionName: *in.FunctionName, QueueARN: *in.EventSourceArn, BatchSize: defaultBatchSize}
	switch {
	case len(in.FunctionResponseTypes) > 1:
		return nil, invalid("FunctionResponseTypes must have at most one value.")
	case len(in.FunctionResponseTypes) == 1:
		if aws.StringValue(in.FunctionResponseTypes[0]) != lambda.FunctionResponseTypeReportBatchItemFailures {
			return nil, invalid("FunctionResponseTypes must be %s.", lambda.FunctionResponseTypeReportBatchItemFailures)
		}
		m.ReportBatchItemFailures = true
	}
	if in.BatchSize != nil {
		if *in.BatchSize < 1 || *in.BatchSize > maxBatchSize {
			return nil, invalid("BatchSize must be between 1 and %d for an SQS queue without a batching window.", maxBatchSize)
		}
		m.BatchSize = *in.BatchSize
	}
	return m, nil
}

// decodeMappingUpdate reads the one UpdateEventSourceMapping member this build
// implements, an explicit JSON Boolean Enabled, and refuses every other member.
func decodeMappingUpdate(body []byte) (bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return false, invalid("The request body could not be parsed as JSON.")
	}
	for k := range raw {
		if k != "Enabled" {
			return false, unsupported(k)
		}
	}
	switch v, ok := raw["Enabled"]; {
	case !ok:
		return false, invalid("Enabled is required: this build updates only the mapping state.")
	case bytes.Equal(v, []byte("true")):
		return true, nil
	case bytes.Equal(v, []byte("false")):
		return false, nil
	default:
		return false, invalid("Enabled must be true or false.")
	}
}

// checkQueueARN refuses anything but a standard SQS queue in the caller's
// own account and Region.
func checkQueueARN(region, accountID, queueARN string) error {
	parts := strings.Split(queueARN, ":")
	if len(parts) != 6 || parts[0] != "arn" || parts[1] != "aws" {
		return invalid("Unrecognized event source, must be kinesis, dynamodb stream or sqs.")
	}
	if parts[2] != "sqs" {
		return unsupported("an event source other than SQS")
	}
	if parts[3] != region || parts[4] != accountID {
		return unsupported("a queue in another account or Region")
	}
	if parts[5] == "" {
		return invalid("Unrecognized event source, must be kinesis, dynamodb stream or sqs.")
	}
	if strings.HasSuffix(parts[5], ".fifo") {
		return unsupported("a FIFO queue")
	}
	return nil
}

// mappingUUID derives one UUID per account, Region, function and queue, so the
// keyed create itself refuses a duplicate with no inventory scan or second record.
func mappingUUID(accountID, region, function, queueARN string) string {
	b := sha256.Sum256([]byte(accountID + "\x00" + region + "\x00" + function + "\x00" + queueARN))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func mappingShape(m eventsource.Mapping, state string) *lambda.EventSourceMappingConfiguration {
	out := &lambda.EventSourceMappingConfiguration{
		UUID:                           aws.String(m.UUID),
		BatchSize:                      aws.Int64(m.BatchSize),
		MaximumBatchingWindowInSeconds: aws.Int64(0),
		EventSourceArn:                 aws.String(m.EventSourceARN),
		FunctionArn:                    aws.String(m.FunctionARN),
		LastModified:                   aws.Time(m.LastModified),
		State:                          aws.String(state),
		StateTransitionReason:          aws.String(m.StateTransitionReason),
	}
	if m.ReportsBatchItemFailures() {
		out.FunctionResponseTypes = aws.StringSlice([]string{lambda.FunctionResponseTypeReportBatchItemFailures})
	}
	return out
}

func (d Deps) mappings(ctx context.Context) (MappingStore, error) {
	if d.Mappings == nil {
		return nil, serviceError("event-source mappings are unavailable")
	}
	return d.Mappings(ctx)
}

// checkMappingSource resolves the function and reads the queue as its
// execution role; a queue that hides a message for less than the function
// timeout is refused.
func (d Deps) checkMappingSource(ctx context.Context, c *call, name, queueARN string) error {
	rec, _, err := d.Meta.Get(ctx, c.AccountID, c.Region, name)
	if errors.Is(err, function.ErrNotFound) {
		return notFound(c.Region, c.AccountID, name)
	}
	if err != nil {
		return err
	}
	if d.Sources == nil {
		return serviceError("event-source mappings are unavailable")
	}
	visibility, err := d.Sources.QueueVisibilityTimeout(ctx, rec, queueARN)
	if err != nil {
		return err
	}
	if rec.Timeout > visibility {
		return invalid("Queue visibility timeout: %d seconds is less than Function timeout: %d seconds", visibility, rec.Timeout)
	}
	return nil
}

// createEventSourceMapping resolves the function, reads the queue as its
// execution role, and records an Enabled mapping its poller picks up.
func (d Deps) createEventSourceMapping(ctx context.Context, c *call) (reply, error) {
	in, err := decodeMappingCreate(c.Body)
	if err != nil {
		return reply{}, err
	}
	if err := checkQueueARN(c.Region, c.AccountID, in.QueueARN); err != nil {
		return reply{}, err
	}
	name, q, err := resolveFunctionName(c.Region, c.AccountID, in.FunctionName)
	if err != nil {
		return reply{}, err
	}
	if q != "" {
		return reply{}, unsupported("a qualified FunctionName")
	}
	if err := d.checkMappingSource(ctx, c, name, in.QueueARN); err != nil {
		return reply{}, err
	}
	store, err := d.mappings(ctx)
	if err != nil {
		return reply{}, err
	}
	uuid := mappingUUID(c.AccountID, c.Region, name, in.QueueARN)
	format := eventsource.FormatVersion
	if in.ReportBatchItemFailures {
		format = eventsource.FormatPartialBatch
	}
	m := eventsource.Mapping{
		FormatVersion: format, UUID: uuid, AccountID: c.AccountID, Region: c.Region,
		FunctionName: name, FunctionARN: arn.FormatLambdaFunction(c.Region, c.AccountID, name),
		EventSourceARN: in.QueueARN, BatchSize: in.BatchSize, State: eventsource.StateEnabled,
		StateTransitionReason: eventsource.ReasonUserInitiated, LastModified: time.Now().UTC().Truncate(time.Millisecond),
	}
	if err := store.Create(ctx, m); err != nil {
		if errors.Is(err, eventsource.ErrConflict) {
			return reply{}, awserrors.Errorf(awserrors.ErrorResourceConflictException,
				"An event source mapping with SQS arn (\" %s \") and function (\" %s \") already exists. Please update or delete the existing mapping with UUID %s",
				in.QueueARN, name, uuid)
		}
		return reply{}, err
	}
	return reply{Status: http.StatusAccepted, Body: mappingShape(m, "Creating")}, nil
}

// ownMapping reads a mapping of the caller's account and Region.
func (d Deps) ownMapping(ctx context.Context, c *call) (MappingStore, eventsource.Mapping, uint64, error) {
	if !mappingUUIDRE.MatchString(c.Params[0]) {
		return nil, eventsource.Mapping{}, 0, mappingNotFound()
	}
	store, err := d.mappings(ctx)
	if err != nil {
		return nil, eventsource.Mapping{}, 0, err
	}
	m, rev, err := store.Get(ctx, c.Params[0])
	if errors.Is(err, eventsource.ErrNotFound) || (err == nil && (m.AccountID != c.AccountID || m.Region != c.Region)) {
		return nil, eventsource.Mapping{}, 0, mappingNotFound()
	}
	return store, m, rev, err
}

func (d Deps) getEventSourceMapping(ctx context.Context, c *call) (reply, error) {
	_, m, _, err := d.ownMapping(ctx, c)
	if err != nil {
		return reply{}, err
	}
	return reply{Status: http.StatusOK, Body: mappingShape(m, m.State)}, nil
}

func mappingInUse(op, state string) error {
	return awserrors.Errorf(awserrors.ErrorLambdaResourceInUse,
		"Cannot %s the event source mapping because it is in use. Its state is %s.", op, state)
}

// mappingTransition returns the state an update to enabled records and the
// state its response reports. A pending stop or delete refuses a change.
func mappingTransition(state string, enabled bool) (next, shown string, err error) {
	switch {
	case state == eventsource.StateEnabled && !enabled:
		return eventsource.StateDisabling, eventsource.StateDisabling, nil
	case state == eventsource.StateDisabled && enabled:
		return eventsource.StateEnabled, "Enabling", nil
	case state == eventsource.StateEnabled, state == eventsource.StateDisabled,
		state == eventsource.StateDisabling && !enabled:
		return state, state, nil
	case state == eventsource.StateDisabling, state == eventsource.StateDeleting:
		return "", "", mappingInUse("update", state)
	}
	return "", "", serviceError("the mapping is in an unknown state")
}

// updateEventSourceMapping pauses or resumes a mapping under the same UUID.
// Every accepted request, a repeat included, passes the source check first;
// a repeat writes nothing.
func (d Deps) updateEventSourceMapping(ctx context.Context, c *call) (reply, error) {
	for range 3 {
		store, m, rev, err := d.ownMapping(ctx, c)
		if err != nil {
			return reply{}, err
		}
		next, shown, err := mappingTransition(m.State, c.MappingEnabled)
		if err != nil {
			return reply{}, err
		}
		if err := d.checkMappingSource(ctx, c, m.FunctionName, m.EventSourceARN); err != nil {
			return reply{}, err
		}
		if next == m.State {
			return reply{Status: http.StatusAccepted, Body: mappingShape(m, shown)}, nil
		}
		m.State = next
		m.StateTransitionReason = eventsource.ReasonUserInitiated
		m.LastModified = time.Now().UTC().Truncate(time.Millisecond)
		_, err = store.Update(ctx, m, rev)
		if errors.Is(err, eventsource.ErrConflict) {
			continue
		}
		if err != nil {
			return reply{}, err
		}
		return reply{Status: http.StatusAccepted, Body: mappingShape(m, shown)}, nil
	}
	return reply{}, serviceError("the mapping changed concurrently; retry the request")
}

// deleteEventSourceMapping records Deleting and returns; the poller stops its
// worker and only then removes the record. A pending stop refuses the delete.
func (d Deps) deleteEventSourceMapping(ctx context.Context, c *call) (reply, error) {
	for range 3 {
		store, m, rev, err := d.ownMapping(ctx, c)
		if err != nil {
			return reply{}, err
		}
		switch m.State {
		case eventsource.StateDeleting:
			return reply{Status: http.StatusAccepted, Body: mappingShape(m, m.State)}, nil
		case eventsource.StateDisabling:
			return reply{}, mappingInUse("delete", m.State)
		}
		m.State = eventsource.StateDeleting
		m.StateTransitionReason = eventsource.ReasonUserInitiated
		m.LastModified = time.Now().UTC().Truncate(time.Millisecond)
		_, err = store.Update(ctx, m, rev)
		if errors.Is(err, eventsource.ErrConflict) {
			continue
		}
		if err != nil {
			return reply{}, err
		}
		return reply{Status: http.StatusAccepted, Body: mappingShape(m, m.State)}, nil
	}
	return reply{}, serviceError("the mapping changed concurrently; retry the request")
}

// mappingCursor is the decoded marker: the last stream sequence a page
// examined, bound to the action, account, Region and filters it was issued for.
type mappingCursor struct {
	Version      int    `json:"v"`
	Action       string `json:"o"`
	AccountID    string `json:"a"`
	Region       string `json:"r"`
	FunctionName string `json:"f,omitempty"`
	SourceARN    string `json:"e,omitempty"`
	After        uint64 `json:"s"`
}

var sourceARNRE = regexp.MustCompile(`^arn:(aws[a-zA-Z0-9-]*):([a-zA-Z0-9\-])+:([a-z]{2}(-gov)?-[a-z]+-\d{1})?:(\d{12})?:(.*)$`)

// listEventSourceMappings pages the caller's mappings in store order, and
// refuses an EventSourceArn that create refuses. Pages hold at most
// eventsource.MaxPage mappings and may be short or empty while a NextMarker remains.
func (d Deps) listEventSourceMappings(ctx context.Context, c *call) (reply, error) {
	cur := mappingCursor{Version: 1, Action: "ListEventSourceMappings", AccountID: c.AccountID, Region: c.Region}
	if v, ok, err := singleQuery(c, "FunctionName", "functionName"); err != nil {
		return reply{}, err
	} else if ok {
		name, q, err := resolveFunctionName(c.Region, c.AccountID, v)
		if err != nil {
			return reply{}, err
		}
		cur.FunctionName = name
		if q != "" {
			cur.FunctionName = name + ":" + q
		}
	}
	if v, ok, err := singleQuery(c, "EventSourceArn", "eventSourceArn"); err != nil {
		return reply{}, err
	} else if ok {
		if !sourceARNRE.MatchString(v) {
			return reply{}, invalid("1 validation error detected: Value '%s' at 'eventSourceArn' failed to satisfy constraint: Member must satisfy regular expression pattern: arn:(aws[a-zA-Z0-9-]*):([a-zA-Z0-9\\-])+:([a-z]{2}(-gov)?-[a-z]+-\\d{1})?:(\\d{12})?:(.*)", v)
		}
		if err := checkQueueARN(c.Region, c.AccountID, v); err != nil {
			return reply{}, err
		}
		cur.SourceARN = v
	}
	maxItems := 100
	if v, ok, err := singleQuery(c, "MaxItems", "maxItems"); err != nil {
		return reply{}, err
	} else if ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxListItems {
			return reply{}, invalid("MaxItems must be between 1 and %d", maxListItems)
		}
		maxItems = n
	}
	maxItems = min(maxItems, eventsource.MaxPage)
	marker, _, err := singleQuery(c, "Marker", "marker")
	if err != nil {
		return reply{}, err
	}
	if marker != "" {
		if cur.After, err = decodeMappingCursor(marker, cur); err != nil {
			return reply{}, err
		}
	}
	store, err := d.mappings(ctx)
	if err != nil {
		return reply{}, err
	}
	match := func(m eventsource.Mapping) bool {
		return m.AccountID == c.AccountID && m.Region == c.Region &&
			(cur.FunctionName == "" || m.FunctionName == cur.FunctionName) &&
			(cur.SourceARN == "" || m.EventSourceARN == cur.SourceARN)
	}
	page, next, err := store.Page(ctx, cur.After, maxItems, match)
	if err != nil {
		slog.ErrorContext(ctx, "Lambda: list event-source mappings failed", "err", err)
		return reply{}, serviceError("the event-source mappings could not be listed; retry the request")
	}
	out := &lambda.ListEventSourceMappingsOutput{EventSourceMappings: make([]*lambda.EventSourceMappingConfiguration, 0, len(page))}
	for _, e := range page {
		out.EventSourceMappings = append(out.EventSourceMappings, mappingShape(e.Mapping, e.Mapping.State))
	}
	if next != 0 {
		cur.After = next
		data, err := json.Marshal(cur)
		if err != nil {
			return reply{}, err
		}
		out.NextMarker = aws.String(base64.RawURLEncoding.EncodeToString(data))
	}
	return reply{Status: http.StatusOK, Body: out}, nil
}

// decodeMappingCursor returns the marker's sequence; a marker issued for
// another action, account, Region or filter is refused.
func decodeMappingCursor(marker string, want mappingCursor) (uint64, error) {
	bad := invalid("Invalid marker: %s", marker)
	data, err := base64.RawURLEncoding.DecodeString(marker)
	if err != nil {
		return 0, bad
	}
	var got mappingCursor
	if err := json.Unmarshal(data, &got); err != nil || got.After == 0 {
		return 0, bad
	}
	after := got.After
	got.After = 0
	if got != want {
		return 0, bad
	}
	return after, nil
}
