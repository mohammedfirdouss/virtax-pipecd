package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeApp stands in for the app inside the canary machine: it counts the
// requests to any path but /healthz and /metrics, fails every failEvery-th,
// and serves the two counters on /metrics.
type fakeApp struct {
	mu        sync.Mutex
	requests  int
	errors    int
	failEvery int
	paths     []string
	// metrics, when set, replaces the /metrics answer.
	metrics func(requests, errors int) (int, string)
}

// handle is serve in the shape of the fake cluster's Tunnel hook.
func (a *fakeApp) handle(_, _, path string) (int, string, error) {
	code, body := a.serve(path)
	return code, body, nil
}

func (a *fakeApp) serve(path string) (int, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paths = append(a.paths, path)
	switch path {
	case "/healthz":
		return 200, "ok\n"
	case "/metrics":
		if a.metrics != nil {
			return a.metrics(a.requests, a.errors)
		}
		return 200, fmt.Sprintf("# TYPE http_requests_total counter\nhttp_requests_total{path=\"/\"} %d\n# TYPE http_errors_total counter\nhttp_errors_total %d\n", a.requests, a.errors)
	}
	a.requests++
	if a.failEvery > 0 && a.requests%a.failEvery == 0 {
		a.errors++
		return 500, "fault\n"
	}
	return 200, "ok\n"
}

func (a *fakeApp) saw(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.paths {
		if p == path {
			return true
		}
	}
	return false
}

func ptr[T any](v T) *T { return &v }

func errorRateEnv(t *testing.T, app *fakeApp, spec *ErrorRateSpec) *env {
	e := newEnv(t)
	e.c.serve = app.handle
	e.run.spec.Canary.ErrorRate = spec
	return e
}

func TestCanaryErrorRateUnderLimitPasses(t *testing.T) {
	app := &fakeApp{failEvery: 25}
	e := errorRateEnv(t, app, &ErrorRateSpec{Max: ptr(0.05), ProbePath: "/", ProbeRequests: 25})
	if err := e.step(t, StageCanary); err != nil {
		t.Fatalf("canary: %v (log %q)", err, e.log.lines)
	}
	if !e.log.has("Error rate 4.00% (1 of 25 requests failed) of at most 5.00%") {
		t.Fatalf("no error rate in the log: %q", e.log.lines)
	}
}

func TestCanaryErrorRateOverLimitFails(t *testing.T) {
	app := &fakeApp{failEvery: 5}
	e := errorRateEnv(t, app, &ErrorRateSpec{Max: ptr(0.05), ProbePath: "/", ProbeRequests: 20})
	err := e.step(t, StageCanary)
	want := "error rate 20.00% (4 of 20 requests failed) is over the 5.00% limit"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if !e.log.has("Sent 20 probe requests to /: 16 2xx, 4 5xx") {
		t.Fatalf("no probe summary in the log: %q", e.log.lines)
	}
}

func TestCanaryErrorRateZeroMaxFailsOnOneError(t *testing.T) {
	app := &fakeApp{failEvery: 20}
	e := errorRateEnv(t, app, &ErrorRateSpec{Max: ptr(0.0), ProbePath: "/", ProbeRequests: 20})
	if err := e.step(t, StageCanary); err == nil || !strings.Contains(err.Error(), "1 of 20 requests failed") {
		t.Fatalf("err = %v, want one failed request over a 0%% limit", err)
	}
}

// Without probes the canary port gets no requests, so the rate cannot be judged.
func TestCanaryErrorRateTooFewRequestsFails(t *testing.T) {
	app := &fakeApp{}
	e := errorRateEnv(t, app, &ErrorRateSpec{Max: ptr(0.05)})
	err := e.step(t, StageCanary)
	if err == nil || !strings.Contains(err.Error(), "got 0 requests, fewer than minRequests 20") {
		t.Fatalf("err = %v, want too few requests", err)
	}
}

func TestCanaryErrorRateBadMetricsFails(t *testing.T) {
	for name, tc := range map[string]struct {
		metrics func(requests, errors int) (int, string)
		want    string
	}{
		"not found": {func(int, int) (int, string) { return 404, "" }, "GET /metrics: 404"},
		"malformed": {func(int, int) (int, string) { return 200, "http_requests_total{code=\"200} 3\nhttp_errors_total 0\n" }, "unterminated label value"},
		"no value":  {func(int, int) (int, string) { return 200, "http_requests_total\nhttp_errors_total 0\n" }, "want a space and a value"},
		"not a num": {func(int, int) (int, string) { return 200, "http_requests_total abc\nhttp_errors_total 0\n" }, `value "abc" is not a number`},
		"missing":   {func(r, _ int) (int, string) { return 200, fmt.Sprintf("http_requests_total %d\n", r) }, "no samples of http_errors_total"},
		"negative":  {func(int, int) (int, string) { return 200, "http_requests_total -1\nhttp_errors_total 0\n" }, "not a counter value"},
		"reset": {func() func(int, int) (int, string) {
			n := 100
			return func(int, int) (int, string) {
				n -= 50
				return 200, fmt.Sprintf("http_requests_total %d\nhttp_errors_total 0\n", n)
			}
		}(), "the app restarted"},
		"errors over requests": {func() func(int, int) (int, string) {
			n := 0
			return func(int, int) (int, string) {
				n += 5
				return 200, fmt.Sprintf("http_requests_total 0\nhttp_errors_total %d\n", n)
			}
		}(), "must count every request"},
	} {
		t.Run(name, func(t *testing.T) {
			app := &fakeApp{metrics: tc.metrics}
			e := errorRateEnv(t, app, &ErrorRateSpec{Max: ptr(0.05), ProbePath: "/", ProbeRequests: 20})
			if err := e.step(t, StageCanary); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCanaryErrorRateCustomMetrics(t *testing.T) {
	app := &fakeApp{metrics: func(r, e int) (int, string) {
		return 200, fmt.Sprintf("paylane_requests_total{code=\"200\"} %d\npaylane_requests_total{code=\"500\"} %d\npaylane_failed_total %d\n", r-e, e, e)
	}, failEvery: 10}
	e := errorRateEnv(t, app, &ErrorRateSpec{
		Max: ptr(0.2), MetricsPath: "/m", RequestsMetric: "paylane_requests_total", ErrorsMetric: "paylane_failed_total",
		MinRequests: 5, ProbePath: "/pay", ProbeRequests: 10,
	})
	// Answer /m as the metrics page.
	e.c.serve = func(_, _, path string) (int, string, error) {
		if path == "/m" {
			path = "/metrics"
		}
		code, body := app.serve(path)
		return code, body, nil
	}
	if err := e.step(t, StageCanary); err != nil {
		t.Fatalf("canary: %v", err)
	}
	if !e.log.has("Error rate 10.00% (1 of 10 requests failed) of at most 20.00%") || !app.saw("/pay") {
		t.Fatalf("log %q, paths %q", e.log.lines, app.paths)
	}
}

func TestCanaryWithoutErrorRateReadsNoMetrics(t *testing.T) {
	app := &fakeApp{}
	e := newEnv(t)
	e.c.serve = app.handle
	if err := e.step(t, StageCanary); err != nil {
		t.Fatal(err)
	}
	if app.saw("/metrics") || !app.saw("/healthz") {
		t.Fatalf("paths = %q, want /healthz only", app.paths)
	}
}

// TestSumCountersRoundTrip renders random expositions, with label values
// holding every character that needs care and lookalike metric names around
// the wanted ones, and checks the parser sums exactly what was rendered.
func TestSumCountersRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	want := []string{"http_requests_total", "http_errors_total"}
	noise := []string{"http_requests_total_created", "http_requests_totalx", "x_http_errors_total", "http_errors", "go_goroutines", "http_requests_total:rate5m"}
	chars := []string{"a", "Z", "0", " ", "\t", "\"", "\\", "\n", "{", "}", ",", "=", "#", "é", "日"}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

	for iter := 0; iter < 2000; iter++ {
		var b strings.Builder
		sums := map[string]float64{}
		nl := "\n"
		if rng.IntN(4) == 0 {
			nl = "\r\n"
		}
		samples := 2 + rng.IntN(12)
		for i := 0; i < samples; i++ {
			var name string
			// The first two samples are the wanted names, so both always appear.
			if i < len(want) || rng.IntN(2) == 0 {
				name = want[rng.IntN(len(want))]
				if i < len(want) {
					name = want[i]
				}
			} else {
				name = noise[rng.IntN(len(noise))]
			}
			if rng.IntN(3) == 0 {
				fmt.Fprintf(&b, "# HELP %s some help with {braces} and \"quotes\"%s# TYPE %s counter%s", name, nl, name, nl)
			}
			if rng.IntN(5) == 0 {
				b.WriteString(nl)
			}
			if rng.IntN(5) == 0 {
				b.WriteString("  ")
			}
			b.WriteString(name)
			if k := rng.IntN(4); k > 0 || rng.IntN(3) == 0 {
				b.WriteString("{")
				for j := 0; j < k; j++ {
					var v strings.Builder
					for n := rng.IntN(8); n > 0; n-- {
						v.WriteString(chars[rng.IntN(len(chars))])
					}
					if j > 0 {
						b.WriteString(",")
					}
					fmt.Fprintf(&b, "l%d=\"%s\"", j, escape.Replace(v.String()))
				}
				if k > 0 && rng.IntN(4) == 0 {
					b.WriteString(",")
				}
				b.WriteString("}")
			}
			var value float64
			var text string
			switch rng.IntN(4) {
			case 0:
				value = float64(rng.IntN(1_000_000))
				text = strconv.FormatFloat(value, 'f', -1, 64)
			case 1:
				value = rng.Float64() * 1e6
				text = strconv.FormatFloat(value, 'g', -1, 64)
			case 2:
				value = float64(rng.IntN(1000)) * 1e10
				text = strconv.FormatFloat(value, 'e', -1, 64)
			default:
				value = 0
				text = "0"
			}
			isWanted := name == want[0] || name == want[1]
			if !isWanted && rng.IntN(3) == 0 {
				text = []string{"NaN", "+Inf", "-1", "garbage", ""}[rng.IntN(5)]
			}
			sep := " "
			if rng.IntN(4) == 0 {
				sep = "\t"
			}
			b.WriteString(sep + text)
			if rng.IntN(3) == 0 {
				fmt.Fprintf(&b, " %d", 1700000000000+rng.IntN(1000))
			}
			if rng.IntN(4) == 0 {
				b.WriteString(` # {trace_id="a b}"} 1.0`)
			}
			b.WriteString(nl)
			if isWanted {
				sums[name] += value
			}
		}
		if rng.IntN(2) == 0 {
			b.WriteString("# EOF" + nl)
		}
		got, err := sumCounters(b.String(), want...)
		if err != nil {
			t.Fatalf("iteration %d: %v\n%s", iter, err, b.String())
		}
		for _, n := range want {
			if got[n] != sums[n] {
				t.Fatalf("iteration %d: %s = %g, want %g\n%s", iter, n, got[n], sums[n], b.String())
			}
		}
	}
}

func TestSumCountersRejectsMalformedWantedLines(t *testing.T) {
	for _, line := range []string{
		`m{a="1"`,
		`m{a=1} 2`,
		`m{a "1"} 2`,
		`m{="1"} 2`,
		`m{a="1" b="2"} 2`,
		`m{a="1\"} 2`,
		`m{a="1"}2`,
		`m 1.2.3`,
		`m NaN`,
		`m +Inf`,
	} {
		if _, err := sumCounters(line+"\n", "m"); err == nil {
			t.Errorf("sumCounters(%q) = nil error", line)
		}
	}
}

func FuzzSumCounters(f *testing.F) {
	for _, s := range []string{
		"m 1\nn 2\n",
		"m{a=\"x\\\"}\"} 3 1700000000\nn 0 # {t=\"1\"} 1\n",
		"# TYPE m counter\nm{} 1e3\r\nn{a=\"\\n\",} 4\n",
		"m{a=\"", "m\t", "{", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, err := sumCounters(s, "m", "n")
		if err != nil {
			return
		}
		for _, v := range got {
			if math.IsNaN(v) || v < 0 {
				t.Fatalf("sum %g from %q", v, s)
			}
		}
	})
}
