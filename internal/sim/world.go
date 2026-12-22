// Package sim runs the production checkout code under seeded, repeatable
// concurrency and faults, and checks that money and stock stay correct.
//
// The order, inventory and payment services and the saga orchestrator are the
// same packages the servers run. PostgreSQL, Kafka, the network and the card
// processor are small models. Every goroutine hands control back to one
// scheduler at each database or network operation, and the scheduler picks who
// runs next from a seeded random source. The same seed always produces the
// same interleaving, so a failure found once can be replayed.
package sim

import (
	"context"
	"math/rand"
	"runtime"
	"time"
)

// Lanes are the participants shown in a trace.
const (
	laneClient    = "client"
	laneAPI       = "api"
	laneInventory = "inventory"
	lanePayment   = "payment"
	laneCard      = "card"
)

var workerLanes = []string{"worker1", "worker2"}

// Step is one line of a trace. From equals To for something that happens
// inside a single participant.
type Step struct {
	AtMS  int64  `json:"at"`
	Kind  string `json:"kind"` // call, reply, note, fault, violation
	From  string `json:"from"`
	To    string `json:"to"`
	Order string `json:"order,omitempty"`
	Text  string `json:"text"`
}

// proc is a goroutine that only runs while it holds the scheduler's baton.
type proc struct {
	lane    string
	order   string
	resume  chan struct{}
	waiting *proc // blocked until this child finishes
	done    bool
	crashed bool
	kill    bool
	noCrash bool
	err     error
}

type procKey struct{}

type world struct {
	rng    *rand.Rand
	opts   Options
	now    time.Time
	start  time.Time
	procs  []*proc
	yield  chan struct{}
	faults int // faults still allowed; bounded so every run can settle
	used   int
	steps  []Step
}

func newWorld(opts Options) *world {
	start := time.Unix(0, 0).UTC()
	rng := rand.New(rand.NewSource(opts.Seed))
	return &world{
		rng: rng, opts: opts, now: start, start: start,
		yield: make(chan struct{}), faults: rng.Intn(maxFaults + 1),
	}
}

func (w *world) record(kind, from, to, order, text string) {
	w.steps = append(w.steps, Step{
		AtMS: w.now.Sub(w.start).Milliseconds(), Kind: kind, From: from, To: to, Order: order, Text: text,
	})
}

// spawn starts fn as a process. It does not run until the scheduler picks it.
func (w *world) spawn(lane, order string, fn func(ctx context.Context) error) *proc {
	p := &proc{lane: lane, order: order, resume: make(chan struct{})}
	w.procs = append(w.procs, p)
	go func() {
		<-p.resume
		defer func() {
			// Also reached through runtime.Goexit when the process is killed.
			p.done = true
			w.yield <- struct{}{}
		}()
		if p.kill {
			return
		}
		p.err = fn(context.WithValue(context.Background(), procKey{}, p))
	}()
	return p
}

// park hands control to the scheduler and returns when this process is picked.
func (w *world) park(p *proc) {
	w.yield <- struct{}{}
	<-p.resume
	if p.kill {
		runtime.Goexit()
	}
}

// run lets one process execute until it parks or finishes.
func (w *world) run(p *proc) {
	p.resume <- struct{}{}
	<-w.yield
}

func current(ctx context.Context) *proc { return ctx.Value(procKey{}).(*proc) }

// fault rolls for a failure while the run still has faults to spend.
func (w *world) fault(probability float64) bool {
	if w.faults == 0 || w.rng.Float64() >= probability {
		return false
	}
	w.faults--
	w.used++
	return true
}

// db marks one atomic database operation: another process may run first, the
// process may be killed here, or the connection may drop before it executes.
func (w *world) db(ctx context.Context, what string) error {
	p := current(ctx)
	w.park(p)
	if w.fault(0.02) {
		w.record("fault", p.lane, p.lane, p.order, "database connection lost: "+what)
		return errConnection
	}
	return nil
}

// call models one HTTP request. The callee is a separate process, so it keeps
// running when the caller dies or stops waiting.
func (w *world) call(ctx context.Context, to, request string, handler func(ctx context.Context) (string, error)) error {
	p := current(ctx)
	w.park(p)
	w.record("call", p.lane, to, p.order, request)
	if w.fault(0.05) {
		w.record("fault", to, p.lane, p.order, "request lost, caller times out")
		return errTimeout
	}

	var reply string
	child := w.spawn(to, p.order, func(ctx context.Context) error {
		var err error
		reply, err = handler(ctx)
		return err
	})
	if w.fault(0.05) {
		w.park(p)
		w.record("fault", to, p.lane, p.order, "caller times out, request still running")
		return errTimeout
	}
	p.waiting = child
	w.park(p)
	p.waiting = nil

	if child.crashed {
		return errTimeout
	}
	if w.fault(0.08) {
		w.record("fault", to, p.lane, p.order, "response lost, caller times out")
		return errTimeout
	}
	if child.err != nil {
		reply = describe(child.err)
	}
	w.record("reply", to, p.lane, p.order, reply)
	return child.err
}

// runnable lists processes that could execute now.
func (w *world) runnable() []*proc {
	live := w.procs[:0]
	var ready []*proc
	for _, p := range w.procs {
		if p.done {
			continue
		}
		live = append(live, p)
		if p.waiting == nil || p.waiting.done {
			ready = append(ready, p)
		}
	}
	w.procs = live
	return ready
}

// crash kills a process at its current operation.
func (w *world) crash(p *proc) {
	w.record("fault", p.lane, p.lane, p.order, "process killed")
	p.kill, p.crashed = true, true
	w.run(p)
}

// stop ends every remaining goroutine so a finished run leaks nothing.
func (w *world) stop() {
	for _, p := range w.procs {
		if !p.done {
			p.kill = true
			w.run(p)
		}
	}
}
