package server

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// oneCore is an API server that works on one write at a time, as one with a
// single CPU core does: the more are open, the longer each takes.
type oneCore struct {
	core  sync.Mutex
	turn  chan struct{}
	each  atomic.Int64
	open  atomic.Int64
	most  atomic.Int64
	fails atomic.Bool
}

func (a *oneCore) RoundTrip(*http.Request) (*http.Response, error) {
	open := a.open.Add(1)
	defer a.open.Add(-1)
	a.core.Lock()
	if open > a.most.Load() {
		a.most.Store(open)
	}
	a.core.Unlock()
	a.turn <- struct{}{}
	time.Sleep(time.Duration(a.each.Load()))
	<-a.turn
	if a.fails.Load() {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// The operator does not push a slow API server harder: it has fewer requests
// open until that answers quickly again, and still gets on.
func TestOperatorSlowsDownWithTheAPIServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers, servers = 16, 200
		api := &oneCore{turn: make(chan struct{}, 1)}
		api.each.Store(int64(time.Millisecond))
		pace := NewPace(workers)
		through := pace.Transport(api)
		q := newFairQueue("pace", workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Millisecond, time.Second), pace)
		var working sync.WaitGroup
		defer working.Wait()
		defer q.ShutDown()
		var passes atomic.Int64
		for range workers {
			working.Go(func() {
				for {
					item, _, shutdown := q.GetWithPriority()
					if shutdown {
						return
					}
					for range 5 {
						resp, err := through.RoundTrip(&http.Request{Method: http.MethodPatch})
						if err != nil {
							t.Error(err)
							continue
						}
						_ = resp.Body.Close()
					}
					passes.Add(1)
					q.Add(item) // it keeps changing
					q.Done(item)
				}
			})
		}
		for i := range servers {
			q.Add(reconcile.Request{Name: strconv.Itoa(i)})
		}
		// phase lets time pass and returns the most requests open in the
		// second half of it, and how many passes ended.
		phase := func(each time.Duration, fails bool) (most, done int64) {
			api.each.Store(int64(each))
			api.fails.Store(fails)
			time.Sleep(30 * time.Second)
			api.core.Lock()
			api.most.Store(0)
			api.core.Unlock()
			before := passes.Load()
			time.Sleep(30 * time.Second)
			return api.most.Load(), passes.Load() - before
		}
		if most, _ := phase(time.Millisecond, false); most != workers {
			t.Errorf("%d requests open at a fast API server, want all %d workers' ", most, workers)
		}
		if most, done := phase(100*time.Millisecond, false); most > 4 || done == 0 {
			t.Errorf("%d requests open at a slow API server, %d passes", most, done)
		}
		// Answers that take longer than any window are the worst case.
		if most, done := phase(4*time.Second, false); most > 1 || done == 0 {
			t.Errorf("%d requests open at an API server that takes seconds, %d passes", most, done)
		}
		if most, done := phase(time.Millisecond, true); most > 1 || done == 0 {
			t.Errorf("%d requests open at an API server that refuses them, %d passes", most, done)
		}
		if most, _ := phase(time.Millisecond, false); most != workers {
			t.Errorf("%d requests open once the API server is fast again, want %d", most, workers)
		}
	})
}

// Not only slow writes count: a refused read or deletion says the same, and so
// does an answer that never came.
func TestPaceCountsWhatWasRefused(t *testing.T) {
	timeout, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	for _, tt := range []struct {
		name   string
		method string
		ctx    context.Context
		code   int // 0 for no answer
		slower bool
	}{
		{"a refused read", http.MethodGet, t.Context(), http.StatusTooManyRequests, true},
		{"a refused deletion", http.MethodDelete, t.Context(), http.StatusServiceUnavailable, true},
		{"a write without an answer in time", http.MethodPatch, timeout, 0, true},
		{"the operator stopping", http.MethodPatch, stopped, 0, false},
		{"an object that is gone", http.MethodGet, t.Context(), http.StatusNotFound, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &Pace{max: 4, limit: 4}
				rt := p.Transport(roundTripper(func(r *http.Request) (*http.Response, error) {
					if tt.code == 0 {
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: tt.code, Body: http.NoBody}, nil
				}))
				for range 3 {
					if resp, err := rt.RoundTrip((&http.Request{Method: tt.method, URL: &url.URL{Path: "/"}}).WithContext(tt.ctx)); err == nil {
						_ = resp.Body.Close()
					}
					time.Sleep(2 * paceWindow)
				}
				if got := p.Limit(); (got < 4) != tt.slower {
					t.Errorf("%d servers at once", got)
				}
			})
		})
	}
}

// A stall counts even when many quick answers follow it.
func TestPaceRemembersAStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &Pace{max: 4, limit: 4}
		var takes atomic.Int64
		rt := p.Transport(roundTripper(func(*http.Request) (*http.Response, error) {
			time.Sleep(time.Duration(takes.Load()))
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}))
		write := func(n int) {
			var wg sync.WaitGroup
			for range n {
				wg.Go(func() {
					resp, err := rt.RoundTrip(&http.Request{Method: http.MethodPatch})
					if err != nil {
						t.Error(err)
						return
					}
					_ = resp.Body.Close()
				})
			}
			wg.Wait()
		}
		for range 5 {
			takes.Store(int64(12 * time.Second))
			write(p.Limit())
			takes.Store(int64(time.Millisecond))
			write(20)
		}
		if got := p.Limit(); got > 2 {
			t.Errorf("%d servers at once between stalls of 12 seconds", got)
		}
	})
}
