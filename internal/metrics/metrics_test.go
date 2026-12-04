package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
)

var (
	testCounter = NewCounter("test_things_total", "Things.", "kind")
	testPlain   = NewCounter("test_plain_total", "No labels.")
	testHist    = NewHistogram("test_seconds", "Times.", []float64{0.1, 1}, "route")
	testGauge   = NewGauge("test_info", "Info.", "version")
)

func init() { NewGaugeFunc("test_func", "From a function.", func() float64 { return 7 }) }

func TestText(t *testing.T) {
	testCounter.Inc(`a"b`)
	testCounter.Add(2, "c")
	testHist.Observe(0.05, "/x")
	testHist.Observe(0.5, "/x")
	testHist.Observe(5, "/x")
	testGauge.Set(1, "v1")
	rec := httptest.NewRecorder()
	Default.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		"# TYPE test_things_total counter\n",
		`test_things_total{kind="a\"b"} 1` + "\n",
		`test_things_total{kind="c"} 2` + "\n",
		"test_plain_total 0\n",
		`test_seconds_bucket{route="/x",le="0.1"} 1` + "\n",
		`test_seconds_bucket{route="/x",le="1"} 2` + "\n",
		`test_seconds_bucket{route="/x",le="+Inf"} 3` + "\n",
		`test_seconds_sum{route="/x"} 5.55` + "\n",
		`test_seconds_count{route="/x"} 3` + "\n",
		`test_info{version="v1"} 1` + "\n",
		"test_func 7\n",
		"# TYPE go_goroutines gauge\n",
		"go_info{version=",
		"process_start_time_seconds ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("content type %q", rec.Header().Get("Content-Type"))
	}
	if testHist.Count("/x") != 3 || testCounter.Get("c") != 2 {
		t.Error("Count/Get")
	}
}

func TestWrongLabelCount(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	testCounter.Inc()
}
