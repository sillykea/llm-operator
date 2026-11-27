package controller

import (
	"testing"
	"time"
)

func TestQueueDeduplicates(t *testing.T) {
	q := NewQueue()
	q.Add("a")
	q.Add("a")
	q.Add("b")
	if q.Len() != 2 {
		t.Fatalf("len %d, want 2", q.Len())
	}
	if k, _ := q.Get(); k != "a" {
		t.Fatalf("got %q, want FIFO order", k)
	}
}

func TestKeyAddedWhileProcessingRunsAgainAfter(t *testing.T) {
	q := NewQueue()
	q.Add("a")
	k, _ := q.Get()
	q.Add("a") // changed while a worker has it
	if q.Len() != 0 {
		t.Fatal("a key being processed must not be handed to a second worker")
	}
	q.Done(k)
	if q.Len() != 1 {
		t.Fatal("the change during processing was lost")
	}
}

func TestRetryBacksOffAndForgetResets(t *testing.T) {
	q := NewQueue()
	q.BaseDelay = time.Millisecond
	q.MaxDelay = 4 * time.Millisecond
	waits := []time.Duration{q.Retry("a"), q.Retry("a"), q.Retry("a"), q.Retry("a")}
	want := []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 4 * time.Millisecond}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("retry %d waited %v, want %v", i, waits[i], want[i])
		}
	}
	q.Forget("a")
	if d := q.Retry("a"); d != time.Millisecond {
		t.Errorf("after Forget: %v", d)
	}
	time.Sleep(20 * time.Millisecond)
	if q.Len() != 1 {
		t.Errorf("retries should coalesce into one queued key, got %d", q.Len())
	}
}

func TestShutDownReleasesWorkers(t *testing.T) {
	q := NewQueue()
	done := make(chan bool)
	go func() {
		_, ok := q.Get()
		done <- ok
	}()
	q.ShutDown()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("Get returned a key from an empty, shut down queue")
		}
	case <-time.After(time.Second):
		t.Fatal("Get still blocked after ShutDown")
	}
}
