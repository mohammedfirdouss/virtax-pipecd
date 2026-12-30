package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pipe-cd/piped-plugin-sdk-go/unit"
	"google.golang.org/protobuf/proto"

	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

func init() { pollInterval = time.Millisecond }

type memMeta struct {
	mu sync.Mutex
	m  map[string]string
}

func (f *memMeta) GetDeploymentPluginMetadata(_ context.Context, k string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[k]
	return v, ok, nil
}

func (f *memMeta) PutDeploymentPluginMetadata(_ context.Context, k, v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[k] = v
	return nil
}

type memLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *memLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
}
func (l *memLog) Write(b []byte) (int, error)         { l.add(string(b)); return len(b), nil }
func (l *memLog) Info(s string)                       { l.add(s) }
func (l *memLog) Infof(f string, a ...interface{})    { l.add(fmt.Sprintf(f, a...)) }
func (l *memLog) Success(s string)                    { l.add(s) }
func (l *memLog) Successf(f string, a ...interface{}) { l.add(fmt.Sprintf(f, a...)) }
func (l *memLog) Error(s string)                      { l.add(s) }
func (l *memLog) Errorf(f string, a ...interface{})   { l.add(fmt.Sprintf(f, a...)) }

func (l *memLog) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// catProc answers what the plugin reads from /proc with cat.
func catProc(cmd []string) (string, bool) {
	switch strings.Join(cmd, " ") {
	case "cat /proc/meminfo":
		return meminfo, true
	case "cat /proc/mounts":
		return "/dev/vdb " + dataMount + " ext4 rw 0 0\n", true
	}
	return "", false
}

const dataMount = "/var/lib/notes"

const meminfo = "MemTotal: 1048576 kB\nMemAvailable: 786432 kB\n" // 256 MiB used

type env struct {
	c    *cluster
	run  *run
	meta *memMeta
	log  *memLog
}

// newEnv makes an in-memory cluster with the app network, and an HTTP server
// standing in for whatever the public ports route to.
func newEnv(t *testing.T) *env {
	c, vx := newCluster(t)
	e := &env{c: c, meta: &memMeta{m: map[string]string{}}, log: &memLog{}}
	c.portNumber = 30001
	c.exec = func(_ string, cmd []string) (int32, string) {
		if out, ok := catProc(cmd); ok {
			return 0, out
		}
		return 0, ""
	}
	e.run = &run{
		vx: vx,
		spec: &AppSpec{
			Name: "notes", Image: "ghcr.io/example/notes:v2", Port: 8080,
			Data:     &DataSpec{MountAt: dataMount},
			Rehearse: &RehearseSpec{Command: []string{"notes", "migrate"}},
			Canary:   &CanarySpec{HTTPPath: "/healthz", MaxMemoryMiB: 300, Duration: unit.Duration(5 * time.Millisecond), Interval: unit.Duration(time.Millisecond)},
		},
		target:     &DeployTargetConfig{Network: "web"},
		deployment: "dep-0002-abcdef",
		meta:       e.meta,
		log:        e.log,
	}
	return e
}

// seedLive makes v1 the way an earlier deployment would have left it: a
// running machine with a data disk and the main port routed to it.
func (e *env) seedLive(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	prev := *e.run
	prev.spec = &AppSpec{Name: "notes", Image: "ghcr.io/example/notes:v1", Port: 8080, Data: e.run.spec.Data}
	prev.deployment = "dep-0001-000000"
	m, err := prev.candidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prev.route(ctx, portMain, m.GetId()); err != nil {
		t.Fatal(err)
	}
	return m.GetId()
}

func (e *env) mainTarget(t *testing.T) string {
	t.Helper()
	p, err := e.run.findPort(context.Background(), portMain)
	if err != nil || p == nil {
		t.Fatalf("main port: %v, %v", p, err)
	}
	return p.GetTo().GetMachine()
}

// blockOf is the disk machine m has as block device name, and where it is mounted.
func (e *env) blockOf(m, name string) (disk, mountAt string) {
	for _, d := range e.c.machines[m].GetShape().GetDevices() {
		if b := d.GetBlock(); b != nil && b.GetName() == name {
			return b.GetDisk(), b.GetMountAt()
		}
	}
	return "", ""
}

func (e *env) step(t *testing.T, name string) error {
	t.Helper()
	return stages[name].exec(e.run, context.Background())
}

func TestReleaseThenRollbackFromPoint(t *testing.T) {
	e := newEnv(t)
	old := e.seedLive(t)
	oldData, _ := e.blockOf(old, dataDisk)

	for _, s := range []string{StagePoint, StageCanary, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	pointID := e.meta.m[metaPoint]
	if e.c.points[pointID].GetOf() != old {
		t.Fatalf("recorded point %q is not of the old machine %s", pointID, old)
	}
	cand := e.meta.m[metaCandidate]
	if got := e.mainTarget(t); got != cand || got == old {
		t.Fatalf("main port routes to %s, want the candidate %s", got, cand)
	}
	candData, mount := e.blockOf(cand, dataDisk)
	if mount != dataMount || e.c.copyOf[e.c.copyOf[candData]] != oldData {
		t.Fatalf("candidate data disk %s at %q, want a copy of the old machine's %s at %s", candData, mount, oldData, dataMount)
	}
	if _, ok := e.c.machines[old]; ok {
		t.Fatal("promote left the old machine running")
	}
	if !e.log.has("Memory 256 MiB of at most 300 MiB") {
		t.Fatal("canary did not read memory")
	}

	if err := e.step(t, StageRollback); err != nil {
		t.Fatal(err)
	}
	restored := e.mainTarget(t)
	if from := e.c.starts[restored].GetPoint().GetPoint(); from != pointID {
		t.Fatalf("main port routes to %s, started from point %q, want %q", restored, from, pointID)
	}
	if d, mount := e.blockOf(restored, dataDisk); mount != dataMount || e.c.copyOf[e.c.copyOf[d]] != oldData {
		t.Fatalf("restored data disk %s at %q, want a copy of the old machine's %s", d, mount, oldData)
	}
	if _, ok := e.c.machines[cand]; ok {
		t.Fatal("rollback left the failed machine")
	}
	if !e.log.has("Restored point " + pointID) {
		t.Fatalf("no restore timing in the log: %q", e.log.lines)
	}

	// Rolling back again converges on the same machine.
	if err := e.step(t, StageRollback); err != nil {
		t.Fatal(err)
	}
	if e.mainTarget(t) != restored {
		t.Fatal("a second rollback moved the main port")
	}
}

func TestFailedCanaryRollbackKeepsOldMachine(t *testing.T) {
	e := newEnv(t)
	old := e.seedLive(t)
	e.c.health = http.StatusInternalServerError

	if err := e.step(t, StagePoint); err != nil {
		t.Fatal(err)
	}
	err := e.step(t, StageCanary)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("canary err = %v, want a 500", err)
	}
	cand := e.meta.m[metaCandidate]
	if err := e.step(t, StageRollback); err != nil {
		t.Fatal(err)
	}
	if got := e.mainTarget(t); got != old {
		t.Fatalf("main port routes to %s, want the old machine %s", got, old)
	}
	if _, ok := e.c.machines[cand]; ok {
		t.Fatal("rollback left the canary machine")
	}
	for _, m := range e.c.machines {
		if m.Labels[labelPurpose] == purposeRestore {
			t.Fatal("rollback restored a point although the old machine still served")
		}
	}
}

func TestCanaryOverMemoryFails(t *testing.T) {
	e := newEnv(t)
	e.run.spec.Canary.MaxMemoryMiB = 100
	if err := e.step(t, StageCanary); err == nil || !strings.Contains(err.Error(), "over the 100 MiB limit") {
		t.Fatalf("err = %v", err)
	}
}

func TestRehearseRunsNewImageOnCopyOfLiveData(t *testing.T) {
	for name, tc := range map[string]struct {
		code    int32
		wantErr string
	}{
		"passes": {0, ""},
		"fails":  {3, "exit code 3"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			live := e.seedLive(t)
			liveShape := proto.Clone(e.c.machines[live].GetShape())
			liveBoot, _ := e.blockOf(live, "boot")
			liveData, _ := e.blockOf(live, dataDisk)
			appNet := e.c.machines[live].GetShape().GetDevices()[1].GetNet().GetNetwork()
			var box *vxclusterpb.Placed
			var ran []string
			synced := false
			e.c.exec = func(m string, cmd []string) (int32, string) {
				if out, ok := catProc(cmd); ok {
					return 0, out
				}
				if strings.Join(cmd, " ") == "sync" {
					// Live must flush before capture, or the data copy misses recent writes.
					synced = synced || m == live && len(e.c.points) == 0
					return 0, ""
				}
				ran = cmd
				box = proto.Clone(e.c.machines[m]).(*vxclusterpb.Placed)
				return tc.code, "migrated 3 tables\n"
			}
			e.c.serve = func(string, string, string) (int, string, error) {
				t.Error("an HTTP request was sent with no rehearse.smoke")
				return 200, "", nil
			}

			err := e.step(t, StageRehearse)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if !synced {
				t.Fatal("live was not flushed before it was captured")
			}
			if strings.Join(ran, " ") != "notes migrate" || box == nil || box.Id == live {
				t.Fatalf("ran %q in %v, want it in a machine other than live", ran, box)
			}

			// It boots the new version's image, not a copy of live's boot disk.
			oci := e.c.starts[box.Id].GetOci()
			if img := e.c.image[oci.GetDisk()]; img != "ghcr.io/example/notes:v2" {
				t.Fatalf("rehearsal boots %q, want the new image", img)
			}
			// Args must be set: virtax appends the image's CMD to a command given alone.
			if run := oci.GetInside().GetRun(); strings.Join(run.GetCommand(), " ") != "sleep" || strings.Join(run.GetArgs(), " ") != "1000000000" || run.GetStopSignal() != "KILL" {
				t.Fatalf("rehearsal machine runs %v, want it idle", oci.GetInside().GetRun())
			}
			var net *vxmachinepb.NetDevice
			var blocks []*vxmachinepb.BlockDevice
			for _, d := range box.GetShape().GetDevices() {
				if n := d.GetNet(); n != nil {
					net = n
				}
				if b := d.GetBlock(); b != nil {
					blocks = append(blocks, b)
					if e.c.copyOf[e.c.copyOf[b.GetDisk()]] == liveBoot {
						t.Fatal("the rehearsal has a copy of live's boot disk")
					}
				}
			}
			// The data disk is a copy of the frozen copy of live's data disk, at the app's path.
			if len(blocks) != 2 || blocks[1].GetName() != dataDisk || blocks[1].GetMountAt() != dataMount {
				t.Fatalf("block devices = %v, want boot and %s at %s", blocks, dataDisk, dataMount)
			}
			frozen := e.c.copyOf[blocks[1].GetDisk()]
			if e.c.copyOf[frozen] != liveData || frozen == liveData {
				t.Fatalf("data disk %s copies %s, want a copy of the point of live's %s", blocks[1].GetDisk(), frozen, liveData)
			}
			// It sits alone on a new network that lets nothing out.
			if net == nil || net.GetNetwork() == appNet {
				t.Fatalf("rehearsal net = %v, want a network other than %s", net, appNet)
			}
			if eg, ok := net.GetEgress().GetEgress().(*vxmachinepb.Egress_Everything); !ok || eg.Everything {
				t.Fatalf("rehearsal egress = %v, want none", net.GetEgress())
			}
			if !e.log.has("migrated 3 tables") {
				t.Fatal("command output is not in the stage log")
			}

			assertNothingLabelled(t, e.c, purposeRehearse)
			if e.mainTarget(t) != live || e.c.machines[live] == nil || !proto.Equal(e.c.machines[live].GetShape(), liveShape) {
				t.Fatal("rehearse touched the live machine")
			}
			if len(e.c.points) != 0 || len(e.c.machines) != 1 {
				t.Fatalf("left %d points and %d machines", len(e.c.points), len(e.c.machines))
			}
		})
	}
}

func TestDressRehearsalServesMigratedCopy(t *testing.T) {
	for name, tc := range map[string]struct {
		receipts int
		cancel   bool
		wantErr  string
	}{
		"passes":         {receipts: 200},
		"receipts break": {receipts: 500, wantErr: "dress rehearsal failed: GET /receipts answered 500 Internal Server Error, want 200"},
		"cancelled":      {receipts: 200, cancel: true, wantErr: "context canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			live := e.seedLive(t)
			liveShape := proto.Clone(e.c.machines[live].GetShape())
			appNet := e.c.machines[live].GetShape().GetDevices()[1].GetNet().GetNetwork()
			e.run.spec.Args = []string{"notes", "serve"}
			e.run.spec.Rehearse.Smoke = []SmokeCheck{
				{Path: "/healthz"},
				{Path: "/receipts", Contains: "3 receipts"},
				{Method: "POST", Path: "/notes?text=hi", Status: 201},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var idle, migrated string
			syncedAfterMigrate := false
			e.c.exec = func(m string, cmd []string) (int32, string) {
				if out, ok := catProc(cmd); ok {
					return 0, out
				}
				switch strings.Join(cmd, " ") {
				case "sync":
					syncedAfterMigrate = syncedAfterMigrate || m == idle && idle != ""
				case "notes migrate":
					idle = m
					migrated, _ = e.blockOf(m, dataDisk)
				}
				return 0, ""
			}
			var served *vxclusterpb.Placed
			var sent []string
			refused := 0
			e.c.serve = func(m, method, path string) (int, string, error) {
				e.c.mu.Lock()
				defer e.c.mu.Unlock()
				// Only a machine started with the app's args listens on its port.
				if strings.Join(e.c.starts[m].GetOci().GetInside().GetRun().GetArgs(), " ") != "notes serve" {
					return 0, "", fmt.Errorf("connection refused on %s", m)
				}
				// The app takes a moment to start listening.
				if refused < 2 {
					refused++
					return 0, "", fmt.Errorf("connection refused on %s", m)
				}
				if tc.cancel {
					cancel()
					return 0, "", fmt.Errorf("connection refused on %s", m)
				}
				served = proto.Clone(e.c.machines[m]).(*vxclusterpb.Placed)
				sent = append(sent, method+" "+path)
				switch path {
				case "/receipts":
					if tc.receipts != 200 {
						return tc.receipts, "receipt column overflow on row p5", nil
					}
					return 200, "3 receipts", nil
				case "/notes?text=hi":
					return 201, "created", nil
				}
				return 200, "ok", nil
			}

			err := stages[StageRehearse].exec(e.run, ctx)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if !syncedAfterMigrate {
				t.Fatal("the migrated data was not flushed before the idle machine was stopped")
			}

			if !tc.cancel {
				// The requests reach a second machine, not live or the idle one,
				// that runs the app's args on the migrated data disk and the
				// sealed network.
				if served == nil || served.Id == live || served.Id == idle {
					t.Fatalf("requests reached %v, want a machine other than live %s and idle %s", served, live, idle)
				}
				var net *vxmachinepb.NetDevice
				var data string
				for _, d := range served.GetShape().GetDevices() {
					if n := d.GetNet(); n != nil {
						net = n
					}
					if b := d.GetBlock(); b != nil && b.GetName() == dataDisk {
						data = b.GetDisk()
						if b.GetMountAt() != dataMount {
							t.Fatalf("data disk mounted at %q", b.GetMountAt())
						}
					}
				}
				if data == "" || data != migrated {
					t.Fatalf("serving machine has data disk %q, want the migrated copy %q", data, migrated)
				}
				if img := e.c.image[e.c.starts[served.Id].GetOci().GetDisk()]; img != "ghcr.io/example/notes:v2" {
					t.Fatalf("serving machine boots %q, want the new image", img)
				}
				if net == nil || net.GetNetwork() == appNet {
					t.Fatalf("serving net = %v, want a network other than %s", net, appNet)
				}
				if eg, ok := net.GetEgress().GetEgress().(*vxmachinepb.Egress_Everything); !ok || eg.Everything {
					t.Fatalf("serving egress = %v, want none", net.GetEgress())
				}
			}
			switch name {
			case "passes":
				if strings.Join(sent, ", ") != "GET /healthz, GET /receipts, POST /notes?text=hi" {
					t.Fatalf("sent %q", sent)
				}
				if !e.log.has("Dress rehearsal of ghcr.io/example/notes:v2 passed") {
					t.Fatalf("no pass line in the log: %q", e.log.lines)
				}
			case "receipts break":
				if strings.Join(sent, ", ") != "GET /healthz, GET /receipts" {
					t.Fatalf("sent %q, want it to stop at the failing request", sent)
				}
				if !e.log.has("GET /receipts answered 500 Internal Server Error: receipt column overflow on row p5") {
					t.Fatalf("the failing answer is not in the log: %q", e.log.lines)
				}
			}

			assertNothingLabelled(t, e.c, purposeRehearse)
			if e.mainTarget(t) != live || e.c.machines[live] == nil || !proto.Equal(e.c.machines[live].GetShape(), liveShape) {
				t.Fatal("the dress rehearsal touched the live machine")
			}
			if len(e.c.points) != 0 || len(e.c.machines) != 1 || len(e.c.networks) != 1 {
				t.Fatalf("left %d points, %d machines and %d networks", len(e.c.points), len(e.c.machines), len(e.c.networks))
			}
		})
	}
}

func TestRehearseNeedsLiveDataDisk(t *testing.T) {
	e := newEnv(t)
	prev := *e.run
	prev.spec = &AppSpec{Name: "notes", Image: "ghcr.io/example/notes:v1", Port: 8080}
	prev.deployment = "dep-0001-000000"
	m, err := prev.candidate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prev.route(context.Background(), portMain, m.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := e.step(t, StageRehearse); err == nil || !strings.Contains(err.Error(), "no \"data\" disk") {
		t.Fatalf("err = %v, want no data disk", err)
	}
	assertNothingLabelled(t, e.c, purposeRehearse)
}

func assertNothingLabelled(t *testing.T, c *cluster, purpose string) {
	t.Helper()
	for _, m := range c.machines {
		if m.Labels[labelPurpose] == purpose {
			t.Errorf("machine %s left", m.Id)
		}
	}
	for _, d := range c.disks {
		if d.Labels[labelPurpose] == purpose {
			t.Errorf("disk %s left", d.Id)
		}
	}
	for _, p := range c.points {
		if p.Labels[labelPurpose] == purpose {
			t.Errorf("point %s left", p.Id)
		}
	}
	for _, n := range c.networks {
		if n.Labels[labelPurpose] == purpose {
			t.Errorf("network %s left", n.Id)
		}
	}
}

func TestFirstDeployment(t *testing.T) {
	e := newEnv(t)
	for _, s := range []string{StageRehearse, StagePoint, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, ok := e.meta.m[metaPoint]; ok {
		t.Fatal("recorded a point with no live machine")
	}
	cand := e.meta.m[metaCandidate]
	if got := e.mainTarget(t); got != cand {
		t.Fatalf("main port routes to %q", got)
	}
	if d, mount := e.blockOf(cand, dataDisk); mount != dataMount || e.c.size[d] != 1024<<20 {
		t.Fatalf("first data disk %s at %q, size %d; want an empty 1 GiB disk at %s", d, mount, e.c.size[d], dataMount)
	}
	// With no point, a promoted first version stays in place.
	if err := e.step(t, StageRollback); err == nil {
		t.Fatal("want an error: nothing to roll back to")
	}
}

func TestStagesConvergeWhenRerun(t *testing.T) {
	e := newEnv(t)
	e.seedLive(t)
	for _, s := range []string{StagePoint, StagePoint, StageCanary, StageCanary, StagePromote, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var points, machines int
	for _, p := range e.c.points {
		if p.Labels[labelPurpose] == purposeRollback {
			points++
		}
	}
	for range e.c.machines {
		machines++
	}
	ports := map[string]int{}
	for _, p := range e.c.ports {
		ports[p.Labels[labelPort]]++
	}
	if points != 1 || len(e.c.points) != 1 || machines != 1 || ports[portMain] != 1 || ports[portCanary] != 0 {
		t.Fatalf("points=%d machines=%d ports=%v", points, machines, ports)
	}
}

// A promote that died after routing the main port, before removing the old
// machine, must still remove it when the stage runs again.
func TestPromoteRerunAfterPartialRunRemovesOldMachine(t *testing.T) {
	e := newEnv(t)
	old := e.seedLive(t)
	ctx := context.Background()
	if err := e.step(t, StagePoint); err != nil {
		t.Fatal(err)
	}
	m, err := e.run.candidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.run.route(ctx, portMain, m.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := e.step(t, StagePromote); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.c.machines[old]; ok {
		t.Errorf("old machine %s still exists after promote rerun", old)
	}
	if _, ok := e.c.machines[m.GetId()]; !ok {
		t.Errorf("promoted machine %s was removed", m.GetId())
	}
}
