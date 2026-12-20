package main

import (
	"context"
	"time"
)

// latencyInterval is how often the uplinks are pinged. It is independent of the
// poll interval: a ping every poll would be wasteful and the round-trip time
// does not change that fast.
const latencyInterval = 60 * time.Second

// latencyCap bounds the sparkline history of one uplink (~4 hours at one
// sample per minute).
const latencyCap = 240

// latencySeries is the ping history of one uplink.
type latencySeries struct {
	Label   string         `json:"label"`
	Target  string         `json:"target"`
	History []LatencyPoint `json:"history"`
}

// sampleLatency pings every uplink (at most once per latencyInterval) and
// returns the current latency views. The last known values are returned even on
// a poll where no ping is due, so /api/status always carries the latency. The
// uplinks carry the effective display labels of the poll.
func (a *App) sampleLatency(ctx context.Context, rc *routerClient, now time.Time) []LatencyView {
	uplinks := a.effectiveUplinks()
	a.mu.Lock()
	due := a.lastPing.IsZero() || now.Sub(a.lastPing) >= latencyInterval
	if due {
		a.lastPing = now
	}
	a.mu.Unlock()

	if due && rc != nil {
		for _, u := range uplinks {
			target := u.UplinkPingTarget()
			txt, err := rc.ping(ctx, target, pingCount)
			if err != nil {
				a.recordLatencyFailure(u.Label, target)
				continue
			}
			avg, loss, ok := parsePing(txt)
			if !ok {
				a.recordLatencyFailure(u.Label, target)
				continue
			}
			a.mu.Lock()
			s := a.latencySeriesFor(u.Label)
			s.Target = target
			s.History = append(s.History, LatencyPoint{Time: now, RttMsAvg: avg, LossPct: loss})
			if len(s.History) > latencyCap {
				s.History = append([]LatencyPoint(nil), s.History[len(s.History)-latencyCap:]...)
			}
			a.mu.Unlock()
		}
		a.saveSamples()
	}

	a.mu.RLock()
	defer a.mu.RUnlock()
	views := make([]LatencyView, 0, len(uplinks))
	for _, u := range uplinks {
		view := LatencyView{
			Label:   u.Label,
			Target:  u.UplinkPingTarget(),
			History: []LatencyPoint{},
		}
		if s := a.latency[u.Label]; s != nil {
			if s.Target != "" {
				view.Target = s.Target
			}
			if len(s.History) > 0 {
				last := s.History[len(s.History)-1]
				view.RttMsAvg = last.RttMsAvg
				view.LossPct = last.LossPct
			}
			view.History = append(view.History, s.History...)
		}
		views = append(views, view)
	}
	return views
}

// recordLatencyFailure notes that the ping command itself failed (the router is
// unreachable, not the target). The last successful sample is kept for the
// sparkline; only the target/label are updated.
func (a *App) recordLatencyFailure(label, target string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.latencySeriesFor(label)
	s.Target = target
}

func (a *App) latencySeriesFor(label string) *latencySeries {
	if a.latency == nil {
		a.latency = map[string]*latencySeries{}
	}
	s := a.latency[label]
	if s == nil {
		s = &latencySeries{Label: label}
		a.latency[label] = s
	}
	return s
}
