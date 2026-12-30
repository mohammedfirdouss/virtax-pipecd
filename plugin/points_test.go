package main

import (
	"context"
	"slices"
	"testing"
)

// release runs a whole release of image as deployment dep, the way a commit of
// a new image tag would, and returns the machine it promoted.
func (e *env) release(t *testing.T, dep, image string) string {
	t.Helper()
	spec := *e.run.spec
	spec.Image = image
	e.run.spec, e.run.deployment = &spec, dep
	e.meta.m = map[string]string{}
	for _, s := range []string{StagePoint, StageCanary, StagePromote} {
		if err := e.step(t, s); err != nil {
			t.Fatalf("%s of %s: %v", s, image, err)
		}
	}
	return e.mainTarget(t)
}

// keptPoints is the version label of every rollback point, newest first.
func (e *env) keptPoints(t *testing.T) []string {
	t.Helper()
	ps, err := e.run.rollbackPoints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var vs []string
	for _, p := range ps {
		vs = append(vs, p.GetLabels()[labelVersion])
	}
	return vs
}

func TestPromoteKeepsNewestPoints(t *testing.T) {
	for name, tc := range map[string]struct {
		keep uint32
		want []string
	}{
		"default keeps 3": {0, []string{"v4", "v3", "v2"}},
		"keepPoints 1":    {1, []string{"v4"}},
		"keepPoints 9":    {9, []string{"v4", "v3", "v2", "v1"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.run.spec.KeepPoints = tc.keep
			e.seedLive(t)
			for i, v := range []string{"v2", "v3", "v4", "v5"} {
				e.release(t, "dep-000"+string(rune('2'+i))+"-abcdef", "ghcr.io/example/notes:"+v)
			}
			// Each point is of the version live before its release.
			if got := e.keptPoints(t); !slices.Equal(got, tc.want) {
				t.Fatalf("kept points of %v, want %v", got, tc.want)
			}
			if len(e.c.points) != len(tc.want) {
				t.Fatalf("%d points in the cluster, want %d", len(e.c.points), len(tc.want))
			}
		})
	}
}

// A live machine made before versions were labelled takes its version from
// the running deployment's config.
func TestPointOfUnlabelledLiveUsesRunningVersion(t *testing.T) {
	e := newEnv(t)
	live := e.seedLive(t)
	delete(e.c.machines[live].Labels, labelVersion)
	e.run.runningImage = "ghcr.io/example/notes:v1"
	if err := e.step(t, StagePoint); err != nil {
		t.Fatal(err)
	}
	if got := e.c.points[e.meta.m[metaPoint]].GetLabels()[labelVersion]; got != "v1" {
		t.Fatalf("point version %q, want v1", got)
	}
}
