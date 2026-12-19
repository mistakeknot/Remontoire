package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/mistakeknot/Remontoire/internal/adapters"
	"github.com/mistakeknot/Remontoire/internal/domain"
	"github.com/mistakeknot/Remontoire/internal/strictjson"
)

type Codex struct {
	Binary string
	Model  string
	Runner adapters.Runner
}

// CodexTransportDirect is the only transport new calls record. The other values
// are retained because historical cycle receipts carry them; they come from the
// retired BB pool execution path and must keep decoding and replaying.
const (
	CodexTransportDirect          = "direct"
	CodexTransportPooled          = "pooled"
	CodexTransportPoolUnconfirmed = "pool-unconfirmed"
	CodexTransportDirectFallback  = "direct-fallback"
)

func (c Codex) Name() string { return "codex" }

func (c Codex) Judge(ctx context.Context, request JudgmentRequest) (domain.Judgment, Metadata, error) {
	sanitized, err := SanitizeObservation(request.Observation, request.MaxInputBytes)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	prompt, err := boundedJudgmentPrompt(request, sanitized)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	args := c.baseArgs("read-only", request.WorkingDir)
	args = append(args,
		"--output-schema="+request.SchemaPath,
		"--output-last-message="+request.OutputPath,
		"--color=never", "--json", "-",
	)
	result, transport, err := c.run(ctx, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transport: transport, Turns: codexTurns(result.Stdout), Usage: codexRunUsage(result.Stdout, err), Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return domain.Judgment{}, meta, err
	}
	var judgment domain.Judgment
	if err := decodeFile(request.OutputPath, &judgment); err != nil {
		return domain.Judgment{}, meta, fmt.Errorf("codex judgment: %w", err)
	}
	if err := domain.ValidateJudgmentEnvelope(judgment); err != nil {
		return domain.Judgment{}, meta, fmt.Errorf("codex judgment policy: %w", err)
	}
	return judgment, meta, nil
}

func (c Codex) Execute(ctx context.Context, request ExecutionRequest) (ExecutionReport, Metadata, error) {
	if err := domain.ValidateEvidenceContract(request.Contract); err != nil {
		return ExecutionReport{}, Metadata{}, err
	}
	prompt, err := executionPrompt(request.Contract, request.Context)
	if err != nil {
		return ExecutionReport{}, Metadata{}, err
	}
	args := c.baseArgs("workspace-write", request.Worktree)
	args = append(args,
		"--output-schema="+request.SchemaPath,
		"--output-last-message="+request.OutputPath,
		"--color=never", "--json", "-",
	)
	result, transport, err := c.run(ctx, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transport: transport, Turns: codexTurns(result.Stdout), Usage: codexRunUsage(result.Stdout, err), Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return ExecutionReport{}, meta, err
	}
	var report ExecutionReport
	if err := decodeFile(request.OutputPath, &report); err != nil {
		return ExecutionReport{}, meta, fmt.Errorf("codex execution: %w", err)
	}
	if err := validateExecutionReport(report, request.Contract); err != nil {
		return ExecutionReport{}, meta, err
	}
	return report, meta, nil
}

func (c Codex) Review(ctx context.Context, request ReviewRequest) (domain.Review, Metadata, error) {
	sanitized, err := SanitizeObservation(request.Material, request.MaxInputBytes)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	prompt, err := reviewPrompt(request, sanitized)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	args := c.baseArgs("read-only", request.WorkingDir)
	args = append(args,
		"--output-schema="+request.SchemaPath,
		"--output-last-message="+request.OutputPath,
		"--color=never", "--json", "-",
	)
	result, transport, err := c.run(ctx, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transport: transport, Turns: codexTurns(result.Stdout), Usage: codexRunUsage(result.Stdout, err), Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return domain.Review{}, meta, err
	}
	var review domain.Review
	if err := decodeFile(request.OutputPath, &review); err != nil {
		return domain.Review{}, meta, fmt.Errorf("codex review: %w", err)
	}
	if err := ValidateReview(review, request.ContractHash); err != nil {
		return domain.Review{}, meta, err
	}
	return review, meta, nil
}

// baseArgs keeps every call isolated from operator configuration and forbids
// approval prompts and sandbox network access.
func (c Codex) baseArgs(sandbox, dir string) []string {
	args := []string{
		"exec",
		"--config", "sandbox_workspace_write.network_access=false",
		"--config", `approval_policy="never"`,
		"--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox=" + sandbox, "--cd=" + dir,
	}
	if c.Model != "" {
		args = append(args, "--model="+c.Model)
	}
	return args
}

func (c Codex) run(ctx context.Context, args []string, stdin []byte) (adapters.Result, string, error) {
	if c.Runner == nil {
		return adapters.Result{}, "", fmt.Errorf("codex runner is required")
	}
	binary := c.Binary
	if binary == "" {
		binary = "codex"
	}
	environment, cleanup, err := safeEnvironment()
	if err != nil {
		return adapters.Result{}, "", fmt.Errorf("codex environment: %w", err)
	}
	defer cleanup()
	result, err := c.Runner.Run(ctx, adapters.Invocation{
		Name: binary, Args: args, Stdin: stdin, Env: environment, MaxOutputBytes: 8 << 20,
	})
	if err != nil {
		// A CommandError with an exit status quotes all of stderr, so report
		// only the status and the bounded detail.
		var commandErr *adapters.CommandError
		if errors.As(err, &commandErr) && commandErr.ExitCode >= 0 {
			return result, CodexTransportDirect, fmt.Errorf("codex backend exited %d%s", commandErr.ExitCode, codexErrorDetail(result))
		}
		return result, CodexTransportDirect, backendError("codex", err, codexErrorDetail(result))
	}
	if result.ExitCode != 0 {
		return result, CodexTransportDirect, fmt.Errorf("codex backend exited %d%s", result.ExitCode, codexErrorDetail(result))
	}
	return result, CodexTransportDirect, nil
}

func codexErrorDetail(result adapters.Result) string {
	scanner := bufio.NewScanner(bytes.NewReader(result.Stdout))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	message := ""
	for scanner.Scan() {
		var event struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Type == "error" && event.Message != "" {
			message = event.Message
		}
	}
	if message = errorText(message, maxErrorDetail); message != "" {
		return "; codex JSON error: " + message
	}
	// Failures such as a rejected flag reach stderr only.
	if message = errorText(string(result.Stderr), maxErrorDetail); message != "" {
		return "; codex stderr: " + message
	}
	return ""
}

func decodeFile(path string, target any) error {
	if path == "" {
		return fmt.Errorf("output path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read structured output: %w", err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode structured output: %w", err)
	}
	return nil
}

func LoadExecutionReport(path string, contract domain.EvidenceContract) (ExecutionReport, error) {
	var report ExecutionReport
	if err := decodeFile(path, &report); err != nil {
		return ExecutionReport{}, err
	}
	if err := validateExecutionReport(report, contract); err != nil {
		return ExecutionReport{}, err
	}
	return report, nil
}

func LoadReview(path, contractHash string) (domain.Review, error) {
	var review domain.Review
	if err := decodeFile(path, &review); err != nil {
		return domain.Review{}, err
	}
	if err := ValidateReview(review, contractHash); err != nil {
		return domain.Review{}, err
	}
	return review, nil
}

func ValidateReview(review domain.Review, contractHash string) error {
	if review.SchemaVersion != domain.ReviewSchemaV1 {
		return fmt.Errorf("review schema_version must be %q", domain.ReviewSchemaV1)
	}
	if review.ContractHash != contractHash {
		return fmt.Errorf("review contract_hash does not match")
	}
	if review.Verdict != domain.VerdictPromote && review.Verdict != domain.VerdictCloseSuccess && review.Verdict != domain.VerdictCloseFailure && review.Verdict != domain.VerdictInconclusive {
		return fmt.Errorf("review verdict %q is invalid", review.Verdict)
	}
	if strings.TrimSpace(review.Rationale) == "" || len(review.Evidence) == 0 {
		return fmt.Errorf("review rationale and evidence are required")
	}
	return nil
}

func codexTurns(transcript []byte) int {
	turns := 0
	scanner := bufio.NewScanner(bytes.NewReader(transcript))
	for scanner.Scan() {
		var event struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Type == "turn.started" {
			turns++
		}
	}
	return turns
}

// codexRunUsage is codexUsage for a finished run. A run that errored (including
// a transcript cut short by the output limit) may hide spend after the last
// event we saw, so its usage is unknown.
func codexRunUsage(transcript []byte, runErr error) domain.Usage {
	if runErr != nil {
		return domain.Usage{}
	}
	return codexUsage(transcript)
}

// codexUsage sums the token counts Codex reports on each turn.completed event.
// Codex reports no dollar cost, so CostUSD is always unknown. Usage is known
// only for a stream that is complete: every line is a JSON event, every
// turn.started is followed by its turn.completed before the next starts, no
// event is untyped, no key repeats, and no turn failed, because anything else
// may hide spend. A token field is known only if every completed turn reported
// it as a non-negative integer and the sum did not overflow. Otherwise the
// value is unknown, never zero or a smaller total.
func codexUsage(transcript []byte) domain.Usage {
	names := [4]string{"input_tokens", "cached_input_tokens", "output_tokens", "reasoning_output_tokens"}
	var sums [4]int64
	var missing [4]bool
	open, completed := false, 0
	scanner := bufio.NewScanner(bytes.NewReader(transcript))
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var event struct {
			Type  string                     `json:"type"`
			Usage map[string]json.RawMessage `json:"usage"`
		}
		if strictjson.RejectDuplicateKeys(line) != nil || strictjson.RejectCaseAliases(line, &event) != nil || json.Unmarshal(line, &event) != nil || event.Type == "" {
			return domain.Usage{}
		}
		switch event.Type {
		case "turn.started":
			if open {
				return domain.Usage{}
			}
			open = true
		case "turn.failed":
			return domain.Usage{}
		case "turn.completed":
			if !open {
				return domain.Usage{}
			}
			open = false
			completed++
			for i, name := range names {
				var value int64
				raw := bytes.TrimSpace(event.Usage[name])
				if string(raw) == "null" || json.Unmarshal(raw, &value) != nil || value < 0 || sums[i] > math.MaxInt64-value {
					missing[i] = true
					continue
				}
				sums[i] += value
			}
		}
	}
	if completed == 0 || open || scanner.Err() != nil {
		return domain.Usage{}
	}
	var fields [4]*int64
	for i := range fields {
		if !missing[i] {
			fields[i] = domain.Int64(sums[i])
		}
	}
	return domain.Usage{InputTokens: fields[0], CachedInputTokens: fields[1], OutputTokens: fields[2], ReasoningOutputTokens: fields[3]}
}
