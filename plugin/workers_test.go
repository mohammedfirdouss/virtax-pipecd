package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// newTwoWorkerEnv is newEnv on a cluster of worker-0 and worker-1.
func newTwoWorkerEnv(t *testing.T) *env {
	e := newEnv(t)
	e.c.workers = []string{"worker-0", "worker-1"}
	return e
}

func (e *env) on(t *testing.T, machine, worker string) {
	t.Helper()
	if got := e.c.machines[machine].GetOn(); got != worker {
		t.Fatalf("machine %s is on %q, want %s", machine, got, worker)
	}
}

// logged reports whether one stage log line has every one of subs.
func (e *env) logged(subs ...string) bool {
	e.log.mu.Lock()
	defer e.log.mu.Unlock()
	return slices.ContainsFunc(e.log.lines, func(line string) bool {
		return !slices.ContainsFunc(subs, func(s string) bool { return !strings.Contains(line, s) })
	})
}

// setWaits changes how often and how long the stages wait, for one test.
func setWaits(t *testing.T, poll, ready time.Duration) {
	p, r := pollInterval, readyTimeout
	t.Cleanup(func() { pollInterval, readyTimeout = p, r })
	pollInterval, readyTimeout = poll, ready
}

func TestFakePlacesMachines(t *testing.T) {
	e := newTwoWorkerEnv(t)
	ctx := context.Background()
	create := func(on *string) (*vxclusterpb.Placed, error) {
		d, err := e.run.imageDisk(ctx, "boot", nil)
		if err != nil {
			t.Fatal(err)
		}
		return e.run.vx.Machine.Create(ctx, &machinepb.CreateRequest{On: on, Start: &vxmachinepb.Start{
			From: &vxmachinepb.Start_Oci{Oci: &vxmachinepb.FromOci{Disk: d, Size: &vxmachinepb.Size{Cpus: 1, Memory: 1 << 30}}}}})
	}
	for i, tc := range []struct {
		on      *string
		exclude string
		want    string
	}{
		{nil, "", "worker-0"}, // a tie goes to the first
		{nil, "", "worker-1"}, // then to the one with less memory given
		{proto.String("worker-1"), "", "worker-1"},
		{nil, "", "worker-0"},
		{nil, "worker-0", "worker-1"},
		{proto.String("worker-0"), "worker-0", ""},
	} {
		e.c.excluded = map[string]bool{tc.exclude: true}
		m, err := create(tc.on)
		if m.GetOn() != tc.want || (err != nil) != (tc.want == "") {
			t.Fatalf("machine %d is on %q (%v), want %q", i, m.GetOn(), err, tc.want)
		}
	}
}

// The serving machine takes over the data disk of the idle machine that just
// stopped on the other worker, which has not let the disk go yet.
func TestDressRehearsalWaitsForHeldDisk(t *testing.T) {
	e := newTwoWorkerEnv(t)
	live := e.seedLive(t)
	e.c.letGoAfter = 3
	e.run.spec.Args = []string{"notes", "serve"}
	e.run.spec.Rehearse.Smoke = []SmokeCheck{{Path: "/healthz"}}
	var idle, data, served string
	e.c.exec = func(m string, cmd []string) (int32, string) {
		if out, ok := catProc(cmd); ok {
			return 0, out
		}
		if strings.Join(cmd, " ") == "notes migrate" {
			e.c.mu.Lock()
			defer e.c.mu.Unlock()
			idle = m
			data, _ = e.blockOf(m, dataDisk)
			e.on(t, m, "worker-1")
			e.c.excluded["worker-1"] = true
		}
		return 0, ""
	}
	e.c.serve = func(m, _, _ string) (int, string, error) {
		e.c.mu.Lock()
		defer e.c.mu.Unlock()
		served = m
		if d, _ := e.blockOf(m, dataDisk); d != data {
			t.Errorf("serving machine has data disk %s, want the migrated %s", d, data)
		}
		if on := e.c.machines[m].GetOn(); on != "worker-0" {
			t.Errorf("serving machine is on %q, want worker-0", on)
		}
		return 200, "ok", nil
	}
	if err := e.step(t, StageRehearse); err != nil {
		t.Fatalf("rehearse while the migrated disk is held: %v", err)
	}
	if served == "" || served == idle || served == live {
		t.Fatalf("the smoke request reached %q, want a machine other than live %s and idle %s", served, live, idle)
	}
	// Held after the idle machine, and again after the serving one.
	if got := e.c.refusals[data]; got != 6 {
		t.Fatalf("%d calls for the migrated disk were refused, want 6", got)
	}
	assertNothingLabelled(t, e.c, purposeRehearse)
	if e.mainTarget(t) != live {
		t.Fatal("the rehearsal moved the main port")
	}
}

func TestPromoteRemovesOldDisksOnceLetGo(t *testing.T) {
	e := newTwoWorkerEnv(t)
	old := e.seedLive(t)
	boot, _ := e.blockOf(old, "boot")
	data, _ := e.blockOf(old, dataDisk)
	e.c.letGoAfter = 5
	for _, s := range []string{StagePoint, StageCanary, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	cand := e.meta.m[metaCandidate]
	e.on(t, cand, "worker-1")
	if got := e.mainTarget(t); got != cand {
		t.Fatalf("main port routes to %s, want the candidate %s", got, cand)
	}
	if _, ok := e.c.machines[old]; ok {
		t.Fatal("promote left the old machine")
	}
	for _, d := range []string{boot, data} {
		if _, ok := e.c.disks[d]; ok {
			t.Errorf("promote left the old machine's disk %s", d)
		}
		if got := e.c.refusals[d]; got != 5 {
			t.Errorf("%d calls for disk %s were refused, want 5", got, d)
		}
	}
	if p, err := e.run.findPort(context.Background(), portCanary); err != nil || p != nil {
		t.Fatalf("canary port = %v, %v, want it released", p, err)
	}
}

// Placement alone would put the restored machine back on the worker that
// captured the point, which is empty by then, so that worker is excluded.
func TestRollbackStartsOnOtherWorker(t *testing.T) {
	e := newTwoWorkerEnv(t)
	old := e.seedLive(t)
	e.on(t, old, "worker-0")
	for _, s := range []string{StagePoint, StageCanary, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	e.c.excluded["worker-0"] = true
	if err := e.step(t, StageRollback); err != nil {
		t.Fatal(err)
	}
	e.assertForkedAcross(t, e.meta.m[metaPoint])
}

func TestRestoreStartsOnOtherWorker(t *testing.T) {
	e := newTwoWorkerEnv(t)
	e.seedLive(t)
	e.release(t, "dep-0002-abcdef", "ghcr.io/example/notes:v2")

	// v1 comes back from the point that was captured of it on worker-0.
	spec := *e.run.spec
	spec.Image = "ghcr.io/example/notes:v1"
	e.run.spec, e.run.deployment = &spec, "dep-0003-abcdef"
	e.meta.m = map[string]string{}
	e.c.excluded["worker-0"] = true
	for _, s := range []string{StagePoint, StageRestore} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	e.assertForkedAcross(t, e.meta.m[metaRestored])
}

// assertForkedAcross checks that the main port routes to a machine started on
// worker-1 from a point captured on worker-0, and that the log says where.
func (e *env) assertForkedAcross(t *testing.T, point string) {
	t.Helper()
	m := e.mainTarget(t)
	if from := e.c.starts[m].GetPoint().GetPoint(); from != point || point == "" {
		t.Fatalf("main port routes to %s, started from point %q, want %q", m, from, point)
	}
	if on := e.c.pointOn[point]; on != "worker-0" {
		t.Fatalf("point %s was captured on %q, want worker-0", point, on)
	}
	e.on(t, m, "worker-1")
	if !e.logged(m+" on worker-1", point) {
		t.Fatalf("no log line says %s started from %s on worker-1: %q", m, point, e.log.lines)
	}
}

func TestStartTimeoutSaysWhatItWaitsFor(t *testing.T) {
	e := newTwoWorkerEnv(t)
	why := "the machine needs 2.00 GiB that the worker does not have yet"
	e.c.short["worker-0"] = why
	// One look at the machine, then the timeout.
	setWaits(t, time.Hour, 200*time.Millisecond)
	err := e.step(t, StageCanary)
	if err == nil || !strings.Contains(err.Error(), "did not reach") || !strings.Contains(err.Error(), why) {
		t.Fatalf("err = %v, want a timeout that says %q", err, why)
	}
}

// A disk that is never let go fails the stage at the timeout, by name.
func TestHeldDiskTimeoutSaysWhatItWaitsFor(t *testing.T) {
	e := newTwoWorkerEnv(t)
	old := e.seedLive(t)
	boot, _ := e.blockOf(old, "boot")
	e.c.letGoAfter = 1 << 30
	setWaits(t, 30*time.Millisecond, 200*time.Millisecond)
	err := e.step(t, StagePromote)
	if err == nil || !strings.Contains(err.Error(), boot) || !strings.Contains(err.Error(), "has not let the disk go") {
		t.Fatalf("err = %v, want one naming disk %s and why it is held", err, boot)
	}
	if got := e.c.refusals[boot]; got < 2 {
		t.Fatalf("disk %s was asked for %d times, want it retried until the timeout", boot, got)
	}
	// What serves is settled before the old machine is removed.
	if got := e.mainTarget(t); got != e.meta.m[metaCandidate] {
		t.Fatalf("main port routes to %s, want the candidate", got)
	}
}
