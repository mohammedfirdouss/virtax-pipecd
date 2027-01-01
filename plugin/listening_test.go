package main

import (
	"strings"
	"testing"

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
