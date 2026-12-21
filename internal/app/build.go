package app

import (
	"os/exec"
	"strings"

	"github.com/mistakeknot/Remontoire/internal/adapters"
	"github.com/mistakeknot/Remontoire/internal/cycle"
	"github.com/mistakeknot/Remontoire/internal/harness"
)

func New(cfg Config) (*Application, error) {
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	runner := adapters.ExecRunner{DefaultMaxOutputBytes: 8 << 20}
	intercore := &adapters.Intercore{Binary: cfg.IntercoreBinary, Dir: cfg.ProjectDir, Runner: runner}
	beads := &adapters.Beads{Binary: cfg.BeadsBinary, Dir: cfg.BacklogDir, Runner: runner}
	ockham := &adapters.Ockham{Binary: cfg.OckhamBinary, Dir: cfg.ProjectDir, Runner: runner}
	roadmap := &adapters.Roadmap{
		BashBinary: cfg.BashBinary, ScriptPath: cfg.RoadmapScriptPath, Dir: cfg.ProjectDir,
		OutputPath: cfg.RoadmapPath, Runner: runner,
	}
	worktrees := &adapters.GitWorktrees{GitBinary: cfg.GitBinary, Root: cfg.WorktreeRoot, Runner: runner}
	codex := &harness.Codex{Binary: cfg.CodexBinary, Model: cfg.CodexModel, Runner: runner}
	claude := &harness.Claude{Binary: cfg.ClaudeBinary, Model: cfg.ClaudeModel, Runner: runner}
	t3 := &harness.T3{
		Binary: cfg.T3Binary, Provider: cfg.T3Provider, Model: cfg.T3Model, BaseDir: cfg.T3BaseDir,
		Options: append([]string(nil), cfg.T3Options...), ProjectDir: cfg.ProjectDir, Runner: runner,
	}
	t3.Archive = harness.T3Archiver{Binary: cfg.T3Binary, BaseDir: cfg.T3BaseDir, Runner: runner}.Archive
	// T3 cannot execute in an isolated worktree, and it reviews only when the
	// configuration selects and validates it.
	executors := map[string]cycle.Executor{"codex": codex, "claude": claude}
	reviewers := map[string]cycle.Reviewer{"codex": codex, "claude": claude}
	if cfg.usesT3() {
		reviewers["t3"] = t3
	}
	var judge cycle.Judge
	switch {
	case strings.EqualFold(cfg.JudgeBackend, "claude"):
		judge = claude
	case strings.EqualFold(cfg.JudgeBackend, "t3"):
		judge = t3
	default:
		judge = codex
	}
	store := cycle.FileStore{Root: cfg.ArtifactRoot}
	service := &cycle.Service{
		Config: cycle.Config{
			Portfolio: cfg.Portfolio, ProjectDir: cfg.ProjectDir, ArtifactRoot: cfg.ArtifactRoot,
			JudgmentSchemaPath: cfg.JudgmentSchemaPath, ExecutionSchemaPath: cfg.ExecutionSchemaPath,
			ReviewSchemaPath: cfg.ReviewSchemaPath, ReviewerBackend: strings.ToLower(cfg.ReviewerBackend),
			RoadmapPath: cfg.RoadmapPath, WorktreeRoot: cfg.WorktreeRoot,
			AllowedRepositoryRoots: append([]string(nil), cfg.AllowedRepositoryRoots...),
			MaxInputBytes:          cfg.MaxInputBytes, DiscoveryLimit: cfg.DiscoveryLimit,
			LockTimeout: cfg.LockTimeout, DefaultMode: cfg.DefaultMode,
		},
		Kernel: intercore, Backlog: beads, Policy: ockham, Judge: judge,
		Executors: executors, Reviewers: reviewers, Roadmap: roadmap, Worktrees: worktrees,
		BenchmarkRunner: runner, Store: store,
	}
	return &Application{Config: cfg, Service: service, State: intercore, Backlog: beads, Store: store, LookPath: exec.LookPath}, nil
}
