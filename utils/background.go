package utils

import (
	"context"
	"log"
	"sync"
)

const (
	defaultBackgroundWorkers   = 16
	defaultBackgroundQueueSize = 512
)

type backgroundPool struct {
	mu        sync.RWMutex
	started   bool
	closed    bool
	workers   int
	queueSize int
	queue     chan func(context.Context)
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

var defaultBgPool = &backgroundPool{
	workers:   defaultBackgroundWorkers,
	queueSize: defaultBackgroundQueueSize,
}

func (p *backgroundPool) ensureStarted() {
	p.mu.RLock()
	ready := p.started || p.closed
	p.mu.RUnlock()
	if ready {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started || p.closed {
		return
	}

	workers := p.workers
	if workers <= 0 {
		workers = defaultBackgroundWorkers
	}
	qSize := p.queueSize
	if qSize <= 0 {
		qSize = defaultBackgroundQueueSize
	}

	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.queue = make(chan func(context.Context), qSize)
	p.started = true

	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go p.runWorker(p.ctx, p.queue)
	}
}

func (p *backgroundPool) runWorker(ctx context.Context, queue <-chan func(context.Context)) {
	defer p.wg.Done()
	for task := range queue {
		if task == nil {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[BackgroundPool][PANIC] recovered in background task: %v", r)
				}
			}()
			task(ctx)
		}()
	}
}

func (p *backgroundPool) submit(fn func(context.Context)) bool {
	if fn == nil {
		return false
	}
	p.ensureStarted()

	p.mu.RLock()
	if !p.started || p.closed || p.queue == nil {
		p.mu.RUnlock()
		return false
	}
	select {
	case p.queue <- fn:
		p.mu.RUnlock()
		return true
	default:
		qCap := cap(p.queue)
		p.mu.RUnlock()
		log.Printf("[BackgroundPool][WARN] task queue full (capacity=%d); dropping task", qCap)
		return false
	}
}

func (p *backgroundPool) shutdown(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if !p.started || p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	q := p.queue
	cancel := p.cancel
	p.mu.Unlock()

	close(q)

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
	case <-ctx.Done():
		if cancel != nil {
			cancel()
		}
	}
}

// SubmitBackgroundTask enqueues fn on the shared bounded worker pool.
// Returns false if fn is nil, the pool is shutting down, or the queue is full.
func SubmitBackgroundTask(fn func(context.Context)) bool {
	return defaultBgPool.submit(fn)
}

// ShutdownBackgroundTasks closes the background task queue, drains queued work,
// and waits until all workers exit or ctx expires.
func ShutdownBackgroundTasks(ctx context.Context) {
	defaultBgPool.shutdown(ctx)
}
