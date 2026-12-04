// Package metrics keeps counters, gauges and histograms and serves them in
// the Prometheus text format, with the Go runtime's and the process's own
// numbers, on the standard library alone.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	rtm "runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Registry is a set of metrics, written in the order they were made.
type Registry struct {
	mu sync.Mutex
	ms []writer
}

// Default is the registry the New functions add to.
var Default = &Registry{}

type writer interface{ write(w io.Writer) }

func (r *Registry) add(m writer) {
	r.mu.Lock()
	r.ms = append(r.ms, m)
	r.mu.Unlock()
}

var start = time.Now()

// Handler serves the registry's metrics, then the runtime's and the
// process's.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		bw := bufio.NewWriter(w)
		r.Write(bw)
		bw.Flush()
	})
}

// Write writes the metrics in the text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	ms := slices.Clone(r.ms)
	r.mu.Unlock()
	for _, m := range ms {
		m.write(w)
	}
	writeRuntime(w)
}

// vec is a metric with labels: one series per set of label values.
type vec[T any] struct {
	name, help, kind string
	labels           []string
	mu               sync.Mutex
	series           map[string]*T
	values           map[string][]string
	make             func() *T
}

func newVec[T any](name, help, kind string, labels []string, mk func() *T) *vec[T] {
	return &vec[T]{name: name, help: help, kind: kind, labels: labels, series: map[string]*T{}, values: map[string][]string{}, make: mk}
}

// with is the series for the label values (made when new); v.mu is held.
func (v *vec[T]) with(lv []string) *T {
	if len(lv) != len(v.labels) {
		panic(fmt.Sprintf("metrics: %s takes %d label values, got %d", v.name, len(v.labels), len(lv)))
	}
	key := strings.Join(lv, "\xff")
	s := v.series[key]
	if s == nil {
		s = v.make()
		v.series[key] = s
		v.values[key] = slices.Clone(lv)
	}
	return s
}

func (v *vec[T]) header(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", v.name, escapeHelp(v.help), v.name, v.kind)
}

// each calls f for every series in a fixed order (v.mu is held).
func (v *vec[T]) each(f func(labels string, s *T)) {
	keys := make([]string, 0, len(v.series))
	for k := range v.series {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		f(labelString(v.labels, v.values[k], "", ""), v.series[k])
	}
}

// Counter only goes up.
type Counter struct{ v *vec[float64] }

// NewCounter makes a counter with these label names. Its name should end
// in _total.
func NewCounter(name, help string, labels ...string) *Counter {
	c := &Counter{newVec(name, help, "counter", labels, func() *float64 { return new(float64) })}
	Default.add(c)
	return c
}

// Inc adds 1 to the series of these label values.
func (c *Counter) Inc(lv ...string) { c.Add(1, lv...) }

// Add adds n (not negative) to the series of these label values.
func (c *Counter) Add(n float64, lv ...string) {
	if n < 0 {
		return
	}
	c.v.mu.Lock()
	*c.v.with(lv) += n
	c.v.mu.Unlock()
}

// Get is the series' value (for tests).
func (c *Counter) Get(lv ...string) float64 {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	return *c.v.with(lv)
}

func (c *Counter) write(w io.Writer) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	c.v.header(w)
	if len(c.v.labels) == 0 && len(c.v.series) == 0 {
		fmt.Fprintf(w, "%s 0\n", c.v.name)
	}
	c.v.each(func(l string, s *float64) { fmt.Fprintf(w, "%s%s %s\n", c.v.name, l, num(*s)) })
}

// Gauge is a value set from outside, per set of label values.
type Gauge struct{ v *vec[float64] }

// NewGauge makes a gauge with these label names.
func NewGauge(name, help string, labels ...string) *Gauge {
	g := &Gauge{newVec(name, help, "gauge", labels, func() *float64 { return new(float64) })}
	Default.add(g)
	return g
}

// Set sets the series of these label values.
func (g *Gauge) Set(x float64, lv ...string) {
	g.v.mu.Lock()
	*g.v.with(lv) = x
	g.v.mu.Unlock()
}

func (g *Gauge) write(w io.Writer) {
	g.v.mu.Lock()
	defer g.v.mu.Unlock()
	g.v.header(w)
	g.v.each(func(l string, s *float64) { fmt.Fprintf(w, "%s%s %s\n", g.v.name, l, num(*s)) })
}

type gaugeFunc struct {
	name, help string
	f          func() float64
}

// NewGaugeFunc makes a gauge whose value f gives when the metrics are read.
func NewGaugeFunc(name, help string, f func() float64) {
	Default.add(&gaugeFunc{name, help, f})
}

func (g *gaugeFunc) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", g.name, escapeHelp(g.help), g.name, g.name, num(g.f()))
}

// Histogram counts observations (durations, sizes) in buckets.
type Histogram struct {
	v       *vec[hist]
	buckets []float64
}

type hist struct {
	counts []uint64 // per bucket, not cumulative
	sum    float64
	count  uint64
}

// DurationBuckets suit request and processing times, in seconds.
var DurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// NewHistogram makes a histogram with these upper bounds (ascending) and
// label names.
func NewHistogram(name, help string, buckets []float64, labels ...string) *Histogram {
	b := slices.Clone(buckets)
	h := &Histogram{newVec(name, help, "histogram", labels, func() *hist { return &hist{counts: make([]uint64, len(b))} }), b}
	Default.add(h)
	return h
}

// Observe counts x in the series of these label values.
func (h *Histogram) Observe(x float64, lv ...string) {
	h.v.mu.Lock()
	s := h.v.with(lv)
	if i, _ := slices.BinarySearch(h.buckets, x); i < len(h.buckets) {
		s.counts[i]++
	}
	s.sum += x
	s.count++
	h.v.mu.Unlock()
}

// Since observes the seconds since t.
func (h *Histogram) Since(t time.Time, lv ...string) { h.Observe(time.Since(t).Seconds(), lv...) }

// Count is the number of observations in the series (for tests).
func (h *Histogram) Count(lv ...string) uint64 {
	h.v.mu.Lock()
	defer h.v.mu.Unlock()
	return h.v.with(lv).count
}

func (h *Histogram) write(w io.Writer) {
	h.v.mu.Lock()
	defer h.v.mu.Unlock()
	h.v.header(w)
	keys := make([]string, 0, len(h.v.series))
	for k := range h.v.series {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		s, lv := h.v.series[k], h.v.values[k]
		var cum uint64
		for i, le := range h.buckets {
			cum += s.counts[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.v.name, labelString(h.v.labels, lv, "le", num(le)), cum)
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", h.v.name, labelString(h.v.labels, lv, "le", "+Inf"), s.count)
		l := labelString(h.v.labels, lv, "", "")
		fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", h.v.name, l, num(s.sum), h.v.name, l, s.count)
	}
}

// labelString is {a="x",b="y"} with an extra label if extra isn't "".
func labelString(names, values []string, extra, extraValue string) string {
	if len(names) == 0 && extra == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n + `="` + escapeValue(values[i]) + `"`)
	}
	if extra != "" {
		if len(names) > 0 {
			b.WriteByte(',')
		}
		b.WriteString(extra + `="` + extraValue + `"`)
	}
	b.WriteByte('}')
	return b.String()
}

var (
	valueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeValue(s string) string { return valueEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func num(x float64) string {
	switch {
	case math.IsInf(x, 1):
		return "+Inf"
	case math.IsInf(x, -1):
		return "-Inf"
	case math.IsNaN(x):
		return "NaN"
	}
	return strconv.FormatFloat(x, 'g', -1, 64)
}

// --- runtime and process ---------------------------------------------------------------

var runtimeMetrics = []struct{ name, help, kind, sample string }{
	{"go_goroutines", "Goroutines that currently exist.", "gauge", "/sched/goroutines:goroutines"},
	{"go_memory_heap_objects_bytes", "Memory held by live and not yet freed heap objects.", "gauge", "/memory/classes/heap/objects:bytes"},
	{"go_memory_total_bytes", "All memory mapped by the Go runtime.", "gauge", "/memory/classes/total:bytes"},
	{"go_gc_cycles_total", "Completed GC cycles.", "counter", "/gc/cycles/total:gc-cycles"},
	{"go_gc_heap_goal_bytes", "Heap size the GC aims for at the end of this cycle.", "gauge", "/gc/heap/goal:bytes"},
}

func writeRuntime(w io.Writer) {
	samples := make([]rtm.Sample, len(runtimeMetrics))
	for i, m := range runtimeMetrics {
		samples[i].Name = m.sample
	}
	rtm.Read(samples)
	for i, m := range runtimeMetrics {
		var x float64
		switch samples[i].Value.Kind() {
		case rtm.KindUint64:
			x = float64(samples[i].Value.Uint64())
		case rtm.KindFloat64:
			x = samples[i].Value.Float64()
		default:
			continue // not in this Go version
		}
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %s\n", m.name, m.help, m.name, m.kind, m.name, num(x))
	}
	fmt.Fprintf(w, "# HELP go_info The Go version.\n# TYPE go_info gauge\ngo_info{version=\"%s\"} 1\n", escapeValue(runtime.Version()))
	fmt.Fprintf(w, "# HELP process_start_time_seconds When the process started, in Unix seconds.\n# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds %s\n",
		num(float64(start.UnixNano())/1e9))
	writeProc(w)
}

// writeProc writes CPU time, memory and open files from /proc (Linux;
// nothing elsewhere).
func writeProc(w io.Writer) {
	if stat, err := os.ReadFile("/proc/self/stat"); err == nil {
		// fields after the command name, which is in parentheses and may hold spaces
		if i := strings.LastIndexByte(string(stat), ')'); i > 0 {
			f := strings.Fields(string(stat[i+1:]))
			if len(f) > 21 {
				utime, _ := strconv.ParseFloat(f[11], 64)
				stime, _ := strconv.ParseFloat(f[12], 64)
				rss, _ := strconv.ParseFloat(f[21], 64)
				fmt.Fprintf(w, "# HELP process_cpu_seconds_total User and system CPU time spent.\n# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total %s\n",
					num((utime+stime)/100)) // clock ticks: 100 a second on Linux
				fmt.Fprintf(w, "# HELP process_resident_memory_bytes Resident memory size.\n# TYPE process_resident_memory_bytes gauge\nprocess_resident_memory_bytes %s\n",
					num(rss*float64(os.Getpagesize())))
			}
		}
	}
	if fds, err := os.ReadDir("/proc/self/fd"); err == nil {
		fmt.Fprintf(w, "# HELP process_open_fds Open file descriptors.\n# TYPE process_open_fds gauge\nprocess_open_fds %d\n", len(fds))
	}
}
