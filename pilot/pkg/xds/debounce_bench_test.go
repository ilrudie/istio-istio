// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xds

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/atomic"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/util/sets"
)

// BenchmarkUndebouncedChurn reproduces endpoint/address churn with EDS and WDS debouncing disabled
// (PILOT_ENABLE_EDS_DEBOUNCE=false, PILOT_ENABLE_WDS_DEBOUNCE=false).
//
// It drives the real debounce() loop into the real StartPush/PushQueue, with a consumer that mirrors
// doSendPushes (bounded concurrency, Dequeue, simulated send, MarkDone). Push context construction is
// skipped: the contention under study is between StartPush fan-outs, Dequeue/MarkDone, and the
// debounced push, all on PushQueue's mutex.
//
// Each op is one event. Most events are Endpoints or Address updates for one of many services/addresses,
// so the per-connection pending request grows while the consumer is starved, as seen in production.
// One event in fullEvery is a ServiceEntry update that takes the debounced path.
//
// Reported metrics:
//   - peak-goroutines: maximum runtime.NumGoroutine() sampled during the run.
//   - fanouts: number of StartPush calls (one per bypass push, plus debounced pushes).
//   - max-queue-ms / p99-queue-ms: time from StartPush to Dequeue for each delivered request
//     (proxiesQueueTime). Merged requests keep their oldest Start.
//   - max-full-push-ms: longest time a debounced push spent fanning out (a stalled push context publish).
//   - drain-ms: time from the last event sent until every event was pushed and the queue was empty,
//     capped at churnDrainLimit.
//   - pushed-%: share of events whose push had completed by then. Below 100 means the run wedged.
//
// Compare with and without the fast-lane change, for example:
//
//	go test ./pilot/pkg/xds/ -run '^$' -bench BenchmarkUndebouncedChurn -benchtime 20000x -count 5
func BenchmarkUndebouncedChurn(b *testing.B) {
	cases := []struct {
		name     string
		clients  int
		interval time.Duration // gap between events; 0 is a burst
	}{
		// Customer's hot replica: ~70 clients, ~80 events/s sustained. Sped up to keep the benchmark short.
		{name: "clients=70/rate=10k/s", clients: 70, interval: 100 * time.Microsecond},
		{name: "clients=70/burst", clients: 70},
		{name: "clients=500/rate=10k/s", clients: 500, interval: 100 * time.Microsecond},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			runUndebouncedChurn(b, tc.clients, tc.interval)
		})
	}
}

const (
	churnServices  = 10000
	churnAddresses = 20000
	churnFullEvery = 200
	churnSendCost  = 200 * time.Microsecond
	churnThrottle  = 100
	// churnDrainLimit bounds how long to wait for the queue to drain after the last event.
	churnDrainLimit = 60 * time.Second
)

func runUndebouncedChurn(b *testing.B, clients int, interval time.Duration) {
	b.ReportAllocs()

	s := &DiscoveryServer{
		pushQueue:  NewPushQueue(),
		adsClients: map[string]map[string]*Connection{},
	}
	for i, con := range createProxies(clients) {
		s.adsClients[fmt.Sprintf("10.0.%d.%d", i/256, i%256)] = map[string]*Connection{con.ID(): con}
		s.numAdsClients++
	}

	var fanouts atomic.Int64
	var fullMu sync.Mutex
	var maxFullPush time.Duration
	var fullStart time.Time // start of the debounced push in flight, if any
	pushFn := func(req *model.PushRequest, initializePushContext bool) {
		fanouts.Inc()
		t0 := time.Now()
		if initializePushContext {
			fullMu.Lock()
			fullStart = t0
			fullMu.Unlock()
		}
		s.StartPush(req)
		if initializePushContext {
			d := time.Since(t0)
			fullMu.Lock()
			maxFullPush = max(maxFullPush, d)
			fullStart = time.Time{}
			fullMu.Unlock()
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Consumer, mirroring doSendPushes.
	var inflight atomic.Int64
	var qMu sync.Mutex
	var queueTimes []time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		sem := make(chan struct{}, churnThrottle)
		for {
			sem <- struct{}{}
			con, req, shutdown := s.pushQueue.Dequeue()
			if shutdown {
				return
			}
			qMu.Lock()
			queueTimes = append(queueTimes, time.Since(req.Start))
			qMu.Unlock()
			inflight.Inc()
			go func() {
				time.Sleep(churnSendCost)
				s.pushQueue.MarkDone(con)
				inflight.Dec()
				<-sem
			}()
		}
	}()

	// Goroutine sampler.
	var peakGoroutines atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if n := int64(runtime.NumGoroutine()); n > peakGoroutines.Load() {
					peakGoroutines.Store(n)
				}
			}
		}
	}()

	ch := make(chan *model.PushRequest, 10)
	var updateSent atomic.Int64
	opts := DebounceOptions{
		DebounceAfter:     time.Millisecond,
		debounceMax:       10 * time.Millisecond,
		enableEDSDebounce: false,
		enableWDSDebounce: false,
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		debounce(ch, stop, opts, pushFn, &updateSent)
	}()

	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		ch <- churnEvent(i)
		if interval > 0 {
			if d := time.Until(start.Add(time.Duration(i+1) * interval)); d > 0 {
				time.Sleep(d)
			}
		}
	}
	lastSent := time.Now()

	// A wedged run is a result, not a failure: stop waiting after churnDrainLimit and report how much got through.
	deadline := time.Now().Add(churnDrainLimit)
	for updateSent.Load() < int64(b.N) || s.pushQueue.Pending() > 0 || inflight.Load() > 0 {
		if time.Now().After(deadline) {
			b.Logf("did not drain within %v: pushed %d/%d events, %d connections pending, %d sends in flight",
				churnDrainLimit, updateSent.Load(), b.N, s.pushQueue.Pending(), inflight.Load())
			break
		}
		time.Sleep(time.Millisecond)
	}
	drain := time.Since(lastSent)
	pushed := updateSent.Load()
	fullMu.Lock()
	if !fullStart.IsZero() {
		// A debounced push still blocked counts for as long as it has been blocked.
		maxFullPush = max(maxFullPush, time.Since(fullStart))
	}
	fullMu.Unlock()
	b.StopTimer()

	close(stop)
	s.pushQueue.ShutDown()
	wg.Wait()

	slices.Sort(queueTimes)
	var p99, maxQ time.Duration
	if n := len(queueTimes); n > 0 {
		p99 = queueTimes[n*99/100]
		maxQ = queueTimes[n-1]
	}
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	b.ReportMetric(float64(peakGoroutines.Load()), "peak-goroutines")
	b.ReportMetric(float64(fanouts.Load()), "fanouts")
	b.ReportMetric(ms(maxQ), "max-queue-ms")
	b.ReportMetric(ms(p99), "p99-queue-ms")
	b.ReportMetric(ms(maxFullPush), "max-full-push-ms")
	b.ReportMetric(ms(drain), "drain-ms")
	b.ReportMetric(100*float64(pushed)/float64(b.N), "pushed-%")
}

// churnEvent returns the i'th event: mostly alternating Endpoints and Address updates over many keys,
// with a periodic ServiceEntry update that goes through the debounced path.
func churnEvent(i int) *model.PushRequest {
	switch {
	case i%churnFullEvery == churnFullEvery-1:
		return &model.PushRequest{
			ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: fmt.Sprintf("se-%d", i), Namespace: "default"}),
			Reason:         model.NewReasonStats(model.ConfigUpdate),
		}
	case i%2 == 0:
		return &model.PushRequest{
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind:      kind.Endpoints,
				Name:      fmt.Sprintf("svc-%d.default.svc.cluster.local", i%churnServices),
				Namespace: "default",
			}),
			Reason: model.NewReasonStats(model.EndpointUpdate),
		}
	default:
		a := i % churnAddresses
		addr := fmt.Sprintf("cluster1/10.0.%d.%d", a/256, a%256)
		wp := model.WaypointReference{Namespace: "default", Hostname: "waypoint.default.svc.cluster.local"}
		return &model.PushRequest{
			ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: addr}),
			AddressesUpdated: sets.New(addr),
			WaypointsUpdated: sets.New(wp),
			Reason:           model.NewReasonStats(model.AmbientUpdate),
		}
	}
}
