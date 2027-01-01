package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	insidepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/inside"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// On virtax 0.1.30 the canary's first check often came before the app listened.
func TestCanaryWaitsUntilAppListens(t *testing.T) {
	e := newEnv(t)
	e.seedLive(t)
	e.c.starting = 3
	if err := e.step(t, StageCanary); err != nil {
		t.Fatalf("canary of an app that is still starting: %v", err)
	}
	if e.c.starting != 0 {
		t.Fatalf("%d refusals left: the canary did not wait", e.c.starting)
	}
}

// With no canary stage, promote is the first to meet the new machine.
func TestPromoteRoutesOnlyToListeningApp(t *testing.T) {
	e := newEnv(t)
	old := e.seedLive(t)
	e.c.starting = 1 << 30
	e.c.onRefuse = func(machine string) {
		e.c.machines[machine].Phase = vxmachinepb.Phase_PHASE_STOPPED
	}
	err := e.step(t, StagePromote)
	if err == nil || !strings.Contains(err.Error(), "before it listened") {
		t.Fatalf("promote err = %v, want the app stopped before it listened", err)
	}
	if got := e.mainTarget(t); got != old {
		t.Fatalf("main port routes to %s, want the old machine %s", got, old)
	}
}

// tunnels answers every tunnel with recv, in place of the fake cluster.
type tunnels struct {
	insidepb.InsideClient
	recv func(ctx context.Context) error
}

type tunnelStream struct {
	grpc.BidiStreamingClient[insidepb.TunnelRequest, insidepb.Chunk]
	recv func() error
}

func (tunnelStream) Send(*insidepb.TunnelRequest) error { return nil }
func (tunnelStream) CloseSend() error                   { return nil }
func (s tunnelStream) Recv() (*insidepb.Chunk, error)   { return nil, s.recv() }

func (c tunnels) Tunnel(ctx context.Context, _ ...grpc.CallOption) (grpc.BidiStreamingClient[insidepb.TunnelRequest, insidepb.Chunk], error) {
	return tunnelStream{recv: func() error { return c.recv(ctx) }}, nil
}

// gRPC can report the wait's own time limit just before the context does. That
// is not an app that accepted the connection, so the main port must not move.
func TestPromoteFailsWhenTimeRunsOutDuringDial(t *testing.T) {
	was := readyTimeout
	readyTimeout = dialTimeout / 2
	t.Cleanup(func() { readyTimeout = was })
	e := newEnv(t)
	old := e.seedLive(t)
	e.run.vx.Inside = tunnels{e.run.vx.Inside, func(context.Context) error {
		return status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}}
	if err := e.step(t, StagePromote); err == nil {
		t.Error("promote succeeded for an app that never listened")
	}
	if got := e.mainTarget(t); got != old {
		t.Errorf("main port routes to %s, want the old machine %s", got, old)
	}
}

func TestPromoteGivesUpOnAppThatNeverListens(t *testing.T) {
	shortReadyTimeout(t)
	e := newEnv(t)
	old := e.seedLive(t)
	e.c.starting = 1 << 30
	if err := e.step(t, StagePromote); err == nil {
		t.Error("promote succeeded for an app that never listened")
	}
	if got := e.mainTarget(t); got != old {
		t.Errorf("main port routes to %s, want the old machine %s", got, old)
	}
}

// An app that accepts a connection and says nothing is listening.
func TestPromoteAcceptsSilentApp(t *testing.T) {
	was := dialTimeout
	dialTimeout = 20 * time.Millisecond
	t.Cleanup(func() { dialTimeout = was })
	e := newEnv(t)
	old := e.seedLive(t)
	e.run.vx.Inside = tunnels{e.run.vx.Inside, func(ctx context.Context) error {
		<-ctx.Done()
		return status.FromContextError(ctx.Err()).Err()
	}}
	if err := e.step(t, StagePromote); err != nil {
		t.Fatal(err)
	}
	if got := e.mainTarget(t); got == old {
		t.Error("main port still routes to the old machine")
	}
}
