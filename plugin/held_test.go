package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"

	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	insidepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/inside"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// refused is how virtax refuses a call: a code, a sentence and one detail.
func refused(t *testing.T, code codes.Code, why string, detail protoadapt.MessageV1) error {
	t.Helper()
	s, err := status.New(code, why).WithDetails(detail)
	if err != nil {
		t.Fatal(err)
	}
	return s.Err()
}

func heldByWorker0(t *testing.T) error {
	return refused(t, codes.FailedPrecondition, "a worker has not let the disk go yet",
		&vxmachinepb.DiskNotLetGo{Disk: "dsk_1", Worker: "worker-0"})
}

func shortReadyTimeout(t *testing.T) {
	was := readyTimeout
	readyTimeout = 30 * time.Millisecond
	t.Cleanup(func() { readyTimeout = was })
}

func TestRetryHeldUntilLetGo(t *testing.T) {
	e := newEnv(t)
	calls := 0
	err := e.run.retryHeld(context.Background(), "remove disk dsk_1", func() error {
		if calls++; calls <= 3 {
			return heldByWorker0(t)
		}
		return nil
	})
	if err != nil || calls != 4 {
		t.Fatalf("got %v after %d calls, want success on the 4th", err, calls)
	}
	want := "Waiting to remove disk dsk_1: worker-0 has not let disk dsk_1 go yet"
	if len(e.log.lines) != 1 || e.log.lines[0] != want {
		t.Fatalf("log %q, want %q once", e.log.lines, want)
	}
}

func TestRetryHeldReturnsOtherErrorsAtOnce(t *testing.T) {
	for name, refusal := range map[string]error{
		"in use":       refused(t, codes.FailedPrecondition, "in use", &vxmachinepb.DiskInUse{Disk: "dsk_1", Machine: "mch_1"}),
		"lost":         refused(t, codes.FailedPrecondition, "lost", &vxmachinepb.DiskLost{Disk: "dsk_1", Worker: "worker-0"}),
		"not whole":    refused(t, codes.FailedPrecondition, "not whole", &vxmachinepb.DiskNotWhole{Disk: "dsk_1"}),
		"no detail":    status.Error(codes.FailedPrecondition, "no"),
		"not a status": errors.New("no"),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			calls := 0
			err := e.run.retryHeld(context.Background(), "x", func() error { calls++; return refusal })
			if err != refusal || calls != 1 || len(e.log.lines) != 0 {
				t.Fatalf("got %v after %d calls, log %q; want %v after 1 and no log", err, calls, e.log.lines, refusal)
			}
		})
	}
}

func TestRetryHeldGivesUp(t *testing.T) {
	shortReadyTimeout(t)
	e := newEnv(t)
	held := func() error { return heldByWorker0(t) }

	err := e.run.retryHeld(context.Background(), "x", held)
	if !errors.Is(err, context.DeadlineExceeded) || notLetGo(err) == nil || !strings.Contains(err.Error(), "worker-0 still holds disk dsk_1") {
		t.Fatalf("got %v, want a timeout that names the worker and keeps the refusal", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.run.retryHeld(ctx, "x", held); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the stage's cancellation", err)
	}
}

// heldDisks refuses the first few of each kind of call that needs a disk let go.
type heldDisks struct {
	t       *testing.T
	refuse  int
	refused map[string]int
}

func (h *heldDisks) check(call string) error {
	if h.refused[call] >= h.refuse {
		return nil
	}
	h.refused[call]++
	return heldByWorker0(h.t)
}

type heldMachineClient struct {
	machinepb.MachineClient
	h *heldDisks
}

func (c heldMachineClient) Create(ctx context.Context, r *machinepb.CreateRequest, o ...grpc.CallOption) (*vxclusterpb.Placed, error) {
	if err := c.h.check("create"); err != nil {
		return nil, err
	}
	return c.MachineClient.Create(ctx, r, o...)
}

func (c heldMachineClient) Capture(ctx context.Context, r *machinepb.CaptureRequest, o ...grpc.CallOption) (*vxmachinepb.Point, error) {
	if err := c.h.check("capture"); err != nil {
		return nil, err
	}
	return c.MachineClient.Capture(ctx, r, o...)
}

type heldDiskClient struct {
	diskpb.DiskClient
	h *heldDisks
}

func (c heldDiskClient) Copy(ctx context.Context, r *diskpb.CopyRequest, o ...grpc.CallOption) (*vxmachinepb.Disk, error) {
	if err := c.h.check("copy"); err != nil {
		return nil, err
	}
	return c.DiskClient.Copy(ctx, r, o...)
}

func (c heldDiskClient) Remove(ctx context.Context, r *diskpb.RemoveRequest, o ...grpc.CallOption) (*diskpb.RemoveAnswer, error) {
	if err := c.h.check("remove"); err != nil {
		return nil, err
	}
	return c.DiskClient.Remove(ctx, r, o...)
}

// refuseNext makes the next calls of each kind in e be refused, and puts every
// machine there is on worker-0.
func refuseNext(t *testing.T, e *env) *heldDisks {
	h := &heldDisks{t: t, refuse: 3, refused: map[string]int{}}
	e.run.vx.Machine = heldMachineClient{e.run.vx.Machine, h}
	e.run.vx.Disk = heldDiskClient{e.run.vx.Disk, h}
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	for _, m := range e.c.machines {
		m.On = proto.String("worker-0")
	}
	return h
}

func wantRefused(t *testing.T, h *heldDisks, calls ...string) {
	t.Helper()
	for _, c := range calls {
		if h.refused[c] != h.refuse {
			t.Errorf("%s was refused %d times, want %d", c, h.refused[c], h.refuse)
		}
	}
}

func TestStagesWaitForHeldDisks(t *testing.T) {
	e := newEnv(t)
	old := e.seedLive(t)
	oldData, _ := e.blockOf(old, dataDisk)

	h := refuseNext(t, e)
	if err := e.run.rehearse(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, h, "capture", "copy", "create", "remove")
	if !e.log.has("of the live machine " + old + " on worker-0") {
		t.Errorf("the rehearsal does not name the live machine's worker: %q", e.log.lines)
	}

	if err := e.run.point(context.Background()); err != nil {
		t.Fatal(err)
	}
	h = refuseNext(t, e)
	if err := e.run.promote(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, h, "create", "remove")
	if _, ok := e.c.disks[oldData]; ok {
		t.Errorf("the old machine's data disk %s is left", oldData)
	}
	if !e.log.has("Removed the old machine " + old + " on worker-0") {
		t.Errorf("promote does not name the old machine's worker: %q", e.log.lines)
	}

	h = refuseNext(t, e)
	if err := e.run.rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, h, "copy", "create", "remove")
}

func TestWhere(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	m := e.seedLive(t)
	if got := e.run.where(ctx, m); got != "" {
		t.Errorf("a machine with no worker: %q", got)
	}
	if got := e.run.where(ctx, "mch_none"); got != "" {
		t.Errorf("no such machine: %q", got)
	}
	e.c.machines[m].On = proto.String("worker-1")
	if got := e.run.where(ctx, m); got != " on worker-1" {
		t.Errorf("got %q", got)
	}
}

func TestWaitPhaseTimeoutSaysWhatItWaitsFor(t *testing.T) {
	shortReadyTimeout(t)
	e := newEnv(t)
	m := e.seedLive(t)
	p := e.c.machines[m]
	p.Phase = vxmachinepb.Phase_PHASE_STOPPED
	p.Waiting = proto.String("no worker has 2 GiB free")
	err := e.run.waitPhase(context.Background(), m, vxmachinepb.Phase_PHASE_RUNNING)
	if status.Code(err) != codes.DeadlineExceeded && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a timeout", err)
	}
	if !strings.Contains(err.Error(), "waiting for: no worker has 2 GiB free") {
		t.Fatalf("%v does not say what the machine waits for", err)
	}
}

// quickInside ends every exec before the plugin has said it types nothing.
type quickInside struct{ insidepb.InsideClient }

func (c quickInside) Exec(ctx context.Context, o ...grpc.CallOption) (grpc.BidiStreamingClient[insidepb.ExecRequest, insidepb.Written], error) {
	s, err := c.InsideClient.Exec(ctx, o...)
	return quickExec{s}, err
}

type quickExec struct {
	grpc.BidiStreamingClient[insidepb.ExecRequest, insidepb.Written]
}

func (s quickExec) Send(r *insidepb.ExecRequest) error {
	if r.GetTyped() != nil {
		return io.EOF // what gRPC gives a Send on a call that has ended
	}
	return s.BidiStreamingClient.Send(r)
}

func TestExecOfACommandThatEndsAtOnce(t *testing.T) {
	e := newEnv(t)
	m := e.seedLive(t)
	e.c.exec = func(string, []string) (int32, string) { return 3, "done" }
	e.run.vx.Inside = quickInside{e.run.vx.Inside}
	res, err := e.run.exec(context.Background(), m, []string{"sync"})
	if err != nil || res.code != 3 || res.output != "done" {
		t.Fatalf("got %+v, %v; want exit code 3 and its output", res, err)
	}
}

// stuckDisks never lets the first two disks it is asked to remove go.
type stuckDisks struct {
	diskpb.DiskClient
	t     *testing.T
	stuck map[string]bool
}

func (c stuckDisks) Remove(ctx context.Context, r *diskpb.RemoveRequest, o ...grpc.CallOption) (*diskpb.RemoveAnswer, error) {
	if len(c.stuck) < 2 {
		c.stuck[r.GetDisk()] = true
	}
	if c.stuck[r.GetDisk()] {
		return nil, heldByWorker0(c.t)
	}
	return c.DiskClient.Remove(ctx, r, o...)
}

// A disk whose worker is down must not keep the rest of a rehearsal, which
// holds copies of live data, from being removed.
func TestCleanupRemovesEverythingButStuckDisks(t *testing.T) {
	shortReadyTimeout(t)
	e := newEnv(t)
	live := e.seedLive(t)
	ctx := context.Background()
	labels := e.run.deploymentLabels(purposeRehearse)
	pt, err := e.run.capture(ctx, live, "x", labels)
	if err != nil {
		t.Fatal(err)
	}
	disks := len(e.c.disks)
	for _, name := range []string{"a", "b", "c", "d"} {
		if _, err := e.run.copyData(ctx, pt, name, labels); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.c.disks) != disks+4 {
		t.Fatalf("%d disks, want %d", len(e.c.disks), disks+4)
	}
	networks := len(e.c.networks)
	if _, err := e.run.ensureNetwork(ctx, "sealed", labels); err != nil {
		t.Fatal(err)
	}
	stuck := map[string]bool{}
	e.run.vx.Disk = stuckDisks{e.run.vx.Disk, t, stuck}

	cctx, cancel := context.WithTimeout(ctx, readyTimeout/2)
	defer cancel()
	if err := e.run.removeLabelled(cctx, labels); err == nil {
		t.Error("no error for the disks left behind")
	}
	for id := range stuck {
		if _, ok := e.c.disks[id]; !ok {
			t.Errorf("stuck disk %s is gone", id)
		}
		delete(e.c.disks, id)
	}
	if len(e.c.disks) > disks {
		t.Errorf("%d disks left besides the stuck ones, want at most %d", len(e.c.disks), disks)
	}
	if _, ok := e.c.points[pt.GetId()]; ok {
		t.Error("the rehearsal's point was left behind")
	}
	if len(e.c.networks) != networks {
		t.Errorf("%d networks, want %d", len(e.c.networks), networks)
	}
}

type noPointList struct{ pointpb.PointClient }

func (noPointList) List(context.Context, *pointpb.ListRequest, ...grpc.CallOption) (*pointpb.ListAnswer, error) {
	return nil, status.Error(codes.Unavailable, "no")
}

// One list that fails must not end the cleanup before held disks are let go.
func TestCleanupWaitsForHeldDisksWhenAListFails(t *testing.T) {
	e := newEnv(t)
	live := e.seedLive(t)
	ctx := context.Background()
	labels := e.run.deploymentLabels(purposeRehearse)
	pt, err := e.run.capture(ctx, live, "x", labels)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.run.copyData(ctx, pt, "a", labels); err != nil {
		t.Fatal(err)
	}
	disks := len(e.c.disks)
	h := &heldDisks{t: t, refuse: 2, refused: map[string]int{}}
	e.run.vx.Disk = heldDiskClient{e.run.vx.Disk, h}
	e.run.vx.Point = noPointList{e.run.vx.Point}
	if err := e.run.removeLabelled(ctx, labels); err == nil || !strings.Contains(err.Error(), "list points") {
		t.Errorf("err = %v, want the failed list", err)
	}
	if len(e.c.disks) >= disks {
		t.Errorf("%d disks, want fewer than %d: the held disk was left behind", len(e.c.disks), disks)
	}
}
