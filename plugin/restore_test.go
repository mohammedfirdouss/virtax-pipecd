package main

import (
	"slices"
	"strings"
	"testing"
)

func TestRestoreEarlierRelease(t *testing.T) {
	e := newEnv(t)
	e.seedLive(t)
	v2 := e.release(t, "dep-0002-abcdef", "ghcr.io/example/notes:v2")
	v2Data, _ := e.blockOf(v2, dataDisk)
	e.release(t, "dep-0003-abcdef", "ghcr.io/example/notes:v3")
	v4 := e.release(t, "dep-0004-abcdef", "ghcr.io/example/notes:v4")

	// Going back two releases: the app config names v2 again and runs
	// VIRTAX_POINT then VIRTAX_RESTORE.
	spec := *e.run.spec
	spec.Image = "ghcr.io/example/notes:v2"
	e.run.spec, e.run.deployment = &spec, "dep-0005-abcdef"
	e.meta.m = map[string]string{}
	for _, s := range []string{StagePoint, StageRestore} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	restored := e.mainTarget(t)
	from := e.c.starts[restored].GetPoint().GetPoint()
	if pt := e.c.points[from]; pt == nil || pt.GetOf() != v2 || pt.GetLabels()[labelVersion] != "v2" {
		t.Fatalf("main port routes to %s, started from point %q (%v), want the point of the v2 machine %s", restored, from, pt, v2)
	}
	if d, mount := e.blockOf(restored, dataDisk); mount != dataMount || e.c.copyOf[e.c.copyOf[d]] != v2Data {
		t.Fatalf("restored data disk %s at %q, want a copy of v2's %s at %s", d, mount, v2Data, dataMount)
	}
	if got := e.c.machines[restored].Labels[labelVersion]; got != "v2" {
		t.Fatalf("restored machine has version %q, want v2", got)
	}
	if _, ok := e.c.machines[v4]; ok {
		t.Fatal("restore left the v4 machine")
	}
	if len(e.c.machines) != 1 {
		t.Fatalf("%d machines, want only the restored one", len(e.c.machines))
	}
	if !e.log.has("Restored point "+from+" (version v2) as "+restored) || !e.log.has("and routed the main port to it in ") {
		t.Fatalf("no restore timing in the log: %q", e.log.lines)
	}
	// This deployment's point of v4 is kept, so the restore can be undone.
	if got := e.keptPoints(t); !slices.Equal(got, []string{"v4", "v3", "v2"}) {
		t.Fatalf("kept points of %v", got)
	}

	// Running it again converges on the same machine.
	if err := e.step(t, StageRestore); err != nil {
		t.Fatal(err)
	}
	if e.mainTarget(t) != restored || len(e.c.machines) != 1 {
		t.Fatalf("a second restore moved the main port or made a machine: %s, %d machines", e.mainTarget(t), len(e.c.machines))
	}

	// A failed restore deployment rolls back to v4 from its own point.
	if err := e.step(t, StageRollback); err != nil {
		t.Fatal(err)
	}
	back := e.mainTarget(t)
	if pt := e.c.points[e.c.starts[back].GetPoint().GetPoint()]; pt.GetOf() != v4 {
		t.Fatalf("rollback of the restore routes to %s, from a point of %s, want v4's %s", back, pt.GetOf(), v4)
	}
	if _, ok := e.c.machines[restored]; ok {
		t.Fatal("rollback left the restored machine")
	}
}

func TestRestoreUnknownVersionFails(t *testing.T) {
	e := newEnv(t)
	e.seedLive(t)
	e.release(t, "dep-0002-abcdef", "ghcr.io/example/notes:v2")
	live := e.release(t, "dep-0003-abcdef", "ghcr.io/example/notes:v3")

	spec := *e.run.spec
	spec.Image = "ghcr.io/example/notes:v9"
	e.run.spec, e.run.deployment = &spec, "dep-0004-abcdef"
	err := e.step(t, StageRestore)
	if err == nil || !strings.Contains(err.Error(), `no rollback point of version "v9" is kept; kept, newest first: v2 (`) ||
		!strings.Contains(err.Error(), "v1 (") {
		t.Fatalf("err = %v, want one naming v9 and the kept v2 and v1", err)
	}
	if e.mainTarget(t) != live || len(e.c.machines) != 1 {
		t.Fatal("a failed restore changed what serves")
	}
}

func TestRestoreWithNoPointsFails(t *testing.T) {
	e := newEnv(t)
	e.seedLive(t)
	if err := e.step(t, StageRestore); err == nil || !strings.Contains(err.Error(), "none of any other version") {
		t.Fatalf("err = %v", err)
	}
}
