package utils

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackgroundPool_ExecutePanicRecoveryAndDrain(t *testing.T) {
	pool := &backgroundPool{
		workers:   4,
		queueSize: 32,
	}

	var ran int32
	for i := 0; i < 10; i++ {
		idx := i
		ok := pool.submit(func(ctx context.Context) {
			if idx == 3 {
				panic("simulated panic")
			}
			time.Sleep(10 * time.Millisecond)
			atomic.AddInt32(&ran, 1)
		})
		if !ok {
			t.Fatalf("submit %d returned false", idx)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool.shutdown(ctx)

	if got := atomic.LoadInt32(&ran); got != 9 {
		t.Fatalf("ran = %d, want 9 (1 panicked, 9 completed during graceful drain)", got)
	}

	// Late submissions after shutdown must return false safely without panicking
	if pool.submit(func(ctx context.Context) {}) {
		t.Fatalf("expected submit after shutdown to return false")
	}
}

func TestBackgroundPool_DropsGracefullyWhenQueueFull(t *testing.T) {
	pool := &backgroundPool{
		workers:   1,
		queueSize: 2,
	}

	blockWorker := make(chan struct{})
	startedWorker := make(chan struct{})
	var once sync.Once

	// Occupy the single worker
	if !pool.submit(func(ctx context.Context) {
		once.Do(func() { close(startedWorker) })
		<-blockWorker
	}) {
		t.Fatal("initial submit failed")
	}
	<-startedWorker

	// Fill queue capacity (2)
	if !pool.submit(func(ctx context.Context) {}) {
		t.Fatal("queued task 1 should succeed")
	}
	if !pool.submit(func(ctx context.Context) {}) {
		t.Fatal("queued task 2 should succeed")
	}
	// Next task exceeds capacity and must drop without blocking
	if pool.submit(func(ctx context.Context) {}) {
		t.Fatal("expected full queue to drop task and return false")
	}

	close(blockWorker)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool.shutdown(ctx)
}

func TestBackgroundPool_ShutdownRespectsContextTimeout(t *testing.T) {
	pool := &backgroundPool{
		workers:   1,
		queueSize: 4,
	}

	taskStarted := make(chan struct{})
	taskCanceled := make(chan struct{})
	releaseTask := make(chan struct{})

	pool.submit(func(ctx context.Context) {
		close(taskStarted)
		<-ctx.Done()
		close(taskCanceled)
		<-releaseTask
	})
	<-taskStarted

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	pool.shutdown(shortCtx)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("shutdown blocked past context timeout (%v)", elapsed)
	}

	select {
	case <-taskCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected shutdown deadline to cancel worker context")
	}
	close(releaseTask)
}
