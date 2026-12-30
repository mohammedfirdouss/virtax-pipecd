//go:build integration

package main

// TestReal runs every stage against a real virtax cluster, deployment by
// deployment, the way piped would, and checks the result by reading the
// cluster's state.
//
//	VIRTAX_ADDRESS=10.0.0.10:7400 VIRTAX_API_KEY=... \
//	VIRTAX_REGISTRY_CREDENTIAL=rgc_... PAYLANE_IMAGE=10.0.0.10:5000/paylane \
//	go test -tags integration -run TestReal -v -timeout 30m ./plugin
//
// It starts from an app with nothing in the cluster and removes the app's
// machines, ports, points and networks at the end.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pipe-cd/piped-plugin-sdk-go/unit"

	"github.com/mohammedfirdouss/virtax-pipecd/virtax"
	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	networkpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/network"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	portpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/port"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

const realApp = "paylane-it"

// realSmoke is what the dress rehearsal asks every PayLane release.
var realSmoke = []SmokeCheck{{Path: "/healthz", Contains: "ok"}, {Path: "/receipts", Contains: "receipts"}}

type realEnv struct {
	t      *testing.T
	vx     *virtax.Client
	target *DeployTargetConfig
	image  string
	// client is a machine that calls the app through its public port.
	client    string
	clientRun *run
}

func (e *realEnv) spec(tag string) *AppSpec {
	return &AppSpec{
		Name: realApp, Image: e.image + ":" + tag, Port: 8080, MemoryMiB: 512,
		Data:     &DataSpec{MountAt: "/var/lib/paylane", SizeMiB: 64},
		Rehearse: &RehearseSpec{Command: []string{"paylane", "migrate"}, Timeout: unit.Duration(time.Minute), Smoke: realSmoke},
		Canary: &CanarySpec{
			HTTPPath: "/healthz", MaxMemoryMiB: 200,
			Duration: unit.Duration(20 * time.Second), Interval: unit.Duration(2 * time.Second),
		},
	}
}

// deployment is one PipeCD deployment: its own id and plugin metadata.
func (e *realEnv) deployment(id, tag string) *run {
	return &run{
		vx: e.vx, spec: e.spec(tag), target: e.target, deployment: id,
		meta: &memMeta{m: map[string]string{}}, log: &testLog{t: e.t, prefix: id},
	}
}

func (e *realEnv) stage(r *run, name string) (time.Duration, error) {
	e.t.Helper()
	start := time.Now()
	e.t.Logf("[%s] --- %s (%s)", r.deployment, name, r.spec.Image)
	err := stages[name].exec(r, context.Background())
	d := time.Since(start)
	e.t.Logf("[%s] --- %s: %v in %s", r.deployment, name, errOr(err), d.Round(time.Millisecond))
	return d, err
}

func errOr(err error) string {
	if err == nil {
		return "ok"
	}
	return "FAILED: " + err.Error()
}

func (e *realEnv) must(r *run, names ...string) {
	e.t.Helper()
	for _, n := range names {
		if _, err := e.stage(r, n); err != nil {
			e.t.Fatalf("%s: %v", n, err)
		}
	}
}

// mainTarget is the machine the main port routes to, read from the cluster.
func (e *realEnv) mainTarget(r *run) string {
	e.t.Helper()
	p, err := r.findPort(context.Background(), portMain)
	if err != nil || p == nil {
		e.t.Fatalf("main port: %v, %v", p, err)
	}
	return p.GetTo().GetMachine()
}

// get fetches path through the main port, as a user would, from a client
// machine: the single-node cluster's ingress does not answer the host itself.
func (e *realEnv) get(r *run, path string) string { return e.wget(r, path) }

func (e *realEnv) post(r *run, path string) { e.wget(r, path, "--post-data=") }

func (e *realEnv) wget(r *run, path string, extra ...string) string {
	e.t.Helper()
	p, err := r.findPort(context.Background(), portMain)
	if err != nil || p == nil {
		e.t.Fatalf("main port: %v, %v", p, err)
	}
	url := "http://" + p.GetAddress() + ":" + itoa(p.GetPort()) + path
	cmd := append(append([]string{"wget", "-q", "-T", "3", "-O", "-"}, extra...), url)
	var last string
	for range 20 {
		res, err := e.clientRun.exec(context.Background(), e.client, cmd)
		if err == nil && res.ok() {
			return strings.TrimSpace(res.output)
		}
		last = fmt.Sprint(res, err, res.output)
		time.Sleep(500 * time.Millisecond)
	}
	e.t.Fatalf("GET %s: %s", url, last)
	return ""
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

// machines lists the app's machines by purpose label, from the cluster.
func (e *realEnv) machines() map[string]string {
	e.t.Helper()
	a, err := e.vx.Machine.List(context.Background(), &machinepb.ListRequest{Matching: &vxmachinepb.Matching{Labels: map[string]string{labelApp: realApp}}})
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range a.GetMachines() {
		out[m.GetId()] = m.GetLabels()[labelPurpose] + "/" + m.GetPhase().String()
	}
	e.t.Logf("machines of %s: %v", realApp, out)
	return out
}

func (e *realEnv) assertNoLeftovers(purpose string) {
	e.t.Helper()
	ctx := context.Background()
	m := &vxmachinepb.Matching{Labels: map[string]string{labelApp: realApp, labelPurpose: purpose}}
	ms, err1 := e.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: m})
	ds, err2 := e.vx.Disk.List(ctx, &diskpb.ListRequest{Matching: m})
	ps, err3 := e.vx.Point.List(ctx, &pointpb.ListRequest{Matching: m})
	ns, err4 := e.vx.Network.List(ctx, &networkpb.ListRequest{Matching: m})
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		e.t.Fatal(err)
	}
	if n := len(ms.GetMachines()) + len(ds.GetDisks()) + len(ps.GetPoints()) + len(ns.GetNetworks()); n != 0 {
		e.t.Errorf("%s left: machines %v, disks %v, points %v, networks %v", purpose, ms.GetMachines(), ds.GetDisks(), ps.GetPoints(), ns.GetNetworks())
	}
}

func TestReal(t *testing.T) {
	addr, key, image := os.Getenv("VIRTAX_ADDRESS"), os.Getenv("VIRTAX_API_KEY"), os.Getenv("PAYLANE_IMAGE")
	if addr == "" || key == "" || image == "" {
		t.Skip("set VIRTAX_ADDRESS, VIRTAX_API_KEY and PAYLANE_IMAGE")
	}
	target := &DeployTargetConfig{
		Address: addr, Plaintext: true, Network: realApp,
		RegistryCredential: os.Getenv("VIRTAX_REGISTRY_CREDENTIAL"),
	}
	vx, err := dial(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer vx.Close()
	e := &realEnv{t: t, vx: vx, target: target, image: image}
	e.cleanup()
	defer e.cleanup()
	// The client is its own app, so promote's cleanup of replaced release
	// machines never touches it.
	e.clientRun = e.deployment("client", "v1")
	e.clientRun.spec.Name += "-client"
	e.clientRun.spec.Args = []string{"sleep", "1000000"}
	e.clientRun.spec.Data = nil
	c, err := e.clientRun.candidate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.client = c.GetId()

	// (a) First deployment of v1: nothing is live, so rehearse and point skip.
	d1 := e.deployment("dep-1-v1", "v1")
	e.must(d1, StageRehearse, StagePoint, StagePromote)
	v1 := e.mainTarget(d1)
	if got := e.get(d1, "/"); !strings.Contains(got, "PayLane v1") {
		t.Fatalf("main port answers %q", got)
	}
	e.post(d1, "/?amount=42.00")
	t.Logf("v1 serves through the main port: %s", e.get(d1, "/"))

	// (b) v2's migration cannot read imported rows: rehearse boots v2 on a
	// copy of live's data disk and fails there, and live is untouched.
	d2 := e.deployment("dep-2-v2", "v2")
	if _, err := e.stage(d2, StageRehearse); err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("rehearse of v2: err = %v, want exit code 1", err)
	}
	if !d2.log.(*testLog).has("cannot parse amount") {
		t.Fatal("the migration's error is not in the stage log")
	}
	e.assertNoLeftovers(purposeRehearse)
	if got := e.mainTarget(d2); got != v1 {
		t.Fatalf("main port moved to %s", got)
	}
	if got := e.get(d2, "/"); !strings.Contains(got, "PayLane v1, ledger schema 1, 6 payments") {
		t.Fatalf("live changed after a failed rehearsal: %q", got)
	}

	// (c) v2.1 passes rehearse but leaks: the canary fails on memory and the
	// rollback removes the canary, leaving v1 serving.
	d3 := e.deployment("dep-3-v2.1", "v2.1")
	e.must(d3, StageRehearse, StagePoint)
	if _, err := e.stage(d3, StageCanary); err == nil || !strings.Contains(err.Error(), "MiB limit") {
		t.Fatalf("canary of v2.1: err = %v, want over the memory limit", err)
	}
	e.must(d3, StageRollback)
	if got := e.mainTarget(d3); got != v1 {
		t.Fatalf("after rollback the main port routes to %s, want v1 %s", got, v1)
	}
	e.machines()

	// (d) v2.2 is good: promoted.
	d4 := e.deployment("dep-4-v2.2", "v2.2")
	e.must(d4, StageRehearse, StagePoint, StageCanary, StagePromote)
	v22 := e.mainTarget(d4)
	if v22 == v1 {
		t.Fatal("promote did not move the main port")
	}
	if got := e.get(d4, "/healthz"); got != "ok v2.2" {
		t.Fatalf("main port answers %q", got)
	}
	// v2.2 started on a copy of v1's data disk and migrated it on start.
	if got := e.get(d4, "/"); !strings.Contains(got, "PayLane v2.2, ledger schema 2, 6 payments") {
		t.Fatalf("v2.2 did not carry the live ledger: %q", got)
	}
	if _, err := vx.Machine.Get(context.Background(), &machinepb.GetRequest{Machine: v1}); !notFound(err) {
		t.Fatalf("v1 machine still there after promote: %v", err)
	}
	e.machines()

	// (e) Forced rollback of deployment 4 after promote: restore the point
	// captured before it, with v1's memory and ledger.
	took, err := e.stage(d4, StageRollback)
	if err != nil {
		t.Fatal(err)
	}
	restored := e.mainTarget(d4)
	if restored == v22 {
		t.Fatal("rollback left the main port on v2.2")
	}
	got := e.get(d4, "/")
	if !strings.Contains(got, "PayLane v1, ledger schema 1, 6 payments") {
		t.Fatalf("restored machine answers %q", got)
	}
	t.Logf("restored v1 from the point in %s (stage time); it answers %q", took.Round(time.Millisecond), got)
	e.machines()

	// (f) v2.4's migration passes, but its /receipts fails on the imported
	// row of the live ledger: the dress rehearsal catches it, and live is
	// untouched.
	d5 := e.deployment("dep-5-v2.4", "v2.4")
	if _, err := e.stage(d5, StageRehearse); err == nil || !strings.Contains(err.Error(), "GET /receipts answered 500") {
		t.Fatalf("rehearse of v2.4: err = %v, want GET /receipts answered 500", err)
	}
	if !d5.log.(*testLog).has("migrated 6 rows") || !d5.log.(*testLog).has("does not fit the 6-character receipt column") {
		t.Fatal("the migration's output or the failing answer is not in the stage log")
	}
	e.assertNoLeftovers(purposeRehearse)
	if got := e.mainTarget(d5); got != restored {
		t.Fatalf("main port moved to %s", got)
	}
}

// cleanup removes everything of the app: machines, disks, points, networks
// and ports.
func (e *realEnv) cleanup() {
	ctx := context.Background()
	c := &run{vx: e.vx, spec: e.spec("v1"), target: e.target, log: &testLog{t: e.t, prefix: "cleanup"}}
	a, err := e.vx.Port.List(ctx, &portpb.ListRequest{Matching: &vxmachinepb.Matching{Labels: c.labels()}})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, p := range a.GetPorts() {
		if _, err := e.vx.Port.Release(ctx, &portpb.ReleaseRequest{Port: p.GetId()}); err != nil {
			e.t.Errorf("release port %s: %v", p.GetId(), err)
		}
	}
	if err := c.removeLabelled(ctx, c.labels()); err != nil {
		e.t.Errorf("cleanup: %v", err)
	}
	c.spec.Name += "-client"
	if err := c.removeLabelled(ctx, c.labels()); err != nil {
		e.t.Errorf("cleanup client: %v", err)
	}
}

type testLog struct {
	memLog
	t      *testing.T
	prefix string
}

func (l *testLog) add(s string) {
	l.memLog.add(s)
	l.t.Logf("[%s] %s", l.prefix, strings.TrimRight(s, "\n"))
}
func (l *testLog) Write(b []byte) (int, error)         { l.add(string(b)); return len(b), nil }
func (l *testLog) Info(s string)                       { l.add(s) }
func (l *testLog) Infof(f string, a ...interface{})    { l.add(fmt.Sprintf(f, a...)) }
func (l *testLog) Success(s string)                    { l.add(s) }
func (l *testLog) Successf(f string, a ...interface{}) { l.add(fmt.Sprintf(f, a...)) }
func (l *testLog) Error(s string)                      { l.add(s) }
func (l *testLog) Errorf(f string, a ...interface{})   { l.add(fmt.Sprintf(f, a...)) }
