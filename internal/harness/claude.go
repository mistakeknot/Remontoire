package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mistakeknot/Remontoire/internal/adapters"
	"github.com/mistakeknot/Remontoire/internal/domain"
	"github.com/mistakeknot/Remontoire/internal/strictjson"
)

type Claude struct {
	Binary string
	Model  string
	Runner adapters.Runner
}

func (c Claude) Name() string { return "claude" }

func (c Claude) Judge(ctx context.Context, request JudgmentRequest) (domain.Judgment, Metadata, error) {
	sanitized, err := SanitizeObservation(request.Observation, request.MaxInputBytes)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	prompt, err := boundedJudgmentPrompt(request, sanitized)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	schema, err := schemaJSON(request.SchemaJSON, request.SchemaPath)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	args := c.readOnlyArgs(schema, request.MaxBudgetUSD)
	result, err := c.run(ctx, request.WorkingDir, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return domain.Judgment{}, meta, err
	}
	var judgment domain.Judgment
	turns, cost, decodeErr := decodeClaudeWithUsage(result.Stdout, &judgment)
	meta.Turns, meta.CostUSD = turns, cost
	if decodeErr != nil {
		return domain.Judgment{}, meta, fmt.Errorf("claude judgment: %w", decodeErr)
	}
	if err := domain.ValidateJudgmentEnvelope(judgment); err != nil {
		return domain.Judgment{}, meta, fmt.Errorf("claude judgment policy: %w", err)
	}
	return judgment, meta, nil
}

func (c Claude) Execute(ctx context.Context, request ExecutionRequest) (ExecutionReport, Metadata, error) {
	if err := domain.ValidateEvidenceContract(request.Contract); err != nil {
		return ExecutionReport{}, Metadata{}, err
	}
	schema, err := schemaJSON(request.SchemaJSON, request.SchemaPath)
	if err != nil {
		return ExecutionReport{}, Metadata{}, err
	}
	prompt, err := executionPrompt(request.Contract, request.Context)
	if err != nil {
		return ExecutionReport{}, Metadata{}, err
	}
	program := filepath.Base(request.Contract.Benchmark[0])
	allowed := "Read,Glob,Grep,Edit,Write,Bash(" + program + " *)"
	args := []string{
		"-p", "--safe-mode", "--no-session-persistence", "--disable-slash-commands", "--no-chrome",
		"--permission-mode=dontAsk",
		"--tools=Read,Glob,Grep,Edit,Write,Bash",
		"--allowedTools=" + allowed,
		"--disallowedTools=WebFetch,WebSearch,NotebookEdit",
	}
	args = appendModelBudgetSchema(args, c.Model, request.Contract.Budget.MaxCostUSD, schema)
	result, err := c.run(ctx, request.Worktree, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return ExecutionReport{}, meta, err
	}
	var report ExecutionReport
	turns, cost, decodeErr := decodeClaudeWithUsage(result.Stdout, &report)
	meta.Turns, meta.CostUSD = turns, cost
	if decodeErr != nil {
		return ExecutionReport{}, meta, fmt.Errorf("claude execution: %w", decodeErr)
	}
	if err := validateExecutionReport(report, request.Contract); err != nil {
		return ExecutionReport{}, meta, err
	}
	return report, meta, nil
}

func (c Claude) Review(ctx context.Context, request ReviewRequest) (domain.Review, Metadata, error) {
	sanitized, err := SanitizeObservation(request.Material, request.MaxInputBytes)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	schema, err := schemaJSON(request.SchemaJSON, request.SchemaPath)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	prompt, err := reviewPrompt(request, sanitized)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	maxBudget := request.MaxBudgetUSD
	if maxBudget <= 0 {
		maxBudget = 1
	}
	review, meta, retryable, reviewErr := c.reviewAttempt(ctx, request, schema, prompt, maxBudget)
	if reviewErr == nil || !retryable || meta.CostUSD == nil || *meta.CostUSD <= 0 || *meta.CostUSD >= maxBudget {
		return review, meta, reviewErr
	}

	repairPrompt := prompt + `

The previous response failed deterministic schema validation. Retry once from the same evidence package. Return only the exact five-field object shown above; do not reuse an invalid shape.`
	repaired, repairMeta, _, repairErr := c.reviewAttempt(ctx, request, schema, repairPrompt, maxBudget-*meta.CostUSD)
	meta = combineMetadata(meta, repairMeta)
	if repairErr != nil {
		return domain.Review{}, meta, fmt.Errorf("claude review repair failed after %v: %w", reviewErr, repairErr)
	}
	return repaired, meta, nil
}

func (c Claude) reviewAttempt(ctx context.Context, request ReviewRequest, schema, prompt string, budget float64) (domain.Review, Metadata, bool, error) {
	args := c.reviewArgs(schema, budget)
	result, err := c.run(ctx, request.WorkingDir, args, []byte(prompt))
	meta := Metadata{Backend: c.Name(), Model: c.Model, Transcript: result.Stdout, Stderr: result.Stderr}
	if err != nil {
		return domain.Review{}, meta, false, err
	}
	var review domain.Review
	turns, cost, decodeErr := decodeClaudeWithUsage(result.Stdout, &review)
	meta.Turns, meta.CostUSD = turns, cost
	if decodeErr != nil {
		return domain.Review{}, meta, true, decodeErr
	}
	if err := ValidateReview(review, request.ContractHash); err != nil {
		return domain.Review{}, meta, true, err
	}
	return review, meta, false, nil
}

func combineMetadata(first, second Metadata) Metadata {
	first.Turns += second.Turns
	first.Usage = first.Usage.Combine(second.Usage)
	first.Transcript = appendAttempt(first.Transcript, second.Transcript)
	first.Stderr = appendAttempt(first.Stderr, second.Stderr)
	return first
}

func appendAttempt(first, second []byte) []byte {
	combined := append([]byte(nil), first...)
	if len(combined) > 0 && combined[len(combined)-1] != '\n' && len(second) > 0 {
		combined = append(combined, '\n')
	}
	return append(combined, second...)
}

func (c Claude) readOnlyArgs(schema string, maxBudget float64) []string {
	args := []string{
		"-p", "--safe-mode", "--no-session-persistence", "--disable-slash-commands", "--no-chrome",
		"--permission-mode=dontAsk",
		"--tools=Read,Glob,Grep",
		"--allowedTools=Read,Glob,Grep",
		"--disallowedTools=Bash,Edit,Write,WebFetch,WebSearch,NotebookEdit",
	}
	return appendModelBudgetSchema(args, c.Model, maxBudget, schema)
}

func (c Claude) reviewArgs(schema string, maxBudget float64) []string {
	args := []string{
		"-p", "--safe-mode", "--no-session-persistence", "--disable-slash-commands", "--no-chrome",
		"--permission-mode=dontAsk",
		"--tools=",
		"--allowedTools=",
		"--disallowedTools=Read,Glob,Grep,Bash,Edit,Write,WebFetch,WebSearch,NotebookEdit",
	}
	return appendModelBudgetSchema(args, c.Model, maxBudget, schema)
}

func appendModelBudgetSchema(args []string, model string, budget float64, schema string) []string {
	if model != "" {
		args = append(args, "--model="+model)
	}
	if budget <= 0 {
		budget = 1
	}
	args = append(args,
		"--max-budget-usd="+strconv.FormatFloat(budget, 'f', -1, 64),
		"--json-schema="+schema,
		"--output-format=json",
	)
	return args
}

func (c Claude) run(ctx context.Context, dir string, args []string, stdin []byte) (adapters.Result, error) {
	if c.Runner == nil {
		return adapters.Result{}, fmt.Errorf("claude runner is required")
	}
	binary := c.Binary
	if binary == "" {
		binary = "claude"
	}
	environment, cleanup, err := safeEnvironment()
	if err != nil {
		return adapters.Result{}, fmt.Errorf("claude environment: %w", err)
	}
	defer cleanup()
	result, err := c.Runner.Run(ctx, adapters.Invocation{
		Name: binary, Args: args, Dir: dir, Stdin: stdin, Env: environment, MaxOutputBytes: 8 << 20,
	})
	if err != nil {
		return result, fmt.Errorf("claude backend: %w", err)
	}
	if result.ExitCode != 0 {
		return result, fmt.Errorf("claude backend exited %d", result.ExitCode)
	}
	return result, nil
}

func schemaJSON(inline []byte, path string) (string, error) {
	data := inline
	if len(data) == 0 {
		if path == "" {
			return "", fmt.Errorf("schema JSON or path is required")
		}
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read schema: %w", err)
		}
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return "", fmt.Errorf("schema is invalid JSON: %w", err)
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(canonical), nil
}

// decodeStrictPayload decodes exactly one JSON value with no duplicate,
// case-aliased or unknown fields.
func decodeStrictPayload(payload []byte, target any) error {
	if err := strictjson.RejectDuplicateKeys(payload); err != nil {
		return err
	}
	if err := strictjson.RejectNonExactFields(payload, target); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}

func decodeClaude(stdout []byte, target any) error {
	_, _, err := decodeClaudeWithUsage(stdout, target)
	return err
}

func decodeClaudeWithUsage(stdout []byte, target any) (int, *float64, error) {
	if err := strictjson.RejectDuplicateKeys(stdout); err != nil {
		return 0, nil, fmt.Errorf("decode result envelope: %w", err)
	}
	var envelope struct {
		StructuredOutput json.RawMessage `json:"structured_output"`
		Result           string          `json:"result"`
		IsError          bool            `json:"is_error"`
		Subtype          string          `json:"subtype"`
		NumTurns         int             `json:"num_turns"`
		TotalCostUSD     *float64        `json:"total_cost_usd"`
	}
	if err := strictjson.RejectCaseAliases(stdout, &envelope); err != nil {
		return 0, nil, fmt.Errorf("decode result envelope: %w", err)
	}
	if err := json.Unmarshal(stdout, &envelope); err != nil {
		return 0, nil, fmt.Errorf("decode result envelope: %w", err)
	}
	cost := domain.KnownCost(envelope.TotalCostUSD)
	if envelope.IsError || strings.Contains(envelope.Subtype, "error") {
		return envelope.NumTurns, cost, fmt.Errorf("claude returned an error result")
	}
	payload := envelope.StructuredOutput
	if len(payload) == 0 && envelope.Result != "" {
		payload = json.RawMessage(strings.TrimSpace(envelope.Result))
		if fenced, ok := loneJSONFence(envelope.Result); ok {
			payload = fenced
		}
	}
	if len(payload) == 0 {
		return envelope.NumTurns, cost, fmt.Errorf("claude result has no structured_output")
	}
	if err := decodeStrictPayload(payload, target); err != nil {
		return envelope.NumTurns, cost, fmt.Errorf("decode structured_output: %w", err)
	}
	return envelope.NumTurns, cost, nil
}

func loneJSONFence(result string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(result)
	for _, prefix := range []string{"```json\n", "```JSON\n", "```\n"} {
		if !strings.HasPrefix(trimmed, prefix) || !strings.HasSuffix(trimmed, "\n```") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, prefix), "\n```"))
		if payload == "" || strings.Contains(payload, "```") {
			return nil, false
		}
		return json.RawMessage(payload), true
	}
	return nil, false
}
