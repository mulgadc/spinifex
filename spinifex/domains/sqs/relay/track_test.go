package relay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
)

var receiveOrders = message.ReceiveInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "orders"}

// awaitChange fails the test unless ch closes soon.
func awaitChange(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the tracker did not change")
	}
}

func changedNow(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// receive runs a tracked Receive in the background and returns its result.
func receive(ctx context.Context, r *Relay, tr *Tracker) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := r.Receive(WithTracker(ctx, tr), receiveOrders)
		done <- err
	}()
	return done
}

// Taken work stays open after its caller leaves and after a post from
// another identity; only the taker's post after running it settles it.
func TestTracker_TakenWorkSettlesOnlyOnTheTakersPost(t *testing.T) {
	r := &Relay{}
	present(r)
	tr := NewTracker()
	ctx, cancel := context.WithCancel(context.Background())
	done := receive(ctx, r, tr)
	w := takeOne(t, r, worker)
	if tr.Settled() {
		t.Fatal("taken work is settled before its result")
	}
	cancel()
	if err := <-done; !errors.Is(err, message.ErrUnavailable) {
		t.Fatalf("caller got %v", err)
	}
	if tr.Settled() {
		t.Fatal("a caller that left settled taken work")
	}
	successor := worker
	successor.Generation = 2
	if _, err := r.Complete(successor, w.ID, Result{Output: []byte("[]")}); !errors.Is(err, ErrNotTaker) {
		t.Fatalf("post by another identity = %v", err)
	}
	if tr.Settled() {
		t.Fatal("a post by another identity settled the work")
	}
	changed := tr.Changed()
	if out, err := r.Complete(worker, w.ID, Result{Output: []byte("[]")}); err != nil || out != CallerGone {
		t.Fatalf("post = %v, %v", out, err)
	}
	awaitChange(t, changed)
	if !tr.Settled() {
		t.Fatal("the taker's post did not settle the work")
	}
}

// Each delete of a batch under one tracker is admitted on its own, and the
// tracker settles only when the last delivered result settles.
func TestTracker_DeliveredDeletesSettleTogether(t *testing.T) {
	r := &Relay{}
	present(r)
	tr := NewTracker()
	ctx := WithTracker(context.Background(), tr)
	done := make(chan error, 2)
	for _, handle := range []string{"rh-1", "rh-2"} {
		go func() {
			done <- r.Delete(ctx, message.DeleteInput{
				Account: "123456789012", Region: "ap-southeast-2", Queue: "orders", ReceiptHandle: handle,
			})
		}()
	}
	first, second := takeOne(t, r, worker), takeOne(t, r, worker)
	if first.Op != OpDeleteMessage || second.Op != OpDeleteMessage || tr.Settled() {
		t.Fatalf("ops %s, %s settled %v before any result", first.Op, second.Op, tr.Settled())
	}
	if out, err := r.Complete(worker, first.ID, Result{Output: []byte("{}")}); err != nil || out != Delivered {
		t.Fatalf("first post = %v, %v", out, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("delete = %v", err)
	}
	if tr.Settled() {
		t.Fatal("the tracker settled with one delete still open")
	}
	if out, err := r.Complete(worker, second.ID, Result{Output: []byte("{}")}); err != nil || out != Delivered {
		t.Fatalf("second post = %v, %v", out, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("delete = %v", err)
	}
	if !tr.Settled() {
		t.Fatal("delivered deletes are not settled")
	}
}

// Work its caller abandons before any worker takes it is removed, which
// settles it, and no later poll hands it out.
func TestTracker_QueuedCancellationSettles(t *testing.T) {
	r := &Relay{}
	present(r)
	tr := NewTracker()
	admitted := tr.Changed()
	ctx, cancel := context.WithCancel(context.Background())
	done := receive(ctx, r, tr)
	awaitChange(t, admitted)
	if tr.Settled() {
		t.Fatal("queued work is settled")
	}
	cancel()
	if err := <-done; !errors.Is(err, message.ErrUnavailable) {
		t.Fatalf("caller got %v", err)
	}
	if !tr.Settled() {
		t.Fatal("removed work is not settled")
	}
	poll, stop := context.WithCancel(context.Background())
	stop()
	if got := r.Take(poll, worker, 1, 1<<20); len(got) != 0 {
		t.Fatalf("a poll took %d abandoned items", len(got))
	}
}

// A call refused before admission, and work the tracker does not follow,
// leave no open work.
func TestTracker_NoWorkAdmitted(t *testing.T) {
	tr := NewTracker()
	changed := tr.Changed()
	ctx := WithTracker(context.Background(), tr)

	refused := &Relay{Admit: func(context.Context) bool { return false }}
	present(refused)
	if _, err := refused.Receive(ctx, receiveOrders); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("receive while not admitted = %v", err)
	}
	if _, err := (&Relay{}).Receive(ctx, receiveOrders); !errors.Is(err, ErrNoWorker) {
		t.Fatalf("receive with no worker = %v", err)
	}

	r := &Relay{}
	present(r)
	go func() {
		_, _ = r.Send(ctx, message.SendInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "orders"})
	}()
	w := takeOne(t, r, worker)
	if w.Op != OpSendMessage {
		t.Fatalf("took %s", w.Op)
	}
	if changedNow(changed) || !tr.Settled() {
		t.Fatal("work outside receive and delete was tracked")
	}
	if _, err := r.Complete(worker, w.ID, Result{Output: []byte("null")}); err != nil {
		t.Fatal(err)
	}
}

// Taken work the relay forgets at retention expiry is lost: no later post
// can settle it.
func TestTracker_TakenExpiryIsLost(t *testing.T) {
	now := time.Now()
	r := &Relay{Now: func() time.Time { return now }, CallLimit: time.Second}
	present(r)
	tr := NewTracker()
	ctx, cancel := context.WithCancel(context.Background())
	done := receive(ctx, r, tr)
	w := takeOne(t, r, worker)
	cancel()
	<-done

	changed := tr.Changed()
	now = w.Deadline.Add(takenRetention + time.Minute)
	if _, err := r.Send(context.Background(), message.SendInput{}); err == nil {
		t.Fatal("a call with no present worker succeeded")
	}
	awaitChange(t, changed)
	if out, _ := r.Complete(worker, w.ID, Result{Output: []byte("[]")}); out != Unknown {
		t.Fatalf("post after expiry = %v", out)
	}
	if tr.Settled() {
		t.Fatal("expired taken work is settled")
	}
}

// A taker's delete result settles the work in every case. Only a result that
// does not prove the receipt's state, including a late one, marks it uncertain.
func TestTracker_DeleteResultUncertainty(t *testing.T) {
	cases := []struct {
		name      string
		res       Result
		late      bool
		uncertain bool
	}{
		{name: "acknowledged", res: Result{Output: []byte("{}")}},
		{name: "acknowledged after the caller left", res: Result{Output: []byte("{}")}, late: true},
		{name: "receipt refused", res: Result{Error: &WireError{Kind: "message.ReceiptInvalid"}}},
		{name: "queue gone", res: Result{Error: &WireError{Kind: "message.QueueDoesNotExist"}}},
		{name: "owner unavailable", res: Result{Error: &WireError{Kind: "message.Unavailable"}}, uncertain: true},
		{name: "owner unavailable after the caller left", res: Result{Error: &WireError{Kind: "message.Unavailable"}}, late: true, uncertain: true},
		{name: "worker fault", res: Result{Error: &WireError{Kind: "fault"}}, uncertain: true},
		{name: "unexpected output", res: Result{Output: []byte("[]")}, uncertain: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Relay{}
			present(r)
			tr := NewTracker()
			ctx, cancel := context.WithCancel(WithTracker(context.Background(), tr))
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- r.Delete(ctx, message.DeleteInput{Account: "123456789012", Region: "ap-southeast-2", Queue: "orders", ReceiptHandle: "rh-1"})
			}()
			w := takeOne(t, r, worker)
			if tc.late {
				cancel()
				<-done
			}
			if _, err := r.Complete(worker, w.ID, tc.res); err != nil {
				t.Fatal(err)
			}
			if !tc.late {
				<-done
			}
			if !tr.Settled() {
				t.Fatal("the taker's result did not settle the delete")
			}
			if tr.Uncertain() != tc.uncertain {
				t.Fatalf("uncertain = %v, want %v", tr.Uncertain(), tc.uncertain)
			}
		})
	}
}

// A receive error from its taker never marks the tracker uncertain.
func TestTracker_ReceiveErrorIsNotUncertain(t *testing.T) {
	r := &Relay{}
	present(r)
	tr := NewTracker()
	done := receive(context.Background(), r, tr)
	w := takeOne(t, r, worker)
	if _, err := r.Complete(worker, w.ID, Result{Error: &WireError{Kind: "message.Unavailable"}}); err != nil {
		t.Fatal(err)
	}
	<-done
	if !tr.Settled() || tr.Uncertain() {
		t.Fatalf("settled = %v, uncertain = %v", tr.Settled(), tr.Uncertain())
	}
}
