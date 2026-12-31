package scheduler

import (
	"context"
	"log/slog"
	"sync"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// What the scheduler keeps across a restart: each node's last ready model
// file (lastfile.go) and the measurements of script profiles (measure.go).
//
// Writes never wait on the database inside a step: the core only appends to
// an outbox (needOps); the runner hands it to needWriter after the step, and
// the writer's own goroutine does the database work. The writer's lock guards
// only its pending map and is never held across a database call.

// needOp is one queued store write; one field is set.
type needOp struct {
	lastFile *needstore.LastFile // for the LastFileStore
	measure  *measure.Row        // for the MeasureStore
}

// key is what the writer merges ops by.
func (op needOp) key() string {
	if op.measure != nil {
		return measureOpKey(op.measure.ID)
	}
	return "\x00lastfile\x00" + op.lastFile.Node
}

// takeNeedOps returns and clears the store outbox.
func (c *schedCore) takeNeedOps() []needOp {
	out := c.needOps
	c.needOps = nil
	return out
}

// applyLastFileOps writes the queued last model files in order. A failure
// only warns: the file stays known for this run.
func applyLastFileOps(st LastFileStore, ops []needOp, log *slog.Logger) {
	if st == nil {
		return
	}
	for _, op := range ops {
		if op.lastFile == nil {
			continue
		}
		if err := st.PutLastFile(*op.lastFile); err != nil && log != nil {
			log.Warn("a node's last model file was not saved; it is kept for this run only", "node", op.lastFile.Node, "err", err)
		}
	}
}

// needWriter writes the queued ops on its own goroutine. Ops for the same
// key are merged (the last one wins), so the queue never grows past one
// entry per key.
type needWriter struct {
	st  LastFileStore // nil: only measurements are written
	ms  MeasureStore  // measure.go; nil: measurements are kept for the run
	log *slog.Logger

	mu      sync.Mutex
	pending map[string]needOp
	order   []string

	wake   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
}

// start runs the writer. A failure loses only the batch flush had taken (the
// store keeps the last good figures and the core's are untouched); the
// writer runs again.
func (w *needWriter) start() {
	var ctx context.Context
	ctx, w.cancel = context.WithCancel(context.Background())
	supervise.Go(ctx, supervise.Spec{Name: "scheduler.needs", Policy: supervise.Restart, Done: func() { close(w.done) }},
		func(context.Context) { w.run() })
}

func newNeedWriter(st LastFileStore, log *slog.Logger) *needWriter {
	return &needWriter{st: st, log: log, pending: map[string]needOp{}, wake: make(chan struct{}, 1),
		stop: make(chan struct{}), done: make(chan struct{})}
}

// queue adds ops and wakes the writer. It never blocks on the database.
func (w *needWriter) queue(ops []needOp) {
	func() {
		w.mu.Lock()
		defer supervise.Unlocked("scheduler", w.mu.Unlock)
		for _, op := range ops {
			k := op.key()
			if _, ok := w.pending[k]; !ok {
				w.order = append(w.order, k)
			}
			w.pending[k] = op
		}
	}()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *needWriter) flush() {
	var ops []needOp
	func() {
		w.mu.Lock()
		defer supervise.Unlocked("scheduler", w.mu.Unlock)
		ops = make([]needOp, 0, len(w.order))
		for _, name := range w.order {
			ops = append(ops, w.pending[name])
		}
		supervise.Point("scheduler.needs_flush", w) // test hook, under w.mu
		w.pending, w.order = map[string]needOp{}, nil
	}()
	applyLastFileOps(w.st, ops, w.log)
	applyMeasureOps(w.ms, ops, w.log) // measure.go
}

// run writes until close; what is queued when close is called is written
// before run returns.
func (w *needWriter) run() {
	for {
		select {
		case <-w.wake:
			w.flush()
		case <-w.stop:
			w.flush()
			return
		}
	}
}

// close stops the writer after a last flush and waits for it.
func (w *needWriter) close() {
	close(w.stop)
	if w.cancel != nil {
		w.cancel() // a writer waiting to restart does not hold the stop up
	}
	<-w.done
}
