package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// paceStart is how many servers are reconciled at once after a start,
	// before the API server showed how fast it answers.
	paceStart = 2
	// paceWindow is how often the pace changes, once there are paceSamples
	// writes to judge by, which tell a slow API server from one slow write.
	// Fewer count after paceWait: a stalled one answers few.
	paceWindow  = time.Second
	paceSamples = 5
	paceWait    = 3 * time.Second
	// paceQuiet without a request ends what earlier ones say of now.
	paceQuiet = 10 * time.Second
	// A write takes a few to some tens of milliseconds. When half of them
	// take slowWrite, more at once only makes all of them slower, also those
	// of the cluster's other clients. Below fastWrite there is room.
	slowWrite = 120 * time.Millisecond
	fastWrite = 60 * time.Millisecond
	// Two writes that took stalledWrite mean a slow API server, however many
	// fast ones came after the stall.
	stalledWrite = time.Second
)

var pacedWorkers = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "qumine_operator_paced_workers",
	Help: "How many servers may be reconciled at once at the pace of the API server, at most --server-workers.",
})

func init() { metrics.Registry.MustRegister(pacedWorkers) }

// Pace is how many servers are reconciled at once. It follows how long the
// API server takes to write: half as many while it is slow or refuses
// requests, and one more each second while it is fast, up to the workers there
// are.
type Pace struct {
	max int

	mu       sync.Mutex
	limit    int
	open     int       // requests without an answer yet
	last     time.Time // when the last one got it
	since    time.Time // when the window began
	took     []time.Duration
	refused  bool
	onChange func()
}

func NewPace(workers int) *Pace {
	p := &Pace{max: workers, limit: min(paceStart, workers)}
	pacedWorkers.Set(float64(p.limit))
	return p
}

// Limit is how many servers may be reconciled at once now.
func (p *Pace) Limit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

// Transport measures the requests that go through next: how long writes take,
// and whether any request is refused or gets no answer.
func (p *Pace) Transport(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL != nil && r.URL.Query().Has("watch") {
			return next.RoundTrip(r)
		}
		p.begin()
		start := time.Now()
		resp, err := next.RoundTrip(r)
		refused := err != nil && !errors.Is(r.Context().Err(), context.Canceled) || resp != nil &&
			(resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout)
		// Creates are few, and most of them are cheap access reviews. A
		// deletion can take long by itself.
		p.end(time.Since(start), err == nil && (r.Method == http.MethodPatch || r.Method == http.MethodPut), refused)
		return resp, err
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (p *Pace) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now := time.Now(); p.open == 0 && now.Sub(p.last) > paceQuiet {
		p.since, p.took, p.refused = now, nil, false
	}
	p.open++
}

func (p *Pace) end(took time.Duration, write, refused bool) {
	p.mu.Lock()
	now := time.Now()
	p.open--
	p.last = now
	if write {
		p.took = append(p.took, took)
	}
	p.refused = p.refused || refused
	window := now.Sub(p.since)
	if window < paceWindow || !p.refused && (len(p.took) == 0 || len(p.took) < paceSamples && window < paceWait) {
		p.mu.Unlock()
		return
	}
	var median time.Duration
	stalled := 0
	if n := len(p.took); n > 0 {
		slices.Sort(p.took)
		median = p.took[n/2]
		at, _ := slices.BinarySearch(p.took, stalledWrite)
		stalled = n - at
	}
	before, refusedAny := p.limit, p.refused
	switch {
	case p.refused || median >= slowWrite || stalled > 1:
		p.limit = max(p.limit/2, 1)
	case median <= fastWrite && stalled == 0:
		p.limit = min(p.limit+1, p.max)
	}
	limit, changed := p.limit, p.onChange
	p.since, p.took, p.refused = now, nil, false
	p.mu.Unlock()
	if limit == before {
		return
	}
	pacedWorkers.Set(float64(limit))
	if limit < before {
		ctrl.Log.WithName("pace").Info("the API server is slow, reconciling fewer servers at once",
			"servers", limit, "before", before, "medianWrite", median.String(), "refused", refusedAny)
	}
	if changed != nil {
		changed()
	}
}
