package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cyclepkg "github.com/mistakeknot/Remontoire/internal/cycle"
	"github.com/mistakeknot/Remontoire/internal/harness"
)

func t3Config(t *testing.T) Config {
	t.Helper()
	cfg := validConfig(t)
	cfg.ReviewerBackend = "t3"
	cfg.T3Binary = "t3"
	cfg.T3Provider = "claudeAgent"
	cfg.T3Model = "claude-sonnet-5-5"
	return cfg
}

func loadJSON(t *testing.T, cfg Config) (Config, error) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestConfigWithoutT3FieldsStaysValid(t *testing.T) {
	cfg := validConfig(t)
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "t3_") {
		t.Fatalf("unset t3 fields are serialized: %s", data)
	}
	loaded, err := loadJSON(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.T3Binary != "t3" {
		t.Fatalf("t3_binary default = %q", loaded.T3Binary)
	}
	// A config that never selects t3 needs no t3 binary.
	cfg.applyDefaults()
	cfg.T3Binary = ""
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigAcceptsT3WithEveryField(t *testing.T) {
	cfg := t3Config(t)
	cfg.T3Options = []string{"effort=high"}
	cfg.T3BaseDir = "/srv/t3"
	loaded, err := loadJSON(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	application, err := New(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if application.Config.T3Provider != "claudeAgent" {
		t.Fatalf("config = %#v", application.Config)
	}

	cfg = t3Config(t)
	cfg.JudgeBackend, cfg.ReviewerBackend = "t3", "codex"
	application, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if judge, ok := application.Service.(*cyclepkg.Service).Judge.(*harness.T3); !ok || judge.Model != "claude-sonnet-5-5" || application.Service.(*cyclepkg.Service).Archive == nil {
		t.Fatalf("judge = %#v", application.Service.(*cyclepkg.Service).Judge)
	}
}

func TestConfigRejectsInvalidT3Selections(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no provider":   func(c *Config) { c.T3Provider = "" },
		"no model":      func(c *Config) { c.T3Model = "" },
		"gpt-6.2":       func(c *Config) { c.T3Provider, c.T3Model = "cursor", "GPT-6.2" },
		"bad option":    func(c *Config) { c.T3Options = []string{"effort"} },
		"relative base": func(c *Config) { c.T3BaseDir = "relative" },
		"unclean base":  func(c *Config) { c.T3BaseDir = "/srv/../t3" },
		"control base":  func(c *Config) { c.T3BaseDir = "/srv/t\n3" },
		"no binary":     func(c *Config) { c.T3Binary = "" },
		"padded binary": func(c *Config) { c.T3Binary = " t3" },
		"both t3":       func(c *Config) { c.JudgeBackend = "t3" },
		"claude twice":  func(c *Config) { c.JudgeBackend = "claude" },
		"claude by model": func(c *Config) {
			c.JudgeBackend, c.T3Provider = "claude", "antigravity"
		},
		"claude by provider": func(c *Config) {
			c.JudgeBackend, c.T3Model = "claude", "sonnet"
		},
		"codex twice":                            func(c *Config) { c.T3Provider, c.T3Model = "codex", "gpt-6.3" },
		"provider and model from different labs": func(c *Config) { c.T3Model = "gpt-6.3" },
		"flag-like model":                        func(c *Config) { c.T3Model = "--wait" },
		"codex by model": func(c *Config) {
			c.T3Provider, c.T3Model = "cursor", "gpt-6.3"
		},
		"codex as judge": func(c *Config) {
			c.JudgeBackend, c.ReviewerBackend = "t3", "codex"
			c.T3Provider, c.T3Model = "codex", "gpt-6.3"
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Defaults first: without them every case is rejected for an
			// unset limit, whatever the mutation does.
			cfg := t3Config(t)
			cfg.applyDefaults()
			if err := cfg.Validate(); err != nil {
				t.Fatalf("unmutated config: %v", err)
			}
			mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("accepted %#v", cfg)
			}
		})
	}
}

func TestT3IsRegisteredOnlyAsASelectedReviewer(t *testing.T) {
	judging := t3Config(t)
	judging.JudgeBackend, judging.ReviewerBackend = "t3", "codex"
	for name, test := range map[string]struct {
		cfg      Config
		reviewer bool
	}{
		"unselected": {validConfig(t), false},
		"reviewer":   {t3Config(t), true},
		"judge":      {judging, true},
	} {
		t.Run(name, func(t *testing.T) {
			application, err := New(test.cfg)
			if err != nil {
				t.Fatal(err)
			}
			service := application.Service.(*cyclepkg.Service)
			if _, ok := service.Executors["t3"]; ok {
				t.Fatal("t3 is registered as an executor")
			}
			registered, ok := service.Reviewers["t3"]
			if ok != test.reviewer {
				t.Fatalf("t3 reviewer registered = %v, want %v", ok, test.reviewer)
			}
			if ok && registered.(*harness.T3).ProjectDir != application.Config.ProjectDir {
				t.Fatalf("project dir = %q", registered.(*harness.T3).ProjectDir)
			}
		})
	}
}

func TestDoctorRequiresT3BinaryOnlyWhenSelected(t *testing.T) {
	for name, selected := range map[string]bool{"unselected": false, "selected": true} {
		t.Run(name, func(t *testing.T) {
			application := testApplication(t, &fakeEngine{})
			if selected {
				application.Config = t3Config(t)
			}
			application.Config.applyDefaults()
			application.LookPath = func(binary string) (string, error) {
				if binary == "t3" || binary == "" {
					return "", errors.New("not found")
				}
				return "/usr/bin/" + binary, nil
			}
			var stdout, stderr bytes.Buffer
			code := application.Run(context.Background(), []string{"doctor", "--json"}, &stdout, &stderr)
			var report DoctorReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("decode report %q: %v", stdout.String(), err)
			}
			var found bool
			for _, check := range report.Checks {
				if check.Name == "binary:t3" {
					found = true
					if check.Healthy || check.Required != selected {
						t.Fatalf("check = %#v", check)
					}
				}
			}
			if !found || report.Healthy == selected || (code == ExitOK) == selected {
				t.Fatalf("found=%v code=%d report=%#v", found, code, report)
			}
		})
	}
}
