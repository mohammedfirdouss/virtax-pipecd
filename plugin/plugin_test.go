package main

import (
	"context"
	"reflect"
	"testing"

	sdk "github.com/pipe-cd/piped-plugin-sdk-go"
)

type planned struct {
	Index    int
	Name     string
	Rollback bool
}

func flatten(ps []sdk.PipelineStage) []planned {
	out := make([]planned, len(ps))
	for i, p := range ps {
		out[i] = planned{p.Index, p.Name, p.Rollback}
	}
	return out
}

func TestPlanPipeline(t *testing.T) {
	// Indexes are the app's whole pipeline; other plugins own the gaps.
	req := []sdk.StageConfig{
		{Index: 1, Name: StageRehearse},
		{Index: 2, Name: StagePoint},
		{Index: 4, Name: StageCanary},
		{Index: 6, Name: StagePromote},
	}
	got, err := planPipeline(req, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []planned{
		{1, StageRehearse, false},
		{2, StagePoint, false},
		{4, StageCanary, false},
		{6, StagePromote, false},
		{1, StageRollback, true},
	}
	if !reflect.DeepEqual(flatten(got), want) {
		t.Fatalf("got %+v\nwant %+v", flatten(got), want)
	}

	got, err = planPipeline(req, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[3].Rollback {
		t.Fatalf("without rollback: %+v", flatten(got))
	}

	if got, _ := planPipeline(nil, true); len(got) != 0 {
		t.Fatalf("no stages should plan nothing, got %+v", flatten(got))
	}
}

func TestPlanPipelineRejects(t *testing.T) {
	if _, err := planPipeline([]sdk.StageConfig{{Index: 0, Name: "K8S_SYNC"}}, false); err == nil {
		t.Error("want an error for a stage the plugin does not define")
	}
	if _, err := planPipeline([]sdk.StageConfig{{Index: 0, Name: StageRollback}}, false); err == nil {
		t.Error("want an error for the rollback stage in the pipeline")
	}
}

func TestQuickSync(t *testing.T) {
	resp, err := (&plugin{}).BuildQuickSyncStages(context.Background(), nil, &sdk.BuildQuickSyncStagesInput{
		Request: sdk.BuildQuickSyncStagesRequest{Rollback: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range resp.Stages {
		names = append(names, s.Name)
		if s.Rollback != (s.Name == StageRollback) {
			t.Errorf("%s: rollback = %v", s.Name, s.Rollback)
		}
	}
	if !reflect.DeepEqual(names, []string{StagePoint, StagePromote, StageRollback}) {
		t.Fatalf("quick sync = %v", names)
	}
}

func TestRegistryCoversDefinedStages(t *testing.T) {
	defined := (&plugin{}).FetchDefinedStages()
	if len(defined) != len(stages) {
		t.Fatalf("defined %d stages, registry has %d", len(defined), len(stages))
	}
	for _, n := range defined {
		if _, ok := stages[n]; !ok {
			t.Errorf("%s has no executor", n)
		}
	}
}
