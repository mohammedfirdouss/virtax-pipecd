//go:build integration

package main

// TestRealTwoWorkers releases across two workers of a real virtax cluster. It
// steers each step by excluding one worker from placement, then reads from
// Machine.List which worker every machine was on.
//
//	VIRTAX_WORKERS=worker-0,worker-1 \
//	VIRTAX_ADDRESS=10.0.0.10:7400 VIRTAX_API_KEY=... \
//	VIRTAX_REGISTRY_CREDENTIAL=rgc_... PAYLANE_IMAGE=10.0.0.10:5000/paylane \
//	go test -tags integration -run TestRealTwoWorkers -v -timeout 30m ./plugin
//
// It uses the same app name as TestReal, so run one at a time. Exclusion holds
// for the whole cluster, so start nothing else there meanwhile. Both workers
// are included again at the end, but not if the test is killed or times out:
// then run `vx node include` for each.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	clusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/cluster"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

func TestRealTwoWorkers(t *testing.T) {
	workers := os.Getenv("VIRTAX_WORKERS")
	if workers == "" {
		t.Skip("set VIRTAX_WORKERS to the names of two workers, as in worker-0,worker-1")
	}
	w0, w1, ok := strings.Cut(workers, ",")
	if !ok || w0 == "" || w1 == "" || w0 == w1 || strings.Contains(w1, ",") {
		t.Fatalf("VIRTAX_WORKERS=%q, want two different names, as in worker-0,worker-1", workers)
	}
	addr, key, image := os.Getenv("VIRTAX_ADDRESS"), os.Getenv("VIRTAX_API_KEY"), os.Getenv("PAYLANE_IMAGE")
	if addr == "" || key == "" || image == "" {
		t.Fatal("VIRTAX_WORKERS is set, so VIRTAX_ADDRESS, VIRTAX_API_KEY and PAYLANE_IMAGE must be too")
	}
	target := &DeployTargetConfig{
		Address: addr, Plaintext: true, Network: realApp,
		RegistryCredential: os.Getenv("VIRTAX_REGISTRY_CREDENTIAL"),
	}
	vx, err := dial(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vx.Close() })
	e := &twoWorkers{realEnv: &realEnv{t: t, vx: vx, target: target, image: image}, workers: [2]string{w0, w1}}
	e.checkWorkers()
	t.Cleanup(e.includeBoth)
	e.cleanup()
	t.Cleanup(e.cleanup)
	e.watch()

	// (a) v1 goes live on w0. The client stays on w0 throughout, so once the
	// app is on w1 its answers come from the other worker.
	e.only(w0)
	e.clientRun = e.deployment("client", "v1")
	e.clientRun.spec.Name += "-client"
	e.clientRun.spec.Args = []string{"sleep", "1000000"}
	e.clientRun.spec.Data = nil
	c, err := e.clientRun.candidate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.client = c.GetId()
	e.assertOn("the client", e.client, w0)

	d1 := e.deployment("tw-1-v1", "v1")
	e.must(d1, StageRehearse, StagePoint, StagePromote)
	v1 := e.mainTarget(d1)
	e.assertOn("v1, live", v1, w0)
	port := e.mainPort(d1)
	e.post(d1, "/?amount=42.00")
	e.assertAnswer(d1, "PayLane v1, ledger schema 1, ")
	paid1 := e.receipts(d1)
	if !strings.Contains(paid1, "\t42.00 EUR") {
		t.Fatalf("v1 does not list the payment made to it:\n%s", paid1)
	}

	// (b) v2.2 is rehearsed and canaried on w1 from points of the live machine
	// on w0, which keeps serving.
	e.only(w1)
	d2 := e.deployment("tw-2-v22", "v2.2")
	e.must(d2, StageRehearse)
	// The idle machine the migration runs in, and the one that serves the smoke checks.
	e.assertRan(d2, purposeRehearse, w1, 2)
	e.assertNoLeftovers(purposeRehearse)
	e.must(d2, StagePoint)
	e.assertPointOf(d2, v1)
	e.assertOn("v1, just captured", v1, w0)
	e.must(d2, StageCanary)
	e.assertRan(d2, purposeRelease, w1, 1)
	if got := e.mainTarget(d2); got != v1 {
		t.Fatalf("during the canary the main port routes to %s, want v1 %s", got, v1)
	}
	e.assertOn("v1, live during the canary", v1, w0)

	// (c) Promote moves the same main port from w0 to w1.
	e.must(d2, StagePromote)
	v22 := e.mainTarget(d2)
	if v22 == v1 {
		t.Fatal("promote did not move the main port")
	}
	e.assertOn("v2.2, live", v22, w1)
	e.assertSamePort(d2, port)
	e.assertAnswer(d2, "PayLane v2.2, ledger schema 2, ")
	if got := e.receipts(d2); got != paid1 {
		t.Fatalf("v2.2 on %s does not have v1's ledger from %s:\n%s\nwant:\n%s", w1, w0, got, paid1)
	}
	if _, err := vx.Machine.Get(context.Background(), &machinepb.GetRequest{Machine: v1}); !notFound(err) {
		t.Fatalf("v1 machine still there after promote: %v", err)
	}
	e.post(d2, "/?amount=43.00")
	paid2 := e.receipts(d2)
	if !strings.Contains(paid2, "\t43.00 EUR") {
		t.Fatalf("v2.2 does not list the payment made to it:\n%s", paid2)
	}

	// (d) v2.3 is promoted on w1, its rollback point captured there. It takes a
	// payment the point does not have.
	d3 := e.deployment("tw-3-v23", "v2.3")
	e.must(d3, StageRehearse, StagePoint)
	e.assertPointOf(d3, v22)
	e.assertOn("v2.2, just captured", v22, w1)
	e.must(d3, StageCanary, StagePromote)
	v23 := e.mainTarget(d3)
	e.assertOn("v2.3, live", v23, w1)
	e.assertAnswer(d3, "PayLane v2.3, ledger schema 2, ")
	e.post(d3, "/?amount=44.00")
	if got := e.receipts(d3); !strings.Contains(got, "\t44.00 EUR") {
		t.Fatalf("v2.3 does not list the payment made to it:\n%s", got)
	}

	// (e) Rollback starts v2.2 on w0 from the point captured on w1.
	e.only(w0)
	took, err := e.stage(d3, StageRollback)
	if err != nil {
		t.Fatal(err)
	}
	restored := e.mainTarget(d3)
	if restored == v23 {
		t.Fatal("rollback left the main port on v2.3")
	}
	e.assertOn("v2.2, restored", restored, w0)
	e.assertRan(d3, purposeRestore, w0, 1)
	e.assertSamePort(d3, port)
	e.assertAnswer(d3, "PayLane v2.2, ledger schema 2, ")
	if got := e.receipts(d3); got != paid2 {
		t.Fatalf("the restored ledger is not the one captured on %s:\n%s\nwant:\n%s", w1, got, paid2)
	}
	t.Logf("restored v2.2 on %s from a point captured on %s in %s (stage time)", w0, w1, took.Round(time.Millisecond))
	if left := e.machines(); len(left) != 1 {
		t.Errorf("machines left after the rollback: %v, want only %s", left, restored)
	}
	// Every machine of the two releases, and none of them moved after it started.
	e.assertRan(d2, purposeRelease, w1, 1)
	e.assertRan(d3, purposeRehearse, w1, 2)
	e.assertRan(d3, purposeRelease, w1, 1)
}

// twoWorkers is a realEnv that steers placement and records where machines ran.
type twoWorkers struct {
	*realEnv
	workers [2]string

	mu   sync.Mutex
	seen map[string]*sighting
	// watchErr is the watcher's last failed list, for a failure message.
	watchErr error
}

// sighting is what Machine.List said of one machine while it was there.
type sighting struct {
	name, deployment, purpose string
	// on is the workers it was seen on, in any phase: a machine can run for
	// less time than one look takes, but it has a worker while it boots too.
	on map[string]bool
}

// checkWorkers fails the test unless both workers can take machines.
func (e *twoWorkers) checkWorkers() {
	e.t.Helper()
	a, err := e.vx.Cluster.Nodes(context.Background(), &clusterpb.NodesRequest{})
	if err != nil {
		e.t.Fatalf("list nodes: %v", err)
	}
	members := map[string]*vxclusterpb.Member{}
	for _, m := range a.GetMembers() {
		if w := m.GetNode().GetWorker(); w != nil { // the others are ingress nodes
			members[w.GetName()] = m
		}
	}
	for _, w := range e.workers {
		m := members[w]
		if m == nil {
			e.t.Fatalf("the cluster has no worker %s", w)
		}
		if m.GetMembership() != vxclusterpb.Membership_MEMBERSHIP_SERVING || m.GetHealth() != vxclusterpb.Health_HEALTH_ALIVE {
			e.t.Fatalf("worker %s is %s and %s, want serving and alive", w, m.GetMembership(), m.GetHealth())
		}
	}
	// A third worker could take the machines this test steers.
	for name, m := range members {
		if name != e.workers[0] && name != e.workers[1] && m.GetPlacement() == vxclusterpb.Placement_PLACEMENT_INCLUDED {
			e.t.Fatalf("worker %s also takes machines; exclude it first", name)
		}
	}
}

// only makes worker the one that new machines go to. Machines already running
// stay where they are.
func (e *twoWorkers) only(worker string) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.vx.Cluster.Include(ctx, &clusterpb.IncludeRequest{Node: worker}); err != nil {
		e.t.Fatalf("include %s: %v", worker, err)
	}
	for _, w := range e.workers {
		if w == worker {
			continue
		}
		if _, err := e.vx.Cluster.Exclude(ctx, &clusterpb.ExcludeRequest{Node: w}); err != nil {
			e.t.Fatalf("exclude %s: %v", w, err)
		}
	}
	e.t.Logf("=== new machines now go only to %s", worker)
}

func (e *twoWorkers) includeBoth() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, w := range e.workers {
		if _, err := e.vx.Cluster.Include(ctx, &clusterpb.IncludeRequest{Node: w}); err != nil {
			e.t.Errorf("worker %s may still be excluded, run `vx node include %s`: %v", w, w, err)
		}
	}
}

// watch records which worker each of the app's machines is on until the test ends. Rehearsal
// machines are gone when their stage returns, so they must be seen during it.
func (e *twoWorkers) watch() {
	e.seen = map[string]*sighting{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			e.look(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	e.t.Cleanup(func() { cancel(); <-done })
}

func (e *twoWorkers) look(ctx context.Context) {
	a, err := e.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: &vxmachinepb.Matching{Labels: map[string]string{labelApp: realApp}}})
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.watchErr = err
		return
	}
	for _, m := range a.GetMachines() {
		if m.GetOn() == "" { // not placed yet
			continue
		}
		s := e.seen[m.GetId()]
		if s == nil {
			l := m.GetLabels()
			s = &sighting{name: m.GetName(), deployment: l[labelDeployment], purpose: l[labelPurpose], on: map[string]bool{}}
			e.seen[m.GetId()] = s
		}
		s.on[m.GetOn()] = true
	}
}

// assertRan checks that want machines of this deployment and purpose were
// seen, each on worker and nowhere else. That they ran is the stage's success.
func (e *twoWorkers) assertRan(r *run, purpose, worker string, want int) {
	e.t.Helper()
	e.look(context.Background()) // what is there now, whenever the watcher last looked
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for id, s := range e.seen {
		if s.deployment != r.deployment || s.purpose != purpose {
			continue
		}
		n++
		if len(s.on) != 1 || !s.on[worker] {
			e.t.Fatalf("%s machine %s (%s) was on %v, want only %s", purpose, id, s.name, s.on, worker)
		}
		e.t.Logf("%s machine %s (%s) ran on %s", purpose, id, s.name, worker)
	}
	if n != want {
		e.t.Fatalf("saw %d %s machines of %s, want %d (last watch error: %v)", n, purpose, r.deployment, want, e.watchErr)
	}
}

// assertOn checks with Machine.List that machine runs on worker now.
func (e *twoWorkers) assertOn(what, machine, worker string) {
	e.t.Helper()
	a, err := e.vx.Machine.List(context.Background(), &machinepb.ListRequest{On: &worker})
	if err != nil {
		e.t.Fatalf("list machines on %s: %v", worker, err)
	}
	for _, m := range a.GetMachines() {
		if m.GetId() != machine {
			continue
		}
		if m.GetOn() != worker || m.GetPhase() != vxmachinepb.Phase_PHASE_RUNNING {
			e.t.Fatalf("%s: %s is %s on %q, want running on %s", what, machine, m.GetPhase(), m.GetOn(), worker)
		}
		e.t.Logf("%s: %s runs on %s", what, machine, worker)
		return
	}
	e.t.Fatalf("%s: %s is not on %s", what, machine, worker)
}

// assertPointOf checks that the rollback point this deployment recorded was
// captured from machine.
func (e *twoWorkers) assertPointOf(r *run, machine string) {
	e.t.Helper()
	ctx := context.Background()
	id, ok, err := r.meta.GetDeploymentPluginMetadata(ctx, metaPoint)
	if err != nil || !ok {
		e.t.Fatalf("no rollback point recorded: %v", err)
	}
	pt, err := r.waitPoint(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	if pt.GetOf() != machine {
		e.t.Fatalf("point %s is of %s, want %s", id, pt.GetOf(), machine)
	}
}

// mainPort is the main port's id and public address.
func (e *twoWorkers) mainPort(r *run) string {
	e.t.Helper()
	p, err := r.findPort(context.Background(), portMain)
	if err != nil || p == nil {
		e.t.Fatalf("main port: %v, %v", p, err)
	}
	return fmt.Sprintf("%s %s:%d", p.GetId(), p.GetAddress(), p.GetPort())
}

func (e *twoWorkers) assertSamePort(r *run, want string) {
	e.t.Helper()
	if got := e.mainPort(r); got != want {
		e.t.Fatalf("the main port is now %s, want the same one, %s", got, want)
	}
}

// assertAnswer checks what the client machine gets through the main port.
func (e *twoWorkers) assertAnswer(r *run, prefix string) {
	e.t.Helper()
	got := e.get(r, "/")
	if !strings.HasPrefix(got, prefix) {
		e.t.Fatalf("the main port answers %q, want %q...", got, prefix)
	}
	e.t.Logf("the client gets %q through the main port", got)
}

// receipts is every payment the live app lists, without the first line, which
// names the version.
func (e *twoWorkers) receipts(r *run) string {
	e.t.Helper()
	_, rows, ok := strings.Cut(e.get(r, "/receipts"), "\n")
	if !ok {
		e.t.Fatal("/receipts lists nothing")
	}
	return rows
}
