package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	sdk "github.com/pipe-cd/piped-plugin-sdk-go"

	"github.com/mohammedfirdouss/virtax-pipecd/virtax"
)

const (
	StageRehearse = "VIRTAX_REHEARSE"
	StagePoint    = "VIRTAX_POINT"
	StageCanary   = "VIRTAX_CANARY"
	StagePromote  = "VIRTAX_PROMOTE"
	StageRestore  = "VIRTAX_RESTORE"
	StageRollback = "VIRTAX_ROLLBACK"
)

// stage is one entry of the registry: what a stage name runs.
type stage struct {
	description string
	rollback    bool
	exec        func(*run, context.Context) error
}

// stageOrder is the registry's key order, as FetchDefinedStages reports it.
var stageOrder = []string{StageRehearse, StagePoint, StageCanary, StagePromote, StageRestore, StageRollback}

var stages = map[string]stage{
	StageRehearse: {description: "Boot the new image on a copy of live data, on a sealed network, and run the rehearse command and any smoke requests", exec: (*run).rehearse},
	StagePoint:    {description: "Capture a point of the live machine for rollback", exec: (*run).point},
	StageCanary:   {description: "Start the new version behind the canary port and check it", exec: (*run).canary},
	StagePromote:  {description: "Route the main port to the new version and remove the old machine", exec: (*run).promote},
	StageRestore:  {description: "Start the kept point of the version in image and route the main port to it", exec: (*run).restore},
	StageRollback: {description: "Restore the recorded point and route the main port to it", rollback: true, exec: (*run).rollback},
}

type plugin struct{}

var _ sdk.DeploymentPlugin[struct{}, DeployTargetConfig, AppSpec] = (*plugin)(nil)

func (*plugin) FetchDefinedStages() []string { return stageOrder }

func (*plugin) BuildPipelineSyncStages(_ context.Context, _ *struct{}, in *sdk.BuildPipelineSyncStagesInput) (*sdk.BuildPipelineSyncStagesResponse, error) {
	out, err := planPipeline(in.Request.Stages, in.Request.Rollback)
	if err != nil {
		return nil, err
	}
	return &sdk.BuildPipelineSyncStagesResponse{Stages: out}, nil
}

// planPipeline keeps the requested stages at their indexes and, when asked,
// adds VIRTAX_ROLLBACK at the lowest index, as the SDK recommends.
func planPipeline(requested []sdk.StageConfig, rollback bool) ([]sdk.PipelineStage, error) {
	out := make([]sdk.PipelineStage, 0, len(requested)+1)
	for _, rs := range requested {
		s, ok := stages[rs.Name]
		if !ok {
			return nil, fmt.Errorf("unknown stage %q", rs.Name)
		}
		if s.rollback {
			return nil, fmt.Errorf("%s runs only as the rollback stage; leave it out of the pipeline", rs.Name)
		}
		out = append(out, sdk.PipelineStage{Index: rs.Index, Name: rs.Name, Metadata: map[string]string{}})
	}
	if rollback && len(requested) > 0 {
		first := slices.MinFunc(requested, func(a, b sdk.StageConfig) int { return a.Index - b.Index })
		out = append(out, sdk.PipelineStage{Index: first.Index, Name: StageRollback, Rollback: true, Metadata: map[string]string{}})
	}
	return out, nil
}

// BuildQuickSyncStages: capture a point, then promote (which makes the new
// machine itself when no canary did).
func (*plugin) BuildQuickSyncStages(_ context.Context, _ *struct{}, in *sdk.BuildQuickSyncStagesInput) (*sdk.BuildQuickSyncStagesResponse, error) {
	names := []string{StagePoint, StagePromote}
	if in.Request.Rollback {
		names = append(names, StageRollback)
	}
	out := make([]sdk.QuickSyncStage, 0, len(names))
	for _, n := range names {
		out = append(out, sdk.QuickSyncStage{
			Name:        n,
			Description: stages[n].description,
			Rollback:    stages[n].rollback,
			Metadata:    map[string]string{},
		})
	}
	return &sdk.BuildQuickSyncStagesResponse{Stages: out}, nil
}

func (*plugin) DetermineVersions(_ context.Context, _ *struct{}, in *sdk.DetermineVersionsInput[AppSpec]) (*sdk.DetermineVersionsResponse, error) {
	cfg, err := in.Request.DeploymentSource.AppConfig()
	if err != nil {
		return nil, err
	}
	spec := cfg.Spec
	return &sdk.DetermineVersionsResponse{Versions: []sdk.ArtifactVersion{{
		Name:    spec.Name,
		Version: imageTag(spec.Image),
		URL:     spec.Image,
	}}}, nil
}

// DetermineStrategy leaves the choice to piped's common logic.
func (*plugin) DetermineStrategy(context.Context, *struct{}, *sdk.DetermineStrategyInput[AppSpec]) (*sdk.DetermineStrategyResponse, error) {
	return nil, nil
}

func (*plugin) ExecuteStage(ctx context.Context, _ *struct{}, targets []*sdk.DeployTarget[DeployTargetConfig], in *sdk.ExecuteStageInput[AppSpec]) (*sdk.ExecuteStageResponse, error) {
	log := in.Client.LogPersister()
	if err := executeStage(ctx, targets, in); err != nil {
		log.Errorf("%s failed: %v", in.Request.StageName, err)
		return &sdk.ExecuteStageResponse{Status: sdk.StageStatusFailure}, nil
	}
	return &sdk.ExecuteStageResponse{Status: sdk.StageStatusSuccess}, nil
}

func executeStage(ctx context.Context, targets []*sdk.DeployTarget[DeployTargetConfig], in *sdk.ExecuteStageInput[AppSpec]) error {
	s, ok := stages[in.Request.StageName]
	if !ok {
		return fmt.Errorf("unknown stage %q", in.Request.StageName)
	}
	if len(targets) != 1 {
		return fmt.Errorf("want exactly one virtax deploy target, got %d", len(targets))
	}
	cfg, err := in.Request.TargetDeploymentSource.AppConfig()
	if err != nil {
		return err
	}
	target := targets[0].Config
	vx, err := dial(ctx, &target)
	if err != nil {
		return err
	}
	defer vx.Close()
	r := &run{
		vx:         vx,
		spec:       cfg.Spec,
		target:     &target,
		deployment: in.Request.Deployment.ID,
		meta:       in.Client,
		log:        in.Client.LogPersister(),
	}
	if running, err := in.Request.RunningDeploymentSource.AppConfig(); err == nil && running.Spec != nil {
		r.runningImage = running.Spec.Image
	}
	return s.exec(r, ctx)
}

func dial(ctx context.Context, c *DeployTargetConfig) (*virtax.Client, error) {
	if c.Address == "" {
		return nil, errors.New("deploy target: address is required")
	}
	key := os.Getenv(c.apiKeyEnv())
	if key == "" {
		return nil, fmt.Errorf("deploy target: environment variable %s holds no API key", c.apiKeyEnv())
	}
	var opts []virtax.Option
	switch {
	case c.Plaintext:
		opts = append(opts, virtax.Plaintext())
	case c.CAFile != "":
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("deploy target: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("deploy target: no certificate in %s", c.CAFile)
		}
		opts = append(opts, virtax.WithTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}))
	}
	return virtax.Dial(ctx, c.Address, key, opts...)
}

// imageTag is the tag or digest of an OCI reference, "latest" when it has none.
func imageTag(ref string) string {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[i+1:]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[i+1:]
	}
	return "latest"
}

func main() {
	p, err := sdk.NewPlugin("0.1.0", sdk.WithDeploymentPlugin[struct{}, DeployTargetConfig, AppSpec](&plugin{}))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
