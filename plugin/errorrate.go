package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// errorWindow is the error rate of the canary since the canary started: the
// change in the app's request and error counters since a first reading.
type errorWindow struct {
	r       *run
	spec    *ErrorRateSpec
	machine string
	// requests and errors are the first reading of the two counters.
	requests, errors float64
}

// startErrorRate takes the first reading. Probe requests are sent only after
// it, so they all count.
func (r *run) startErrorRate(ctx context.Context, spec *ErrorRateSpec, machine string) (*errorWindow, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	w := &errorWindow{r: r, spec: spec, machine: machine}
	var err error
	if w.requests, w.errors, err = w.read(ctx); err != nil {
		return nil, err
	}
	r.log.Infof("Error rate: counting %s and %s from %s (now %g and %g)",
		spec.requestsMetric(), spec.errorsMetric(), spec.metricsPath(), w.requests, w.errors)
	return w, nil
}

// check sends the probe requests, reads the counters again and fails when the
// error rate since the start is over the limit. On the last check it also
// fails when too few requests came to judge.
func (w *errorWindow) check(ctx context.Context, last bool) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := w.probe(ctx); err != nil {
		return err
	}
	requests, errs, err := w.read(ctx)
	if err != nil {
		return err
	}
	if requests < w.requests || errs < w.errors {
		return fmt.Errorf("error rate: %s or %s went down (%g to %g, %g to %g): the app restarted during the canary",
			w.spec.requestsMetric(), w.spec.errorsMetric(), w.requests, requests, w.errors, errs)
	}
	n, failed := requests-w.requests, errs-w.errors
	if failed > n {
		return fmt.Errorf("error rate: %g failed requests but only %g requests: %s must count every request %s counts",
			failed, n, w.spec.requestsMetric(), w.spec.errorsMetric())
	}
	max, min := *w.spec.Max, w.spec.minRequests()
	if n < float64(min) {
		if last {
			return fmt.Errorf("error rate: the canary got %g requests, fewer than minRequests %d, so its error rate cannot be judged (set probePath to send it requests)", n, min)
		}
		w.r.log.Infof("Error rate: %g of %g requests failed; waiting for %d requests", failed, n, min)
		return nil
	}
	rate := failed / n
	if rate > max {
		return fmt.Errorf("error rate %.2f%% (%g of %g requests failed) is over the %.2f%% limit", rate*100, failed, n, max*100)
	}
	w.r.log.Infof("Error rate %.2f%% (%g of %g requests failed) of at most %.2f%%", rate*100, failed, n, max*100)
	return nil
}

// probe sends the configured requests to the canary. Their answers are only
// logged: the app's counters decide, so requests from anyone else count too.
func (w *errorWindow) probe(ctx context.Context) error {
	k := w.spec.probeRequests()
	if k == 0 {
		return nil
	}
	codes := map[int]int{}
	for range k {
		resp, err := w.r.httpGet(ctx, w.machine, w.spec.ProbePath)
		if err != nil {
			return fmt.Errorf("probe: %w", err)
		}
		resp.Body.Close()
		codes[resp.StatusCode/100*100]++
	}
	var parts []string
	for _, c := range []int{200, 300, 400, 500} {
		if codes[c] > 0 {
			parts = append(parts, fmt.Sprintf("%d %dxx", codes[c], c/100))
		}
	}
	w.r.log.Infof("Sent %d probe requests to %s: %s", k, w.spec.ProbePath, strings.Join(parts, ", "))
	return nil
}

// read fetches the metrics page and sums the two counters.
func (w *errorWindow) read(ctx context.Context) (requests, errs float64, err error) {
	path := w.spec.metricsPath()
	resp, err := w.r.httpGet(ctx, w.machine, path)
	if err != nil {
		return 0, 0, fmt.Errorf("error rate: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return 0, 0, fmt.Errorf("error rate: GET %s: %s", path, resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, fmt.Errorf("error rate: GET %s: %w", path, err)
	}
	sums, err := sumCounters(string(body), w.spec.requestsMetric(), w.spec.errorsMetric())
	if err != nil {
		return 0, 0, fmt.Errorf("error rate: %s: %w", path, err)
	}
	return sums[w.spec.requestsMetric()], sums[w.spec.errorsMetric()], nil
}

// sumCounters reads the Prometheus text format (or OpenMetrics text) and sums
// every series of each named metric, whatever its labels. Lines of other
// metrics are skipped unread, so only the named ones must be well formed.
// Every name must have at least one sample, each finite and not negative.
func sumCounters(text string, names ...string) (map[string]float64, error) {
	sums := map[string]float64{}
	seen := map[string]bool{}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimLeft(strings.TrimRight(line, "\r"), " \t")
		if line == "" || line[0] == '#' {
			continue
		}
		name, rest := cutName(line)
		if !want[name] {
			continue
		}
		v, err := sampleValue(rest)
		if err != nil {
			return nil, fmt.Errorf("line %d (%s): %w", i+1, name, err)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil, fmt.Errorf("line %d (%s): %g is not a counter value", i+1, name, v)
		}
		sums[name] += v
		seen[name] = true
	}
	var errs []error
	for _, n := range names {
		if !seen[n] {
			errs = append(errs, fmt.Errorf("no samples of %s", n))
		}
	}
	return sums, errors.Join(errs...)
}

// cutName splits a sample line into its metric name and the rest.
func cutName(line string) (name, rest string) {
	i := 0
	for i < len(line) && isNameChar(line[i], i == 0) {
		i++
	}
	return line[:i], line[i:]
}

func isNameChar(c byte, first bool) bool {
	return c == '_' || c == ':' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || !first && '0' <= c && c <= '9'
}

// sampleValue reads what follows a metric name: optional {labels}, then the
// value. A timestamp or an OpenMetrics exemplar after the value is ignored.
func sampleValue(rest string) (float64, error) {
	if strings.HasPrefix(rest, "{") {
		n, err := labelsLen(rest)
		if err != nil {
			return 0, err
		}
		rest = rest[n:]
	}
	if rest == "" || rest[0] != ' ' && rest[0] != '\t' {
		return 0, errors.New("want a space and a value after the name and labels")
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return 0, errors.New("no value")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a number", f[0])
	}
	return v, nil
}

// labelsLen is the length of the {...} block that s starts with. Label
// values are quoted and may hold any character, with \", \\ and \n escaped.
func labelsLen(s string) (int, error) {
	i := 1
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) && s[i] == '}' {
			return i + 1, nil
		}
		start := i
		for i < len(s) && isNameChar(s[i], i == start) && s[i] != ':' {
			i++
		}
		if i == start {
			return 0, errors.New("bad label name")
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			return 0, errors.New("want = after a label name")
		}
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '"' {
			return 0, errors.New("want a quoted label value")
		}
		for i++; ; i++ {
			if i >= len(s) {
				return 0, errors.New("unterminated label value")
			}
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == '"' {
				i++
				break
			}
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) && s[i] == ',' {
			i++
			continue
		}
		if i < len(s) && s[i] == '}' {
			return i + 1, nil
		}
		return 0, errors.New("want , or } after a label")
	}
}
