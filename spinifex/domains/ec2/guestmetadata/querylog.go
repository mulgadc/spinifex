package guestmetadata

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/miekg/dns"
)

// Query log limits. The queue and the two waiting batches bound the memory
// vpcd uses for logging; the answer path never waits on any of them.
const (
	queryLogQueueSize      = 8192
	queryLogMaxBatchBytes  = 4 << 20
	queryLogFlushEvery     = 60 * time.Second
	queryLogStatsEvery     = 5 * time.Minute
	queryLogShutdownLimit  = 5 * time.Second
	queryLogPutTimeout     = 30 * time.Second
	queryLogMaxWaiting     = 2
	queryLogBucket         = "predastore"
	queryLogPrefix         = "dns-querylogs/system/"
	queryLogRecordVersion  = "1.100000"
	queryLogTransportUDP   = "UDP"
	queryLogTransportTCP   = "TCP"
	queryLogTimestampStyle = "2006-01-02T15:04:05.000Z"
)

// QueryLogStore is the object store slice the query logger writes batches to.
type QueryLogStore interface {
	PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error)
}

// queryOffer receives one answered guest query. Offer must never block.
// SkipQuery counts a query the shim could not pair with its answer.
type queryOffer interface {
	Offer(in queryRecordInput)
	SkipQuery()
}

var _ queryOffer = (*QueryLogger)(nil)

// queryRecordInput is one answered query as the shim saw it. query and resp
// belong to the logger once offered.
type queryRecordInput struct {
	at        time.Time
	query     []byte
	resp      []byte
	eni       *eniFacts
	src       net.Addr
	transport string
}

// queryLogAnswer is one answer RR in the AWS Route 53 Resolver record.
type queryLogAnswer struct {
	Rdata string `json:"Rdata"`
	Type  string `json:"Type"`
	Class string `json:"Class"`
}

// queryLogSrcIDs names the querying guest. ENI is a Spinifex field; AWS
// documents only instance and resolver endpoint fields here.
type queryLogSrcIDs struct {
	Instance string `json:"instance,omitempty"`
	ENI      string `json:"eni,omitempty"`
}

// queryLogRecord is one line of the log, in the AWS Route 53 Resolver query
// log format.
type queryLogRecord struct {
	Version        string           `json:"version"`
	AccountID      string           `json:"account_id"`
	Region         string           `json:"region"`
	VPCID          string           `json:"vpc_id"`
	QueryTimestamp string           `json:"query_timestamp"`
	QueryName      string           `json:"query_name"`
	QueryType      string           `json:"query_type"`
	QueryClass     string           `json:"query_class"`
	Rcode          string           `json:"rcode"`
	Answers        []queryLogAnswer `json:"answers"`
	SrcAddr        string           `json:"srcaddr"`
	SrcPort        string           `json:"srcport"`
	Transport      string           `json:"transport"`
	SrcIDs         queryLogSrcIDs   `json:"srcids"`
}

// buildQueryLogRecord turns one query and its answer into a record. A message
// that does not parse gives empty fields, never a panic.
func buildQueryLogRecord(in queryRecordInput, region string) queryLogRecord {
	rec := queryLogRecord{
		Version:        queryLogRecordVersion,
		Region:         region,
		QueryTimestamp: in.at.UTC().Format(queryLogTimestampStyle),
		Answers:        []queryLogAnswer{},
		Transport:      in.transport,
	}
	if in.eni != nil {
		rec.AccountID = in.eni.accountID
		rec.VPCID = in.eni.vpcID
		rec.SrcIDs = queryLogSrcIDs{Instance: in.eni.instanceID, ENI: in.eni.eniID}
	}
	if in.src != nil {
		if host, port, err := net.SplitHostPort(in.src.String()); err == nil {
			rec.SrcAddr, rec.SrcPort = host, port
		}
	}

	var q dns.Msg
	if err := q.Unpack(in.query); err == nil && len(q.Question) > 0 {
		setQuestion(&rec, q.Question[0])
	}
	var r dns.Msg
	if err := r.Unpack(in.resp); err != nil {
		if len(in.resp) >= 12 {
			rec.Rcode = dns.RcodeToString[int(in.resp[3]&0x0F)]
		}
		return rec
	}
	rec.Rcode = dns.RcodeToString[r.Rcode]
	if rec.QueryName == "" && len(r.Question) > 0 {
		setQuestion(&rec, r.Question[0])
	}
	for _, rr := range r.Answer {
		h := rr.Header()
		rec.Answers = append(rec.Answers, queryLogAnswer{
			Rdata: strings.TrimPrefix(rr.String(), h.String()),
			Type:  dns.Type(h.Rrtype).String(),
			Class: dns.Class(h.Class).String(),
		})
	}
	return rec
}

func setQuestion(rec *queryLogRecord, q dns.Question) {
	rec.QueryName = dns.Fqdn(q.Name)
	rec.QueryType = dns.Type(q.Qtype).String()
	rec.QueryClass = dns.Class(q.Qclass).String()
}

// queryLogBatch is one gzipped NDJSON object, open or waiting to be written.
type queryLogBatch struct {
	buf   bytes.Buffer
	gz    *gzip.Writer
	first time.Time
	key   string
}

// QueryLogger writes the system-wide VPC resolver query log to the system
// bucket. Offer is the only call on the answer path; one worker goroutine,
// started by Run, does the parsing, compression and writes.
type QueryLogger struct {
	ch     chan queryRecordInput
	store  QueryLogStore
	node   string
	region string
	now    func() time.Time

	maxBytes   int
	flushEvery time.Duration
	statsEvery time.Duration

	dropped        atomic.Uint64
	untracked      atomic.Uint64
	records        atomic.Uint64
	batches        atomic.Uint64
	failedPuts     atomic.Uint64
	droppedBatches atomic.Uint64

	// Worker state; mu lets tests read it while the worker runs.
	mu       sync.Mutex
	open     *queryLogBatch
	waiting  []*queryLogBatch
	deadline time.Time
	seq      uint64
	// run makes keys unique across logger restarts in the same second.
	run string
}

// NewQueryLogger returns a logger that writes under node's key prefix with
// records stamped with region. Call Run to start writing.
func NewQueryLogger(store QueryLogStore, node, region string) *QueryLogger {
	return &QueryLogger{
		ch:         make(chan queryRecordInput, queryLogQueueSize),
		store:      store,
		node:       node,
		region:     region,
		now:        time.Now,
		maxBytes:   queryLogMaxBatchBytes,
		flushEvery: queryLogFlushEvery,
		statsEvery: queryLogStatsEvery,
		run:        newQueryLogRunID(),
	}
}

// newQueryLogRunID returns 8 random bytes as hex.
func newQueryLogRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// QueryLogStats are the logger's loss and delivery counters since start.
type QueryLogStats struct {
	Records        uint64
	Dropped        uint64
	TCPUntracked   uint64
	Batches        uint64
	FailedPuts     uint64
	DroppedBatches uint64
	WaitingBatches int
}

// Stats returns the current counters.
func (l *QueryLogger) Stats() QueryLogStats {
	l.mu.Lock()
	waiting := len(l.waiting)
	l.mu.Unlock()
	return QueryLogStats{
		Records:        l.records.Load(),
		Dropped:        l.dropped.Load(),
		TCPUntracked:   l.untracked.Load(),
		Batches:        l.batches.Load(),
		FailedPuts:     l.failedPuts.Load(),
		DroppedBatches: l.droppedBatches.Load(),
		WaitingBatches: waiting,
	}
}

// SkipQuery counts a TCP query past the pending limit of its session.
func (l *QueryLogger) SkipQuery() {
	l.untracked.Add(1)
}

// Offer queues one answered query. A full queue drops it and counts the drop.
func (l *QueryLogger) Offer(in queryRecordInput) {
	select {
	case l.ch <- in:
	default:
		l.dropped.Add(1)
	}
}

// Run writes queued records until ctx is done, then writes what remains
// within queryLogShutdownLimit.
func (l *QueryLogger) Run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var armed time.Time
	stats := time.NewTicker(l.statsEvery)
	defer stats.Stop()
	for {
		if d := l.nextDeadline(); !d.Equal(armed) {
			armed = d
			timer.Stop()
			if !d.IsZero() {
				timer.Reset(max(d.Sub(l.now()), 0))
			}
		}
		select {
		case in := <-l.ch:
			l.accept(ctx, in)
		case <-timer.C:
			armed = time.Time{}
			l.tick(ctx)
		case <-stats.C:
			l.logStats()
		case <-ctx.Done():
			l.shutdown()
			return
		}
	}
}

func (l *QueryLogger) nextDeadline() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.deadline
}

// accept adds one record to the open batch and writes the batch when its
// compressed size reaches maxBytes.
func (l *QueryLogger) accept(ctx context.Context, in queryRecordInput) {
	line, err := json.Marshal(buildQueryLogRecord(in, l.region))
	if err != nil {
		l.dropped.Add(1)
		return
	}
	now := l.now()
	l.mu.Lock()
	if l.open == nil {
		b := &queryLogBatch{first: now}
		b.gz = gzip.NewWriter(&b.buf)
		l.open = b
		if l.deadline.IsZero() {
			l.deadline = now.Add(l.flushEvery)
		}
	}
	_, _ = l.open.gz.Write(append(line, '\n'))
	full := l.open.buf.Len() >= l.maxBytes
	l.mu.Unlock()
	l.records.Add(1)
	if full {
		l.flush(ctx, now)
	}
}

// tick writes the open batch and retries waiting ones once the deadline passes.
func (l *QueryLogger) tick(ctx context.Context) {
	now := l.now()
	l.mu.Lock()
	due := !l.deadline.IsZero() && !now.Before(l.deadline)
	l.mu.Unlock()
	if due {
		l.flush(ctx, now)
	}
}

// flush seals the open batch and writes every waiting batch, oldest first. A
// failed write keeps the batch and the deadline, so it is retried with no new
// queries; past queryLogMaxWaiting the oldest batch is dropped.
func (l *QueryLogger) flush(ctx context.Context, now time.Time) {
	l.mu.Lock()
	if l.open != nil {
		b := l.open
		l.open = nil
		_ = b.gz.Close()
		l.seq++
		t := b.first.UTC()
		b.key = fmt.Sprintf("%s%s/%s-%d-%s-%d.log.gz", queryLogPrefix, t.Format("2006/01/02/15"), l.node, t.Unix(), l.run, l.seq)
		l.waiting = append(l.waiting, b)
	}
	waiting := l.waiting
	l.mu.Unlock()

	sent := 0
	for _, b := range waiting {
		if err := l.put(ctx, b); err != nil {
			l.failedPuts.Add(1)
			slog.Debug("DNS query log write failed, keeping the batch", "key", b.key, "err", err)
			break
		}
		l.batches.Add(1)
		sent++
	}

	l.mu.Lock()
	l.waiting = l.waiting[sent:]
	for len(l.waiting) > queryLogMaxWaiting {
		slog.Warn("DNS query log batch dropped after failed writes", "key", l.waiting[0].key)
		l.waiting = l.waiting[1:]
		l.droppedBatches.Add(1)
	}
	switch {
	case len(l.waiting) > 0:
		l.deadline = now.Add(l.flushEvery)
	case l.open != nil:
		l.deadline = l.open.first.Add(l.flushEvery)
	default:
		l.deadline = time.Time{}
	}
	l.mu.Unlock()
}

func (l *QueryLogger) put(ctx context.Context, b *queryLogBatch) error {
	ctx, cancel := context.WithTimeout(ctx, queryLogPutTimeout)
	defer cancel()
	_, err := l.store.PutObject(ctx, &s3.PutObjectInput{
		Bucket:          aws.String(queryLogBucket),
		Key:             aws.String(b.key),
		Body:            bytes.NewReader(b.buf.Bytes()),
		ContentType:     aws.String("application/x-ndjson"),
		ContentEncoding: aws.String("gzip"),
	})
	return err
}

// shutdown writes the queued records and every waiting batch, bounded by
// queryLogShutdownLimit so a dead store cannot hold vpcd's exit.
func (l *QueryLogger) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), queryLogShutdownLimit)
	defer cancel()
	for drained := false; !drained; {
		select {
		case in := <-l.ch:
			l.accept(ctx, in)
		default:
			drained = true
		}
	}
	l.flush(ctx, l.now())
	l.mu.Lock()
	lost := l.waiting
	l.waiting = nil
	l.mu.Unlock()
	for _, b := range lost {
		slog.Warn("DNS query log batch lost at shutdown", "key", b.key)
	}
	l.droppedBatches.Add(uint64(len(lost)))
	l.logStats()
}

// logStats reports the counters, so loss is visible to the operator.
func (l *QueryLogger) logStats() {
	st := l.Stats()
	slog.Info("DNS query log",
		"records", st.Records,
		"dropped", st.Dropped,
		"tcp_untracked", st.TCPUntracked,
		"batches", st.Batches,
		"failed_puts", st.FailedPuts,
		"dropped_batches", st.DroppedBatches,
		"waiting_batches", st.WaitingBatches)
}
