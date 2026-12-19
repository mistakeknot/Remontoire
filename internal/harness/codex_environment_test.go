package harness

import (
	"context"
	"strings"
	"testing"
)

// These are offline environment fixtures, never IDs sent to a BB server.
func TestCodexDirectExecutionDoesNotCallBBOrInheritItsContext(t *testing.T) {
	original := environ
	t.Cleanup(func() { environ = original })
	environ = func() []string {
		return []string{
			"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(),
			"BB_THREAD_ID=thread-fixture", "BB_PROJECT_ID=proj_fixture",
			"BB_CLI=/opt/bb/bin/bb", "BB_SERVER_URL=http://127.0.0.1:38886",
			"BB_POOL_TOKEN=secret", "OPENAI_API_KEY=secret",
		}
	}
	runner := &fakeRunner{}
	if _, _, err := (Codex{Runner: runner}).run(context.Background(), []string{"exec"}, []byte("prompt")); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 || runner.calls[0].Name != "codex" {
		t.Fatalf("calls = %#v, want one direct codex call", runner.calls)
	}
	for _, entry := range runner.calls[0].Env {
		if strings.HasPrefix(entry, "BB_") || strings.HasPrefix(entry, "OPENAI_API_KEY=") {
			t.Fatalf("codex environment leaked %s", entry)
		}
	}
}
