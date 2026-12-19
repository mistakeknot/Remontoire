package cycle

import (
	"testing"

	"github.com/mistakeknot/Remontoire/internal/domain"
	"github.com/mistakeknot/Remontoire/internal/harness"
)

func TestSelectReviewerTreatsARelayedVendorAsNotIndependent(t *testing.T) {
	for name, test := range map[string]struct {
		relay          harness.T3
		executor, want string
		selected       string
	}{
		"relay to the executor's vendor":   {harness.T3{Provider: "codex", Model: "gpt-6.3"}, "codex", "t3", "claude"},
		"relay by model name":              {harness.T3{Provider: "antigravity", Model: "claude-opus-5-5"}, "claude", "t3", "codex"},
		"relay to another vendor":          {harness.T3{Provider: "claudeAgent", Model: "sonnet"}, "codex", "t3", "t3"},
		"direct reviewer stays preferred":  {harness.T3{}, "codex", "claude", "claude"},
		"unregistered relay is not chosen": {harness.T3{}, "codex", "codex", "claude"},
	} {
		t.Run(name, func(t *testing.T) {
			reviewers := map[string]Reviewer{"codex": &harness.Codex{}, "claude": &harness.Claude{}}
			// An unconfigured relay is never registered, so it cannot win by
			// sorting ahead of a direct backend.
			if test.relay.Provider != "" {
				reviewers["t3"] = &test.relay
			}
			service := &Service{Config: Config{ReviewerBackend: test.want}, Reviewers: reviewers}
			got, _, err := service.selectReviewer(domain.Cycle{Execution: &domain.ExecutionRecord{Backend: test.executor}})
			if err != nil || got != test.selected {
				t.Fatalf("reviewer = %q, %v; want %q", got, err, test.selected)
			}
		})
	}
}
