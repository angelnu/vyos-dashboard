package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// The throughput ranges accepted by GET /api/throughput.
const (
	range1h  = "1h"
	range24h = "24h"
	range30d = "30d"
)

// The throughput history keeps three resolutions of the same rate series:
//
//   - raw:  one sample per poll, covering the last hour
//   - min:  one-minute averages, covering 24 hours
//   - hour: one-hour averages, covering 30 days
//
// A sample is stored per labelled series (an uplink interface or a tunnel).
// The rates are computed from the delta of the interface's cumulative byte
// counters between two polls and are expressed in BYTES per second.
const (
	rawRetention  = time.Hour
	minRetention  = 24 * time.Hour
	hourRetention = 30 * 24 * time.Hour

	rawSampleCap  = 4096
	minSampleCap  = 24*60 + 120
	hourSampleCap = 30*24 + 48
)

// sampleBucket accumulates the samples of one aggregation bucket (a minute or
// an hour) and averages them when the bucket is closed.
type sampleBucket struct {
	Time  time.Time `json:"t"`
	RxSum float64   `json:"rxSum"`
	TxSum float64   `json:"txSum"`
	N     int       `json:"n"`
}

func (b *sampleBucket) add(s Sample) {
	b.RxSum += s.RxBps
	b.TxSum += s.TxBps
	b.N++
}

func (b *sampleBucket) avg() Sample {
	if b.N == 0 {
		return Sample{Time: b.Time}
	}
	return Sample{Time: b.Time, RxBps: b.RxSum / float64(b.N), TxBps: b.TxSum / float64(b.N)}
}

// counterBaseline is the last cumulative counter reading of one series. The
// next poll subtracts it to obtain a rate. It is deliberately NOT persisted: a
// restart simply skips one delta instead of fabricating a spike.
type counterBaseline struct {
	set    bool
	router string
	at     time.Time
	rx, tx int64
}

// sampleSeries is one throughput series at three resolutions.
type sampleSeries struct {
	Label string   `json:"label"`
	Kind  string   `json:"kind"` // "uplink" or "tunnel"
	Raw   []Sample `json:"raw"`
	Min   []Sample `json:"min"`
	Hour  []Sample `json:"hour"`

	MinAcc  *sampleBucket `json:"minAcc,omitempty"`
	HourAcc *sampleBucket `json:"hourAcc,omitempty"`

	base counterBaseline // not persisted (see counterBaseline)
}

// add records one rate sample and folds it into the minute and hour buckets.
func (s *sampleSeries) add(now time.Time, rxBps, txBps float64) {
	sample := Sample{Time: now, RxBps: rxBps, TxBps: txBps}

	s.Raw = append(s.Raw, sample)
	s.Raw = pruneSamples(s.Raw, now.Add(-rawRetention), rawSampleCap)

	minute := now.Truncate(time.Minute)
	if s.MinAcc == nil || !s.MinAcc.Time.Equal(minute) {
		s.flushMinute(now)
		s.MinAcc = &sampleBucket{Time: minute}
	}
	s.MinAcc.add(sample)

	hour := now.Truncate(time.Hour)
	if s.HourAcc == nil || !s.HourAcc.Time.Equal(hour) {
		s.flushHour(now)
		s.HourAcc = &sampleBucket{Time: hour}
	}
	s.HourAcc.add(sample)
}

func (s *sampleSeries) flushMinute(now time.Time) {
	if s.MinAcc == nil || s.MinAcc.N == 0 {
		s.MinAcc = nil
		return
	}
	s.Min = append(s.Min, s.MinAcc.avg())
	s.Min = pruneSamples(s.Min, now.Add(-minRetention), minSampleCap)
	s.MinAcc = nil
}

func (s *sampleSeries) flushHour(now time.Time) {
	if s.HourAcc == nil || s.HourAcc.N == 0 {
		s.HourAcc = nil
		return
	}
	s.Hour = append(s.Hour, s.HourAcc.avg())
	s.Hour = pruneSamples(s.Hour, now.Add(-hourRetention), hourSampleCap)
	s.HourAcc = nil
}

// prune drops the samples older than cutoff and caps the slice length, so a
// long-running dashboard with a short poll interval cannot grow without bound.
func pruneSamples(in []Sample, cutoff time.Time, capacity int) []Sample {
	start := 0
	for start < len(in) && in[start].Time.Before(cutoff) {
		start++
	}
	if start > 0 {
		in = append([]Sample(nil), in[start:]...)
	}
	if capacity > 0 && len(in) > capacity {
		in = append([]Sample(nil), in[len(in)-capacity:]...)
	}
	return in
}

// points returns the series at the requested range: "1h" (raw), "24h" (minute
// averages) or "30d" (hourly averages).
func (s *sampleSeries) points(rng string) []Sample {
	switch rng {
	case range24h:
		return s.Min
	case range30d:
		return s.Hour
	default:
		return s.Raw
	}
}

// sortSeriesKeys orders the series keys: uplinks before tunnels, each
// alphabetical by label.
func sortSeriesKeys(series map[string]*sampleSeries, keys []string) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := series[keys[i]], series[keys[j]]
		if a.Kind != b.Kind {
			return a.Kind == "uplink"
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		return keys[i] < keys[j]
	})
}

// counterTarget is one interface whose counters feed a throughput series.
type counterTarget struct {
	key   string
	label string
	kind  string // "uplink" or "tunnel"
	dev   string
}

// samplesFile is the on-disk format of the persisted throughput and latency
// history.
type samplesFile struct {
	UpdatedAt time.Time                 `json:"updatedAt"`
	Series    map[string]*sampleSeries  `json:"series"`
	Latency   map[string]*latencySeries `json:"latency,omitempty"`
}

// seriesFor returns the series of a target, creating it when it is new.
func (a *App) seriesFor(t counterTarget) *sampleSeries {
	if a.samples == nil {
		a.samples = map[string]*sampleSeries{}
	}
	s := a.samples[t.key]
	if s == nil {
		s = &sampleSeries{}
		a.samples[t.key] = s
	}
	s.Label, s.Kind = t.label, t.kind
	return s
}

// sampleThroughput reads the counters of every target and records a rate
// sample per target. The returned map holds the rate of THIS poll keyed by the
// target key; a target whose baseline was just (re)set has no rate yet and is
// omitted.
func (a *App) sampleThroughput(ctx context.Context, rc *routerClient, targets []counterTarget, now time.Time) map[string]Sample {
	rates := map[string]Sample{}
	if rc == nil {
		return rates
	}
	for _, tgt := range targets {
		counters, ok, err := rc.interfaceCounters(ctx, tgt.dev)
		if err != nil || !ok {
			continue
		}

		a.mu.Lock()
		s := a.seriesFor(tgt)
		base := s.base
		if base.set && base.router == rc.name {
			secs := now.Sub(base.at).Seconds()
			drx := counters.RxBytes - base.rx
			dtx := counters.TxBytes - base.tx
			// Counters must be monotonic; a negative delta means the
			// interface (or the router) was reset - rebaseline instead.
			if secs > 0 && drx >= 0 && dtx >= 0 {
				rate := Sample{Time: now, RxBps: float64(drx) / secs, TxBps: float64(dtx) / secs}
				s.add(now, rate.RxBps, rate.TxBps)
				rates[tgt.key] = rate
			}
		}
		s.base = counterBaseline{set: true, router: rc.name, at: now, rx: counters.RxBytes, tx: counters.TxBytes}
		a.mu.Unlock()
	}
	return rates
}

// counterTargets lists the interfaces to sample: every configured uplink with
// an interface, then every reported tunnel. The uplink labels are the effective
// ones of the poll, so the series key matches the published uplink name.
func (a *App) counterTargets(tunnels []TunnelView) []counterTarget {
	var out []counterTarget
	seen := map[string]bool{}
	for _, u := range a.effectiveUplinks() {
		if u.Interface == "" {
			continue
		}
		key := "uplink:" + u.Label
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, counterTarget{key: key, label: u.Label, kind: "uplink", dev: u.Interface})
	}
	for _, t := range tunnels {
		key := "tunnel:" + t.Name
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, counterTarget{key: key, label: t.Name, kind: "tunnel", dev: t.Name})
	}
	return out
}

// Throughput renders the throughput response for one range.
func (a *App) Throughput(rng string) ThroughputResponse {
	a.mu.RLock()
	defer a.mu.RUnlock()

	keys := make([]string, 0, len(a.samples))
	for k := range a.samples {
		keys = append(keys, k)
	}
	// Stable order: uplinks first, then tunnels, each alphabetical.
	sortSeriesKeys(a.samples, keys)

	series := make([]ThroughputSeries, 0, len(keys))
	for _, k := range keys {
		s := a.samples[k]
		pts := s.points(rng)
		cp := make([]Sample, len(pts))
		copy(cp, pts)
		series = append(series, ThroughputSeries{Key: k, Label: s.Label, Kind: s.Kind, Points: cp})
	}
	return ThroughputResponse{Range: rng, GeneratedAt: time.Now().UTC(), Series: series}
}

// saveSamples persists the throughput and latency history (best effort - the
// dashboard keeps working when DATA_DIR is not writable).
func (a *App) saveSamples() {
	file := a.cfg.SampleFile()
	if file == "" {
		return
	}
	a.mu.RLock()
	payload := samplesFile{UpdatedAt: time.Now().UTC(), Series: a.samples, Latency: a.latency}
	data, err := json.Marshal(payload)
	a.mu.RUnlock()
	if err != nil {
		log.Printf("could not marshal samples: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		log.Printf("could not create data dir: %v", err)
		return
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("could not write samples: %v", err)
		return
	}
	if err := os.Rename(tmp, file); err != nil {
		log.Printf("could not replace samples: %v", err)
	}
}

// loadSamples restores the throughput and latency history and prunes it to the
// current retention windows.
func (a *App) loadSamples(file string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var payload samplesFile
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	if payload.Series != nil {
		a.samples = payload.Series
	}
	if payload.Latency != nil {
		a.latency = payload.Latency
	}
	now := time.Now()
	for _, s := range a.samples {
		s.Raw = pruneSamples(s.Raw, now.Add(-rawRetention), rawSampleCap)
		s.Min = pruneSamples(s.Min, now.Add(-minRetention), minSampleCap)
		s.Hour = pruneSamples(s.Hour, now.Add(-hourRetention), hourSampleCap)
	}
	if len(a.samples) > 0 {
		log.Printf("loaded %d throughput series from %s", len(a.samples), file)
	}
	return nil
}
