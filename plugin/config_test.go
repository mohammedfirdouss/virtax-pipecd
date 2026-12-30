package main

import (
	"math"
	"strings"
	"testing"
	"time"

	sdk "github.com/pipe-cd/piped-plugin-sdk-go"
	"github.com/pipe-cd/piped-plugin-sdk-go/unit"
)

func TestAppSpecParses(t *testing.T) {
	cfg := sdk.LoadApplicationConfigForTest[AppSpec](t, "testdata/app.pipecd.yaml", "virtax")
	s := cfg.Spec
	if s.Name != "notes" || s.Image != "ghcr.io/example/notes:v2" || s.Port != 8080 {
		t.Fatalf("spec = %+v", s)
	}
	if s.Data.MountAt != "/var/lib/notes" || s.Data.sizeBytes() != 2048<<20 {
		t.Fatalf("data = %+v", s.Data)
	}
	if s.cpus() != 2 || s.memoryBytes() != 1024<<20 {
		t.Fatalf("size = %d cpus, %d bytes", s.cpus(), s.memoryBytes())
	}
	if s.keepPoints() != 5 {
		t.Fatalf("keepPoints = %d", s.keepPoints())
	}
	if got := strings.Join(s.Rehearse.Command, " "); got != "notes migrate --check" || s.Rehearse.timeout() != 2*time.Minute {
		t.Fatalf("rehearse = %q, %s", got, s.Rehearse.timeout())
	}
	if sm := s.Rehearse.Smoke; len(sm) != 2 || sm[0] != (SmokeCheck{Path: "/healthz"}) ||
		sm[1] != (SmokeCheck{Method: "POST", Path: "/notes?text=hi", Status: 201, Contains: "created"}) {
		t.Fatalf("rehearse.smoke = %+v", sm)
	}
	c := s.Canary
	if c.HTTPPath != "/healthz" || c.duration() != 30*time.Second || c.interval() != 3*time.Second || c.MaxMemoryMiB != 400 {
		t.Fatalf("canary = %+v", c)
	}
	if e := c.ErrorRate; e == nil || *e.Max != 0.05 || e.ProbePath != "/" {
		t.Fatalf("canary.errorRate = %+v", e)
	}
}

func TestErrorRateDefaults(t *testing.T) {
	e := &ErrorRateSpec{Max: ptr(0.01)}
	if e.metricsPath() != "/metrics" || e.requestsMetric() != "http_requests_total" || e.errorsMetric() != "http_errors_total" || e.minRequests() != 20 || e.probeRequests() != 0 {
		t.Fatalf("defaults not applied: %+v", e)
	}
	e.ProbePath = "/"
	if e.probeRequests() != 10 {
		t.Fatalf("probeRequests = %d, want 10 once probePath is set", e.probeRequests())
	}
	s := AppSpec{Name: "a", Image: "x", Port: 1, Canary: &CanarySpec{ErrorRate: e}}
	if err := s.Validate(); err != nil {
		t.Fatalf("errorRate alone is a valid canary: %v", err)
	}
}

func TestErrorRateValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		spec ErrorRateSpec
		want string
	}{
		"no max":         {ErrorRateSpec{}, "max is required"},
		"max of 1":       {ErrorRateSpec{Max: ptr(1.0)}, "max is required"},
		"negative max":   {ErrorRateSpec{Max: ptr(-0.1)}, "max is required"},
		"NaN max":        {ErrorRateSpec{Max: ptr(math.NaN())}, "max is required"},
		"relative path":  {ErrorRateSpec{Max: ptr(0.1), MetricsPath: "metrics"}, "metricsPath must start with /"},
		"relative probe": {ErrorRateSpec{Max: ptr(0.1), ProbePath: "pay"}, "probePath must start with /"},
		"bad name":       {ErrorRateSpec{Max: ptr(0.1), ErrorsMetric: "http-errors"}, "errorsMetric \"http-errors\" is not a metric name"},
		"same metric":    {ErrorRateSpec{Max: ptr(0.1), ErrorsMetric: "http_requests_total"}, "must differ"},
		"many probes":    {ErrorRateSpec{Max: ptr(0.1), ProbePath: "/", ProbeRequests: 5000}, "at most 1000"},
	} {
		t.Run(name, func(t *testing.T) {
			s := AppSpec{Name: "a", Image: "x", Port: 1, Canary: &CanarySpec{ErrorRate: &tc.spec}}
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAppSpecDefaults(t *testing.T) {
	s := AppSpec{Name: "a", Image: "x", Port: 80, Canary: &CanarySpec{HTTPPath: "/"}, Rehearse: &RehearseSpec{Command: []string{"true"}}, Data: &DataSpec{MountAt: "/data"}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if s.cpus() != 1 || s.memoryBytes() != 512<<20 || s.Canary.duration() != time.Minute || s.Canary.interval() != 5*time.Second || s.Rehearse.timeout() != 5*time.Minute || s.Data.sizeBytes() != 1024<<20 || s.keepPoints() != 3 {
		t.Fatal("defaults not applied")
	}
	if c := (SmokeCheck{Path: "/"}); c.method() != "GET" || c.status() != 200 {
		t.Fatalf("smoke defaults = %s %d", c.method(), c.status())
	}
}

func TestAppSpecValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		spec AppSpec
		want string
	}{
		"empty":                 {AppSpec{}, "name is required"},
		"no image":              {AppSpec{Name: "a", Port: 1}, "image is required"},
		"bad port":              {AppSpec{Name: "a", Image: "x", Port: 70000}, "port must be"},
		"empty rehearse":        {AppSpec{Name: "a", Image: "x", Port: 1, Rehearse: &RehearseSpec{}}, "rehearse.command"},
		"rehearse, no data":     {AppSpec{Name: "a", Image: "x", Port: 1, Rehearse: &RehearseSpec{Command: []string{"true"}}}, "rehearse needs data.mountAt"},
		"relative mount":        {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "data"}}, "data.mountAt must be an absolute path"},
		"empty canary":          {AppSpec{Name: "a", Image: "x", Port: 1, Canary: &CanarySpec{}}, "canary needs"},
		"relative path":         {AppSpec{Name: "a", Image: "x", Port: 1, Canary: &CanarySpec{HTTPPath: "health"}}, "must start with /"},
		"smoke path with space": {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Smoke: []SmokeCheck{{Path: "/a b"}}}}, "spaces or control"},
		"smoke path with CRLF":  {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Smoke: []SmokeCheck{{Path: "/a\r\nX: 1"}}}}, "spaces or control"},
		"root mount":            {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/"}}, "other than /"},
		"empty command":         {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{""}}}, "rehearse.command"},
		"negative timeout":      {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Timeout: unit.Duration(-time.Second)}}, "rehearse.timeout"},
		"smoke, no slash":       {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Smoke: []SmokeCheck{{Path: "/"}, {Path: "receipts"}}}}, "rehearse.smoke[1].path must start with /"},
		"smoke, bad method":     {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Smoke: []SmokeCheck{{Method: "get", Path: "/"}}}}, "rehearse.smoke[0].method"},
		"smoke, bad status":     {AppSpec{Name: "a", Image: "x", Port: 1, Data: &DataSpec{MountAt: "/d"}, Rehearse: &RehearseSpec{Command: []string{"true"}, Smoke: []SmokeCheck{{Path: "/", Status: 2000}}}}, "rehearse.smoke[0].status must be 100-599"},
		"negative interval":     {AppSpec{Name: "a", Image: "x", Port: 1, Canary: &CanarySpec{HTTPPath: "/h", Interval: unit.Duration(-5 * time.Second)}}, "must not be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.spec.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestImageTag(t *testing.T) {
	for ref, want := range map[string]string{
		"busybox":                        "latest",
		"docker.io/library/busybox:1.37": "1.37",
		"localhost:5000/app":             "latest",
		"localhost:5000/app:v2":          "v2",
		"ghcr.io/a/b@sha256:abc":         "sha256:abc",
	} {
		if got := imageTag(ref); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestUsedMiB(t *testing.T) {
	got, err := usedMiB("MemTotal:        2048000 kB\nMemFree:  1000 kB\nMemAvailable:    1024000 kB\n")
	if err != nil || got != 1000 {
		t.Fatalf("usedMiB = %d, %v", got, err)
	}
	if _, err := usedMiB("garbage"); err == nil {
		t.Fatal("want an error for unreadable meminfo")
	}
}
