//test:in-package — drives the unexported record builder, worker state and forwarder tap

package guestmetadata

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testQLogENI = &eniFacts{
	eniID:      "eni-0a1b2c3d4e5f60718",
	accountID:  "111122223333",
	instanceID: "i-0123456789abcdef0",
	vpcID:      "vpc-0fedcba9876543210",
}

var testQLogTime = time.Date(2026, 12, 26, 3, 4, 5, 678_000_000, time.UTC)

func packMsg(t *testing.T, m *dns.Msg) []byte {
	t.Helper()
	b, err := m.Pack()
	require.NoError(t, err)
	return b
}

// queryAndAnswer packs an A query for name and a reply with the given rcode and
// A answers.
func queryAndAnswer(t *testing.T, id uint16, name string, rcode int, ips ...string) ([]byte, []byte) {
	t.Helper()
	q := new(dns.Msg)
	q.SetQuestion(name, dns.TypeA)
	q.Id = id
	r := new(dns.Msg)
	r.SetRcode(q, rcode)
	for _, ip := range ips {
		rr, err := dns.NewRR(name + " 60 IN A " + ip)
		require.NoError(t, err)
		r.Answer = append(r.Answer, rr)
	}
	return packMsg(t, q), packMsg(t, r)
}

func testQLogInput(query, resp []byte) queryRecordInput {
	return queryRecordInput{
		at:        testQLogTime,
		query:     query,
		resp:      resp,
		eni:       testQLogENI,
		src:       &net.UDPAddr{IP: net.IPv4(10, 0, 1, 5), Port: 49332},
		transport: queryLogTransportUDP,
	}
}

// recordJSON marshals rec and returns it as a generic map, as a reader of the
// log sees it.
func recordJSON(t *testing.T, rec queryLogRecord) map[string]any {
	t.Helper()
	b, err := json.Marshal(rec)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestQueryLogRecord_AWSFormat(t *testing.T) {
	t.Parallel()
	q, r := queryAndAnswer(t, 0x1234, "rx.unmineable.com.", dns.RcodeSuccess, "203.0.113.9", "203.0.113.10")
	got := recordJSON(t, buildQueryLogRecord(testQLogInput(q, r), "ap-southeast-2"))

	srcids, ok := got["srcids"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, testQLogENI.eniID, srcids["eni"], "srcids.eni is the Spinifex extension naming the guest ENI")
	delete(srcids, "eni")

	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{
		"version": "1.100000",
		"account_id": "111122223333",
		"region": "ap-southeast-2",
		"vpc_id": "vpc-0fedcba9876543210",
		"query_timestamp": "2026-12-26T03:04:05.678Z",
		"query_name": "rx.unmineable.com.",
		"query_type": "A",
		"query_class": "IN",
		"rcode": "NOERROR",
		"answers": [
			{"Rdata": "203.0.113.9", "Type": "A", "Class": "IN"},
			{"Rdata": "203.0.113.10", "Type": "A", "Class": "IN"}
		],
		"srcaddr": "10.0.1.5",
		"srcport": "49332",
		"transport": "UDP",
		"srcids": {"instance": "i-0123456789abcdef0"}
	}`), &want))
	assert.Equal(t, want, got)
}

func TestQueryLogRecord_NXDOMAIN(t *testing.T) {
	t.Parallel()
	q, r := queryAndAnswer(t, 7, "no-such-name.example.", dns.RcodeNameError)
	got := recordJSON(t, buildQueryLogRecord(testQLogInput(q, r), "us-east-1"))
	assert.Equal(t, "NXDOMAIN", got["rcode"])
	assert.Equal(t, []any{}, got["answers"], "answers must be an empty list, not null")
	assert.Equal(t, "no-such-name.example.", got["query_name"])
}

func TestQueryLogRecord_MalformedAnswer(t *testing.T) {
	t.Parallel()
	q, r := queryAndAnswer(t, 9, "cut.example.", dns.RcodeSuccess, "192.0.2.1")
	rec := buildQueryLogRecord(testQLogInput(q, r[:len(r)-3]), "us-east-1")
	assert.Equal(t, "NOERROR", rec.Rcode, "rcode comes from the header when the body does not parse")
	assert.Empty(t, rec.Answers)
	assert.NotNil(t, rec.Answers)
	assert.Equal(t, "cut.example.", rec.QueryName)

	rec = buildQueryLogRecord(testQLogInput([]byte{1, 2}, []byte{3}), "us-east-1")
	assert.Empty(t, rec.QueryName)
	assert.Empty(t, rec.Rcode)
}

func TestQueryLogger_OfferDropsWhenFull(t *testing.T) {
	t.Parallel()
	l := NewQueryLogger(&fakeQLogStore{}, "node1", "us-east-1")
	for range queryLogQueueSize + 5 {
		l.Offer(queryRecordInput{})
	}
	assert.Equal(t, uint64(5), l.dropped.Load())
	assert.Len(t, l.ch, queryLogQueueSize)
}

// fakeQLogStore records puts; fail decides, per call, whether a put fails.
type fakeQLogStore struct {
	mu     sync.Mutex
	calls  int
	fail   func(call int) bool
	puts   []*s3.PutObjectInput
	got    chan struct{}
	bodies [][]byte
}

var _ QueryLogStore = (*fakeQLogStore)(nil)

func (s *fakeQLogStore) PutObject(_ context.Context, in *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.fail != nil && s.fail(s.calls) {
		return nil, errors.New("store unavailable")
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	s.puts = append(s.puts, in)
	s.bodies = append(s.bodies, body)
	if s.got != nil {
		s.got <- struct{}{}
	}
	return &s3.PutObjectOutput{}, nil
}

func (s *fakeQLogStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.puts))
	for _, p := range s.puts {
		keys = append(keys, aws.StringValue(p.Key))
	}
	return keys
}

// manualLogger is a logger whose clock the test moves.
func manualLogger(store QueryLogStore) (*QueryLogger, *time.Time) {
	l := NewQueryLogger(store, "node1", "us-east-1")
	cur := testQLogTime
	l.now = func() time.Time { return cur }
	return l, &cur
}

func testRecordInput(t *testing.T, name string) queryRecordInput {
	t.Helper()
	q, r := queryAndAnswer(t, 1, name, dns.RcodeSuccess, "192.0.2.1")
	return testQLogInput(q, r)
}

func TestQueryLogger_FlushesAtTimeLimit(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	l, cur := manualLogger(store)
	ctx := context.Background()

	l.accept(ctx, testRecordInput(t, "a.example."))
	assert.Equal(t, testQLogTime.Add(queryLogFlushEvery), l.nextDeadline())
	*cur = testQLogTime.Add(30 * time.Second)
	l.accept(ctx, testRecordInput(t, "b.example."))
	assert.Equal(t, testQLogTime.Add(queryLogFlushEvery), l.nextDeadline(), "the limit counts from the first record")

	*cur = testQLogTime.Add(queryLogFlushEvery - time.Millisecond)
	l.tick(ctx)
	assert.Empty(t, store.keys())

	*cur = testQLogTime.Add(queryLogFlushEvery)
	l.tick(ctx)
	require.Len(t, store.keys(), 1)
	assert.True(t, l.nextDeadline().IsZero(), "nothing waits, so no timer is armed")
	assert.Equal(t, 2, countLines(t, store.bodies[0]))
}

func TestQueryLogger_FlushesAtSizeLimit(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	l, _ := manualLogger(store)
	l.maxBytes = 2048
	ctx := context.Background()

	n := 0
	for ; n < 100_000 && len(store.keys()) == 0; n++ {
		l.accept(ctx, testRecordInput(t, "host"+string(rune('a'+n%26))+".example."))
	}
	require.Len(t, store.keys(), 1, "the batch must be written when it reaches the size limit, with no time passed")
	assert.Equal(t, n, countLines(t, store.bodies[0]))
	assert.GreaterOrEqual(t, len(store.bodies[0]), 2048)
}

func TestQueryLogger_KeepsTwoFailedBatchesDropsThird(t *testing.T) {
	t.Parallel()
	failing := true
	store := &fakeQLogStore{}
	store.fail = func(int) bool { return failing }
	l, cur := manualLogger(store)
	ctx := context.Background()

	for i := range 3 {
		l.accept(ctx, testRecordInput(t, "a.example."))
		*cur = l.nextDeadline()
		l.tick(ctx)
		assert.Len(t, l.waiting, min(i+1, queryLogMaxWaiting))
	}
	assert.Equal(t, uint64(1), l.droppedBatches.Load())
	assert.Equal(t, uint64(3), l.failedPuts.Load())
	require.False(t, l.nextDeadline().IsZero(), "the timer stays armed while batches wait")

	failing = false
	*cur = l.nextDeadline()
	l.tick(ctx)
	keys := store.keys()
	require.Len(t, keys, 2)
	assert.Regexp(t, `-2\.log\.gz$`, keys[0], "the oldest batch is the one dropped")
	assert.Regexp(t, `-3\.log\.gz$`, keys[1])
	assert.Empty(t, l.waiting)
}

func TestQueryLogger_RetriesFailedBatchWithNoNewQueries(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	store.fail = func(call int) bool { return call == 1 }
	l, cur := manualLogger(store)
	ctx := context.Background()

	l.accept(ctx, testRecordInput(t, "a.example."))
	*cur = l.nextDeadline()
	l.tick(ctx)
	assert.Empty(t, store.keys())
	require.False(t, l.nextDeadline().IsZero(), "a failed batch keeps the timer armed")
	require.Len(t, l.waiting, 1)
	key := l.waiting[0].key

	*cur = l.nextDeadline()
	l.tick(ctx)
	assert.Equal(t, []string{key}, store.keys(), "the batch is written on the next tick with no new queries, under its first key")
}

// A batch that the final flush cannot write is counted as lost, not hidden.
func TestQueryLogger_ShutdownCountsUndeliveredBatches(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{fail: func(int) bool { return true }}
	l := NewQueryLogger(store, "node1", "us-east-1")
	l.Offer(testRecordInput(t, "a.example."))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.Run(ctx)
	st := l.Stats()
	assert.Equal(t, uint64(1), st.DroppedBatches)
	assert.Equal(t, uint64(1), st.FailedPuts)
	assert.Zero(t, st.WaitingBatches)
}

// The Run loop arms its timer for a failed batch: a store that fails once
// receives the batch without another query.
func TestQueryLogger_RunRetriesOnTimer(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{got: make(chan struct{}, 1)}
	store.fail = func(call int) bool { return call == 1 }
	l := NewQueryLogger(store, "node1", "us-east-1")
	l.flushEvery = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()

	l.Offer(testRecordInput(t, "a.example."))
	select {
	case <-store.got:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed batch was not retried")
	}
	cancel()
	<-done
	assert.Equal(t, uint64(1), l.failedPuts.Load())
	assert.Equal(t, uint64(1), l.batches.Load())
}

func TestQueryLogger_ShutdownWritesQueuedRecords(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	l := NewQueryLogger(store, "node1", "us-east-1")
	for range 3 {
		l.Offer(testRecordInput(t, "a.example."))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.Run(ctx)
	require.Len(t, store.bodies, 1)
	assert.Equal(t, 3, countLines(t, store.bodies[0]))
}

func TestQueryLogger_ObjectIsGzipNDJSONUnderKey(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	l, cur := manualLogger(store)
	ctx := context.Background()
	l.accept(ctx, testRecordInput(t, "a.example."))
	l.accept(ctx, testRecordInput(t, "b.example."))
	*cur = l.nextDeadline()
	l.tick(ctx)

	require.Len(t, store.puts, 1)
	put := store.puts[0]
	assert.Equal(t, "predastore", aws.StringValue(put.Bucket))
	assert.Equal(t, "gzip", aws.StringValue(put.ContentEncoding))
	assert.Regexp(t, `^dns-querylogs/system/2026/12/26/03/node1-1798254245-[0-9a-f]{16}-1\.log\.gz$`, aws.StringValue(put.Key))
	assert.Contains(t, aws.StringValue(put.Key), "-"+l.run+"-")

	zr, err := gzip.NewReader(bytes.NewReader(store.bodies[0]))
	require.NoError(t, err)
	sc := bufio.NewScanner(zr)
	var names []string
	for sc.Scan() {
		var rec queryLogRecord
		require.NoError(t, json.Unmarshal(sc.Bytes(), &rec))
		names = append(names, rec.QueryName)
	}
	require.NoError(t, sc.Err())
	assert.Equal(t, []string{"a.example.", "b.example."}, names)
}

// Two loggers, as before and after a vpcd restart, never write the same key
// for a first batch in the same second.
func TestQueryLogger_KeysDifferAcrossRestart(t *testing.T) {
	t.Parallel()
	store := &fakeQLogStore{}
	ctx := context.Background()
	for range 2 {
		l, cur := manualLogger(store)
		l.accept(ctx, testRecordInput(t, "a.example."))
		*cur = l.nextDeadline()
		l.tick(ctx)
	}
	keys := store.keys()
	require.Len(t, keys, 2)
	assert.NotEqual(t, keys[0], keys[1])
}

func countLines(t *testing.T, gz []byte) int {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	raw, err := io.ReadAll(zr)
	require.NoError(t, err)
	return bytes.Count(raw, []byte{'\n'})
}

// recordingOffer collects offered queries.
type recordingOffer struct{ got chan queryRecordInput }

func (r *recordingOffer) Offer(in queryRecordInput) { r.got <- in }

func (r *recordingOffer) SkipQuery() {}

func TestDNSForwarder_UDPOffersAnsweredQuery(t *testing.T) {
	t.Parallel()
	const answerDelay = 300 * time.Millisecond
	backend := fakeUDPUpstream(t, delayed(answerDelay, markedResponse('Q')))
	f := newDNSForwarder([]string{backend})
	rec := &recordingOffer{got: make(chan queryRecordInput, 1)}
	f.qlog = rec

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, testQLogENI)
	defer func() { _ = pc.Close() }()

	sent := time.Now()
	resp := udpQuery(t, pc.LocalAddr().String(), testDNSQuery)
	in := <-rec.got
	assert.WithinRange(t, in.at, sent, sent.Add(answerDelay/2), "query_timestamp is when the shim received the query, not the answer time")
	assert.Equal(t, testDNSQuery, in.query)
	assert.Equal(t, resp, in.resp)
	assert.Same(t, testQLogENI, in.eni)
	assert.Equal(t, queryLogTransportUDP, in.transport)
}

// With logging off the forwarder holds a nil offer and still answers.
func TestDNSForwarder_NilQueryLogAnswers(t *testing.T) {
	t.Parallel()
	backend := fakeUDPUpstream(t, markedResponse('N'))
	f := newDNSForwarder([]string{backend})
	require.Nil(t, f.qlog)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveUDP(pc, testQLogENI)
	defer func() { _ = pc.Close() }()
	resp := udpQuery(t, pc.LocalAddr().String(), testDNSQuery)
	assert.Equal(t, byte('N'), resp[len(resp)-1])
}

func TestDNSForwarder_TCPLogsEachQueryOnOneConnection(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	const answerDelay = 300 * time.Millisecond
	srv := &dns.Server{Listener: ln, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		time.Sleep(answerDelay)
		m := new(dns.Msg)
		m.SetReply(r)
		ip := map[string]string{"one.example.": "192.0.2.1", "two.example.": "192.0.2.2"}[r.Question[0].Name]
		rr, _ := dns.NewRR(r.Question[0].Name + " 60 IN A " + ip)
		m.Answer = []dns.RR{rr}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })

	f := newDNSForwarder([]string{ln.Addr().String()})
	rec := &recordingOffer{got: make(chan queryRecordInput, 2)}
	f.qlog = rec
	shimLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go f.serveTCP(shimLn, testQLogENI)
	defer func() { _ = shimLn.Close() }()

	conn, err := net.Dial("tcp", shimLn.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	q1, _ := queryAndAnswer(t, 101, "one.example.", dns.RcodeSuccess)
	q2, _ := queryAndAnswer(t, 102, "two.example.", dns.RcodeSuccess)
	var stream []byte
	for _, q := range [][]byte{q1, q2} {
		stream = binary.BigEndian.AppendUint16(stream, uint16(len(q)))
		stream = append(stream, q...)
	}
	// Split mid-frame so the tee must join reads into whole messages.
	sent := time.Now()
	_, err = conn.Write(stream[:5])
	require.NoError(t, err)
	_, err = conn.Write(stream[5:])
	require.NoError(t, err)
	for range 2 {
		var hdr [2]byte
		_, err = io.ReadFull(conn, hdr[:])
		require.NoError(t, err)
		_, err = io.ReadFull(conn, make([]byte, binary.BigEndian.Uint16(hdr[:])))
		require.NoError(t, err)
	}

	got := map[string]string{}
	for range 2 {
		in := <-rec.got
		assert.Equal(t, queryLogTransportTCP, in.transport)
		assert.WithinRange(t, in.at, sent, sent.Add(answerDelay/2), "query_timestamp is when the query frame completed")
		r := buildQueryLogRecord(in, "us-east-1")
		assert.Equal(t, "TCP", r.Transport)
		require.Len(t, r.Answers, 1)
		got[r.QueryName] = r.Answers[0].Rdata
	}
	assert.Equal(t, map[string]string{"one.example.": "192.0.2.1", "two.example.": "192.0.2.2"}, got)
}

func TestDNSFrameReader_CapsPendingQueries(t *testing.T) {
	t.Parallel()
	f := newDNSForwarder(nil)
	f.maxInFlight = 2
	qlog := NewQueryLogger(&fakeQLogStore{}, "node1", "us-east-1")
	f.qlog = qlog
	tee := newTCPQueryTee(f, testQLogENI, nil)
	for _, id := range []uint16{1, 2, 3, 4} {
		q, _ := queryAndAnswer(t, id, "a.example.", dns.RcodeSuccess)
		tee.query(q)
	}
	assert.Len(t, tee.pending, 2)
	assert.Equal(t, uint64(2), qlog.Stats().TCPUntracked, "each query past the cap is counted")
	_, r3 := queryAndAnswer(t, 3, "a.example.", dns.RcodeSuccess)
	tee.answer(r3)
	assert.Empty(t, qlog.ch, "a query past the cap has no record")
	_, r1 := queryAndAnswer(t, 1, "a.example.", dns.RcodeSuccess)
	tee.answer(r1)
	assert.Len(t, qlog.ch, 1)
	assert.Len(t, tee.pending, 1)
}

// instantReply answers each upstream write before the write returns, as a
// backend on the same host can.
type instantReply struct {
	tee   *tcpQueryTee
	reply []byte
}

func (w *instantReply) Write(p []byte) (int, error) {
	w.tee.answer(w.reply)
	return len(p), nil
}

func TestTCPQueryTee_LogsAReplyThatArrivesBeforeTheWriteReturns(t *testing.T) {
	t.Parallel()
	rec := &recordingOffer{got: make(chan queryRecordInput, 1)}
	f := newDNSForwarder(nil)
	f.qlog = rec
	tee := newTCPQueryTee(f, &eniFacts{eniID: "eni-1"}, &net.TCPAddr{IP: net.IPv4(172, 31, 0, 4), Port: 5353})

	q := new(dns.Msg)
	q.SetQuestion("fast.example.", dns.TypeA)
	q.Id = 7
	qb, err := q.Pack()
	require.NoError(t, err)
	r := new(dns.Msg)
	r.SetReply(q)
	rb, err := r.Pack()
	require.NoError(t, err)

	w, _ := tee.writers(&instantReply{tee: tee, reply: rb}, io.Discard)
	_, err = w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(qb))), qb...))
	require.NoError(t, err)

	select {
	case got := <-rec.got:
		assert.Equal(t, queryLogTransportTCP, got.transport)
		assert.Equal(t, qb, got.query)
	default:
		t.Fatal("the answered TCP query was not logged")
	}
}
