package server

import (
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// waitsLong is how long other work waits before it gets turns of its own
	// beside urgent work: one after every urgentTurns.
	waitsLong   = 5 * time.Second
	urgentTurns = 2
	// turnPriority puts the one whose turn it is before urgent work.
	turnPriority = 20
)

// gather is how long follow-up work waits for more of its kind. A start brings
// a handful of events within moments, each of which would cost a pass.
const gather = 300 * time.Millisecond

// fairQueue is a priority queue in which urgent work never keeps the rest
// waiting for good. The priority queue alone hands out the lower priority only
// while the higher one is empty. This one gives every third turn to what waited
// for waitsLong, the oldest first.
type fairQueue struct {
	priorityqueue.PriorityQueue[reconcile.Request]
	// limiter is applied here rather than in the queue, to know when an item
	// is ready.
	limiter workqueue.TypedRateLimiter[reconcile.Request]
	stop    func()
	// pace is how many items may be out at once. A worker takes its turn
	// before it takes an item, so that what is urgent stays first in line.
	pace  *Pace
	turns *sync.Cond
	out   int
	ended bool

	mu sync.Mutex
	// ready is when each item not yet handed out is or was ready.
	ready map[reconcile.Request]time.Time
	// raised is the item whose turn is next, nil for none, and since how
	// many were handed out after the last one that was.
	raised *reconcile.Request
	since  int
}

func newFairQueue(name string, limiter workqueue.TypedRateLimiter[reconcile.Request], pace *Pace) *fairQueue {
	ended := make(chan struct{})
	q := &fairQueue{PriorityQueue: priorityqueue.New[reconcile.Request](name), limiter: limiter, pace: pace, turns: sync.NewCond(&sync.Mutex{}),
		stop: sync.OnceFunc(func() { close(ended) }), ready: map[reconcile.Request]time.Time{}}
	pace.mu.Lock()
	pace.onChange = func() {
		// A worker that just read the old limit waits before this wakes it.
		q.turns.L.Lock()
		q.turns.L.Unlock() //nolint:staticcheck // see above
		q.turns.Broadcast()
	}
	pace.mu.Unlock()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ended:
				return
			case <-tick.C:
				q.raise()
			}
		}
	}()
	return q
}

// raise gives the next turn to what waited longest, once it is time for one.
func (q *fairQueue) raise() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.raised != nil || q.since < urgentTurns {
		return
	}
	var oldest *reconcile.Request
	at := time.Now().Add(-waitsLong)
	for item, ready := range q.ready {
		if !ready.After(at) {
			oldest, at = &item, ready
		}
	}
	if oldest == nil {
		return
	}
	q.raised = oldest
	q.PriorityQueue.AddWithOpts(priorityqueue.AddOpts{Priority: new(turnPriority)}, *oldest)
}

func (q *fairQueue) AddWithOpts(o priorityqueue.AddOpts, items ...reconcile.Request) {
	for _, item := range items {
		after := o.After
		if after == 0 && o.Priority == nil {
			after = gather
		}
		if o.RateLimited {
			if limited := q.limiter.When(item); o.After == 0 || limited < o.After {
				after = limited
			}
		}
		q.mu.Lock()
		ready := time.Now().Add(after)
		if at, ok := q.ready[item]; !ok || ready.Before(at) {
			q.ready[item] = ready
		}
		q.PriorityQueue.AddWithOpts(priorityqueue.AddOpts{After: after, Priority: o.Priority}, item)
		q.mu.Unlock()
	}
}

func (q *fairQueue) Add(item reconcile.Request) { q.AddWithOpts(priorityqueue.AddOpts{}, item) }

func (q *fairQueue) AddAfter(item reconcile.Request, after time.Duration) {
	q.AddWithOpts(priorityqueue.AddOpts{After: after}, item)
}

func (q *fairQueue) AddRateLimited(item reconcile.Request) {
	q.AddWithOpts(priorityqueue.AddOpts{RateLimited: true}, item)
}

func (q *fairQueue) Forget(item reconcile.Request)          { q.limiter.Forget(item) }
func (q *fairQueue) NumRequeues(item reconcile.Request) int { return q.limiter.NumRequeues(item) }

func (q *fairQueue) GetWithPriority() (reconcile.Request, int, bool) {
	q.turns.L.Lock()
	for q.out >= q.pace.Limit() && !q.ended {
		q.turns.Wait()
	}
	q.out++
	q.turns.L.Unlock()
	item, priority, shutdown := q.PriorityQueue.GetWithPriority()
	if !shutdown {
		q.taken(item)
	}
	return item, priority, shutdown
}

func (q *fairQueue) Done(item reconcile.Request) {
	q.PriorityQueue.Done(item)
	q.turns.L.Lock()
	q.out--
	q.turns.L.Unlock()
	q.turns.Signal()
}

func (q *fairQueue) Get() (reconcile.Request, bool) {
	item, _, shutdown := q.GetWithPriority()
	return item, shutdown
}

// taken forgets item's wait. One added again in the moment since it was handed
// out is queued, but gets a turn for its wait only once it is added another
// time, at the latest with its next scheduled pass.
func (q *fairQueue) taken(item reconcile.Request) {
	q.mu.Lock()
	delete(q.ready, item)
	q.since++
	if q.raised != nil && *q.raised == item {
		q.raised, q.since = nil, 0
	}
	q.mu.Unlock()
	q.raise()
}

func (q *fairQueue) ShutDown() {
	q.stop()
	q.PriorityQueue.ShutDown()
	q.turns.L.Lock()
	q.ended = true
	q.turns.L.Unlock()
	q.turns.Broadcast()
}

func (q *fairQueue) ShutDownWithDrain() { q.ShutDown() }
