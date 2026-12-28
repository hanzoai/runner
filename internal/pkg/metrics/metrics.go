// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package metrics

import (
	"fmt"
	"io"
	"math"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	factory "hanzo.ai/git/modules/actions/runner"
)

// Namespace is the Prometheus metric prefix for all runner metrics.
const Namespace = "git_runner"

const (
	LabelResultTask    = "task"
	LabelResultEmpty   = "empty"
	LabelResultError   = "error"
	LabelResultSuccess = "success"

	LabelOpTask  = "task"
	LabelOpLog   = "log"
	LabelOpState = "state"

	LabelStatusSuccess   = "success"
	LabelStatusFailure   = "failure"
	LabelStatusCancelled = "cancelled"
	LabelStatusSkipped   = "skipped"
	LabelStatusUnknown   = "unknown"
)

var callDurationBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5}

// ResultToStatusLabel maps a factory.Result to the "status" label value used on job metrics.
func ResultToStatusLabel(r factory.Result) string {
	switch r {
	case factory.Success:
		return LabelStatusSuccess
	case factory.Failure:
		return LabelStatusFailure
	case factory.Cancelled:
		return LabelStatusCancelled
	case factory.Skipped:
		return LabelStatusSkipped
	default:
		return LabelStatusUnknown
	}
}

func exponentialBuckets(start, factor float64, count int) []float64 {
	b := make([]float64, count)
	cur := start
	for i := range count {
		b[i] = cur
		cur *= factor
	}
	return b
}

type collector interface {
	writeText(w io.Writer)
}

// Counter is an atomic monotonic float64 counter (pure Go, zero protobuf).
type Counter struct {
	bits atomic.Uint64
}

func (c *Counter) Inc() {
	c.Add(1)
}

func (c *Counter) Add(delta float64) {
	for {
		oldBits := c.bits.Load()
		newBits := math.Float64bits(math.Float64frombits(oldBits) + delta)
		if c.bits.CompareAndSwap(oldBits, newBits) {
			return
		}
	}
}

func (c *Counter) Value() float64 {
	return math.Float64frombits(c.bits.Load())
}

// CounterVec tracks labeled Counters.
type CounterVec struct {
	name       string
	help       string
	labelNames []string
	mu         sync.RWMutex
	series     map[string]*labeledCounter
}

type labeledCounter struct {
	labels  []string
	counter *Counter
}

func newCounterVec(name, help string, labelNames []string) *CounterVec {
	return &CounterVec{
		name:       name,
		help:       help,
		labelNames: labelNames,
		series:     make(map[string]*labeledCounter),
	}
}

func (cv *CounterVec) WithLabelValues(vals ...string) *Counter {
	key := strings.Join(vals, "\x00")
	cv.mu.RLock()
	if lc, ok := cv.series[key]; ok {
		cv.mu.RUnlock()
		return lc.counter
	}
	cv.mu.RUnlock()

	cv.mu.Lock()
	defer cv.mu.Unlock()
	if lc, ok := cv.series[key]; ok {
		return lc.counter
	}
	cp := append([]string(nil), vals...)
	c := &Counter{}
	cv.series[key] = &labeledCounter{labels: cp, counter: c}
	return c
}

func (cv *CounterVec) writeText(w io.Writer) {
	cv.mu.RLock()
	keys := make([]string, 0, len(cv.series))
	for k := range cv.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		cv.mu.RUnlock()
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", cv.name, cv.help, cv.name)
	for _, k := range keys {
		lc := cv.series[k]
		fmt.Fprintf(w, "%s%s %s\n", cv.name, formatLabels(cv.labelNames, lc.labels), formatFloat(lc.counter.Value()))
	}
	cv.mu.RUnlock()
}

// Gauge is an atomic float64 gauge.
type Gauge struct {
	name string
	help string
	bits atomic.Uint64
}

func newGauge(name, help string) *Gauge {
	return &Gauge{name: name, help: help}
}

func (g *Gauge) Set(v float64) {
	g.bits.Store(math.Float64bits(v))
}

func (g *Gauge) Value() float64 {
	return math.Float64frombits(g.bits.Load())
}

func (g *Gauge) writeText(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", g.name, g.help, g.name, g.name, formatFloat(g.Value()))
}

// GaugeVec tracks labeled Gauges.
type GaugeVec struct {
	name       string
	help       string
	labelNames []string
	mu         sync.RWMutex
	series     map[string]*labeledGauge
}

type labeledGauge struct {
	labels []string
	gauge  *Gauge
}

func newGaugeVec(name, help string, labelNames []string) *GaugeVec {
	return &GaugeVec{
		name:       name,
		help:       help,
		labelNames: labelNames,
		series:     make(map[string]*labeledGauge),
	}
}

func (gv *GaugeVec) WithLabelValues(vals ...string) *Gauge {
	key := strings.Join(vals, "\x00")
	gv.mu.RLock()
	if lg, ok := gv.series[key]; ok {
		gv.mu.RUnlock()
		return lg.gauge
	}
	gv.mu.RUnlock()

	gv.mu.Lock()
	defer gv.mu.Unlock()
	if lg, ok := gv.series[key]; ok {
		return lg.gauge
	}
	cp := append([]string(nil), vals...)
	g := &Gauge{}
	gv.series[key] = &labeledGauge{labels: cp, gauge: g}
	return g
}

func (gv *GaugeVec) writeText(w io.Writer) {
	gv.mu.RLock()
	keys := make([]string, 0, len(gv.series))
	for k := range gv.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		gv.mu.RUnlock()
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", gv.name, gv.help, gv.name)
	for _, k := range keys {
		lg := gv.series[k]
		fmt.Fprintf(w, "%s%s %s\n", gv.name, formatLabels(gv.labelNames, lg.labels), formatFloat(lg.gauge.Value()))
	}
	gv.mu.RUnlock()
}

type gaugeFunc struct {
	name string
	help string
	fn   func() float64
}

func (gf *gaugeFunc) writeText(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", gf.name, gf.help, gf.name, gf.name, formatFloat(gf.fn()))
}

// Histogram records cumulative bucket counts, sum, and total count in pure Go.
type Histogram struct {
	name    string
	help    string
	bounds  []float64
	counts  []atomic.Uint64
	count   atomic.Uint64
	sumBits atomic.Uint64
}

func newHistogram(name, help string, buckets []float64) *Histogram {
	sorted := append([]float64(nil), buckets...)
	sort.Float64s(sorted)
	return &Histogram{
		name:   name,
		help:   help,
		bounds: sorted,
		counts: make([]atomic.Uint64, len(sorted)),
	}
}

func (h *Histogram) Observe(v float64) {
	for i, bound := range h.bounds {
		if v <= bound {
			h.counts[i].Add(1)
		}
	}
	h.count.Add(1)
	for {
		oldBits := h.sumBits.Load()
		newBits := math.Float64bits(math.Float64frombits(oldBits) + v)
		if h.sumBits.CompareAndSwap(oldBits, newBits) {
			return
		}
	}
}

func (h *Histogram) writeText(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	for i, bound := range h.bounds {
		fmt.Fprintf(w, "%s_bucket{le=%q} %d\n", h.name, formatFloat(bound), h.counts[i].Load())
	}
	total := h.count.Load()
	sum := math.Float64frombits(h.sumBits.Load())
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", h.name, total)
	fmt.Fprintf(w, "%s_sum %s\n", h.name, formatFloat(sum))
	fmt.Fprintf(w, "%s_count %d\n", h.name, total)
}

func formatLabels(names, vals []string) string {
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		var val string
		if i < len(vals) {
			val = vals[i]
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(val))
	}
	b.WriteByte('}')
	return b.String()
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Registry is a pure-Go Prometheus text exposition registry.
type RegistryType struct {
	mu         sync.RWMutex
	collectors []collector
}

func (r *RegistryType) register(c ...collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, c...)
}

func (r *RegistryType) WriteText(w io.Writer) {
	r.mu.RLock()
	list := append([]collector(nil), r.collectors...)
	r.mu.RUnlock()
	for _, c := range list {
		c.writeText(w)
	}
	fmt.Fprintf(w, "# HELP go_goroutines Number of goroutines that currently exist.\n# TYPE go_goroutines gauge\ngo_goroutines %d\n", runtime.NumGoroutine())
}

var (
	RunnerInfo = newGaugeVec(
		Namespace+"_info",
		"Runner metadata. Always 1. Labels carry version and name.",
		[]string{"version", "name"},
	)

	PollFetchTotal = newCounterVec(
		Namespace+"_poll_fetch_total",
		"Total number of task calls by result (task, empty, error).",
		[]string{"result"},
	)

	PollFetchDuration = newHistogram(
		Namespace+"_poll_fetch_duration_seconds",
		"Latency of task requests.",
		[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
	)

	JobsTotal = newCounterVec(
		Namespace+"_job_total",
		"Total jobs processed by status (success, failure, cancelled, skipped, unknown).",
		[]string{"status"},
	)

	JobDuration = newHistogram(
		Namespace+"_job_duration_seconds",
		"Duration of job execution from start to finish.",
		exponentialBuckets(1, 2, 14),
	)

	ReportLogTotal = newCounterVec(
		Namespace+"_report_log_total",
		"Total logs calls by result (success, error).",
		[]string{"result"},
	)

	ReportLogDuration = newHistogram(
		Namespace+"_report_log_duration_seconds",
		"Latency of logs calls.",
		callDurationBuckets,
	)

	ReportStateTotal = newCounterVec(
		Namespace+"_report_state_total",
		"Total state calls by result (success, error).",
		[]string{"result"},
	)

	ReportStateDuration = newHistogram(
		Namespace+"_report_state_duration_seconds",
		"Latency of state calls.",
		callDurationBuckets,
	)

	ReportLogBufferRows = newGauge(
		Namespace+"_report_log_buffer_rows",
		"Current number of buffered log rows awaiting send.",
	)

	ClientErrors = newCounterVec(
		Namespace+"_client_errors_total",
		"Total failed calls to Hanzo Factory, by operation.",
		[]string{"op"},
	)

	Registry = &RegistryType{}
	initOnce sync.Once
)

// Init registers all static metrics once.
func Init() {
	initOnce.Do(func() {
		Registry.register(
			RunnerInfo, PollFetchTotal, PollFetchDuration,
			JobsTotal, JobDuration,
			ReportLogTotal, ReportLogDuration,
			ReportStateTotal, ReportStateDuration, ReportLogBufferRows,
			ClientErrors,
		)
	})
}

// RegisterUptimeFunc registers a lazy gauge reporting seconds since startTime.
func RegisterUptimeFunc(startTime time.Time) {
	Registry.register(&gaugeFunc{
		name: Namespace + "_uptime_seconds",
		help: "Seconds since the runner daemon started.",
		fn:   func() float64 { return time.Since(startTime).Seconds() },
	})
}

// Each runner serves one job, so the running count is also its utilization.
func RegisterRunningJobsFunc(countFn func() int64) {
	running := func() float64 { return float64(countFn()) }
	Registry.register(
		&gaugeFunc{
			name: Namespace + "_capacity",
			help: "Maximum concurrent jobs per runner.",
			fn:   func() float64 { return 1 },
		},
		&gaugeFunc{
			name: Namespace + "_job_running",
			help: "Number of jobs currently executing.",
			fn:   running,
		},
		&gaugeFunc{
			name: Namespace + "_job_capacity_utilization_ratio",
			help: "Fraction of this runner's capacity in use.",
			fn:   running,
		},
	)
}
