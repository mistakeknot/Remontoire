package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/mistakeknot/Remontoire/internal/adapters"
	"github.com/mistakeknot/Remontoire/internal/domain"
	"github.com/mistakeknot/Remontoire/internal/strictjson"
)

// T3TransportNative records dispatch through the local T3 Code server.
const T3TransportNative = "t3-native"

// t3ReadOnlyNotice asks a judging or reviewing agent not to write. It is a
// request, not a boundary: `t3 thread start` has no sandbox or tool flags.
const t3ReadOnlyNotice = "This is a read-only task. Do not modify any file, repository, tracker or service.\n\n"

// T3 rejects a message longer than t3HardMessageLimitBytes characters, counted
// in UTF-16 code units. Valid UTF-8 never has fewer bytes than that, so
// bounding bytes bounds the count. A message above t3MaxInlineMessageBytes has
// its data staged in a file instead.
const (
	t3MaxInlineMessageBytes = 100000
	t3HardMessageLimitBytes = 120000
)

// T3 rejects an --output-schema longer than t3MaxOutputSchemaBytes characters,
// and by default one that uses a regular-expression keyword. t3DigestPattern is
// the one in the published schemas.
const (
	t3MaxOutputSchemaBytes = 32000
	t3DigestPattern        = "^[0-9a-fA-F]{64}$"
)

// T3 dispatches work to a native T3 Code thread with `t3 thread start`.
//
// T3 resolves the directory argument to a project and runs the thread in that
// project's root folder, not in the directory itself. Cancelling the context
// stops the waiting CLI, not the thread.
type T3 struct {
	Binary   string
	Provider string
	Model    string
	BaseDir  string
	Options  []string
	// ProjectDir is the registered T3 project that review threads start in.
	ProjectDir string
	Runner     adapters.Runner
	// Archive hides a thread once its result has been saved. nil keeps it.
	Archive func(ctx context.Context, threadID string) error
}

func (t T3) Name() string { return "t3" }

// Lab names the direct backend whose vendor serves this selection, so that
// reviewer independence does not rest on the "t3" name alone. It returns ""
// when the provider and model identify neither.
func (t T3) Lab() string { return t3Lab(t.Provider, t.Model) }

// t3Lab assumes a selection that ValidateT3Selection accepts, so the provider
// and the model never name different labs.
func t3Lab(provider, model string) string {
	if lab := providerLab(provider); lab != "" {
		return lab
	}
	if labs := modelLabs(model); len(labs) == 1 {
		return labs[0]
	}
	return ""
}

func providerLab(provider string) string {
	provider = strings.ToLower(provider)
	switch {
	case strings.HasPrefix(provider, "codex"), strings.HasPrefix(provider, "openai"):
		return "codex"
	case strings.HasPrefix(provider, "claude"), strings.HasPrefix(provider, "anthropic"):
		return "claude"
	default:
		return ""
	}
}

var (
	codexModel  = regexp.MustCompile(`^(?:gpt|codex|openai|o[134](?:$|[^a-z0-9]))`)
	claudeModel = regexp.MustCompile(`^(?:claude|anthropic|sonnet|opus|haiku|fable)`)
	// forbiddenModel matches the spellings of gpt-6.2, but not gpt-6.20.
	forbiddenModel = regexp.MustCompile(`(?:^|[^a-z0-9])gpt[-_]?0*6[._-]0*2(?:$|[^0-9])`)
)

// modelLabs returns each lab named by the model slug or by one of its
// "vendor/" or "vendor:" segments.
func modelLabs(model string) []string {
	var codex, claude bool
	for _, segment := range strings.FieldsFunc(strings.ToLower(model), func(r rune) bool { return r == '/' || r == ':' }) {
		codex = codex || codexModel.MatchString(segment)
		claude = claude || claudeModel.MatchString(segment)
	}
	var labs []string
	if codex {
		labs = append(labs, "codex")
	}
	if claude {
		labs = append(labs, "claude")
	}
	return labs
}

// ValidateT3Selection checks the provider, model and model options that are
// passed to `t3 thread start`. A leading "-" could be read as a flag.
func ValidateT3Selection(provider, model string, options []string) error {
	if !cleanT3Name(provider) {
		return fmt.Errorf("t3 provider is required, without a leading \"-\", surrounding space or control characters")
	}
	if !cleanT3Name(model) {
		return fmt.Errorf("t3 model is required, without a leading \"-\", surrounding space or control characters")
	}
	if forbiddenModel.MatchString(strings.ToLower(model)) {
		return fmt.Errorf("t3 model %q is forbidden: gpt-6.2 models must not be used", model)
	}
	labs := modelLabs(model)
	if lab := providerLab(provider); lab != "" && !slices.Contains(labs, lab) {
		labs = append(labs, lab)
	}
	if len(labs) > 1 {
		return fmt.Errorf("t3 provider %q and model %q name different labs, so reviewer independence cannot be judged", provider, model)
	}
	seen := make(map[string]bool, len(options))
	for _, option := range options {
		key, value, ok := strings.Cut(option, "=")
		if !ok || !cleanT3Name(key) || !cleanT3Value(value) {
			return fmt.Errorf("t3 option %q must be a non-empty key=value without control characters, and the key must not start with \"-\"", option)
		}
		if seen[key] {
			return fmt.Errorf("t3 option %q is repeated", key)
		}
		seen[key] = true
	}
	return nil
}

func cleanT3Name(value string) bool {
	return cleanT3Value(value) && !strings.HasPrefix(value, "-")
}

func cleanT3Value(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// validateCall checks the configuration that a run in dir depends on. Judge and
// Review call it before they stage a file.
func (t T3) validateCall(dir string) error {
	if t.Runner == nil {
		return fmt.Errorf("t3 runner is required")
	}
	if err := ValidateT3Selection(t.Provider, t.Model, t.Options); err != nil {
		return err
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("t3 working directory must be an absolute path")
	}
	// An absolute path cannot start with "-".
	if t.BaseDir != "" && (!filepath.IsAbs(t.BaseDir) || filepath.Clean(t.BaseDir) != t.BaseDir || strings.IndexFunc(t.BaseDir, unicode.IsControl) >= 0) {
		return fmt.Errorf("t3 base directory %q must be a clean absolute path without control characters", t.BaseDir)
	}
	return nil
}

func (t T3) Judge(ctx context.Context, request JudgmentRequest) (domain.Judgment, Metadata, error) {
	if err := t.validateCall(request.WorkingDir); err != nil {
		return domain.Judgment{}, Metadata{}, fmt.Errorf("t3 judgment: %w", err)
	}
	sanitized, err := SanitizeObservation(request.Observation, request.MaxInputBytes)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	prompt, err := boundedJudgmentPrompt(request, sanitized)
	if err != nil {
		return domain.Judgment{}, Metadata{}, err
	}
	message := t3ReadOnlyNotice + prompt
	if len(message) > t3MaxInlineMessageBytes {
		file, remove, err := t3StageJSON(request.OutputPath, "observation", sanitized)
		if err != nil {
			return domain.Judgment{}, Metadata{}, fmt.Errorf("t3 judgment: %w", err)
		}
		defer remove()
		message = t3ReadOnlyNotice + judgmentFilePrompt(file, request.RepositoryPaths, request.RejectionReasons)
	}
	var judgment domain.Judgment
	meta, err := t.dispatch(ctx, t3Call{
		title: "Remontoire judgment", dir: request.WorkingDir,
		schemaPath: request.SchemaPath, schemaJSON: request.SchemaJSON,
		outputPath: request.OutputPath, prompt: message,
		validate: func() error { return domain.ValidateJudgmentEnvelope(judgment) },
	}, &judgment)
	if err != nil {
		return domain.Judgment{}, meta, fmt.Errorf("t3 judgment: %w", err)
	}
	return judgment, meta, nil
}

// Execute always refuses. `t3 thread start` runs a thread in a project's root
// folder with no sandbox, so it cannot be confined to the worktree Remontoire
// prepares.
func (t T3) Execute(context.Context, ExecutionRequest) (ExecutionReport, Metadata, error) {
	return ExecutionReport{}, Metadata{}, fmt.Errorf("t3 execution: native t3 dispatch does not provide isolated sandboxed worktree execution; t3 is restricted to judgment and review")
}

func (t T3) Review(ctx context.Context, request ReviewRequest) (domain.Review, Metadata, error) {
	// The material travels with the prompt, and the working directory can be a
	// worktree outside every T3 project, so the thread starts in the project.
	dir := t.ProjectDir
	if dir == "" {
		dir = request.WorkingDir
	}
	if err := t.validateCall(dir); err != nil {
		return domain.Review{}, Metadata{}, fmt.Errorf("t3 review: %w", err)
	}
	sanitized, err := SanitizeObservation(request.Material, request.MaxInputBytes)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	prompt, err := t3ReviewPrompt(request, sanitized)
	if err != nil {
		return domain.Review{}, Metadata{}, err
	}
	message := t3ReadOnlyNotice + prompt
	if len(message) > t3MaxInlineMessageBytes {
		file, remove, err := t3StageJSON(request.OutputPath, "material", sanitized)
		if err != nil {
			return domain.Review{}, Metadata{}, fmt.Errorf("t3 review: %w", err)
		}
		defer remove()
		if message, err = reviewFilePrompt(request, file); err != nil {
			return domain.Review{}, Metadata{}, err
		}
		message = t3ReadOnlyNotice + message
	}
	var review domain.Review
	meta, err := t.dispatch(ctx, t3Call{
		title: "Remontoire review", dir: dir,
		schemaPath: request.SchemaPath, schemaJSON: request.SchemaJSON,
		outputPath: request.OutputPath, prompt: message,
		validate: func() error { return ValidateReview(review, request.ContractHash) },
	}, &review)
	if err != nil {
		return domain.Review{}, meta, fmt.Errorf("t3 review: %w", err)
	}
	return review, meta, nil
}

type t3Call struct {
	title      string
	dir        string
	schemaPath string
	schemaJSON []byte
	outputPath string
	prompt     string
	// validate checks the decoded output before it is persisted.
	validate func() error
}

// dispatch runs one T3 thread to completion and strictly decodes its structured
// output into target. The CLI reports no token or cost usage, so usage stays
// unknown.
func (t T3) dispatch(ctx context.Context, call t3Call, target any) (Metadata, error) {
	if err := t.validateCall(call.dir); err != nil {
		return Metadata{}, err
	}
	if len(call.prompt) > t3HardMessageLimitBytes {
		return Metadata{}, fmt.Errorf("t3 prompt is %d bytes, exceeding the %d-byte T3 message limit", len(call.prompt), t3HardMessageLimitBytes)
	}
	schemaPath, removeSchema, err := t3SchemaFile(t3StageDir(call.outputPath), call.schemaPath, call.schemaJSON)
	if err != nil {
		return Metadata{}, err
	}
	defer removeSchema()
	environment, cleanup, err := safeEnvironment()
	if err != nil {
		return Metadata{}, fmt.Errorf("t3 environment: %w", err)
	}
	defer cleanup()

	args := []string{"thread", "start"}
	if t.BaseDir != "" {
		args = append(args, "--base-dir", t.BaseDir)
	}
	args = append(args, "--title", call.title, "--provider", t.Provider, "--model", t.Model)
	for _, option := range t.Options {
		args = append(args, "--option", option)
	}
	args = append(args, "--output-schema", schemaPath, "--wait", "--json", call.dir, "-")

	binary := t.Binary
	if binary == "" {
		binary = "t3"
	}
	result, runErr := t.Runner.Run(ctx, adapters.Invocation{
		Name: binary, Args: args, Stdin: []byte(call.prompt), Env: environment, MaxOutputBytes: 8 << 20,
	})
	meta := Metadata{Backend: t.Name(), Model: t.Model, Transport: T3TransportNative, Transcript: result.Stdout, Stderr: result.Stderr}

	// The CLI prints its JSON result before exiting non-zero, so read it first to
	// keep the thread ID in the error.
	response, decodeErr := decodeT3Response(result.Stdout)
	if runErr != nil {
		// A CommandError with an exit status quotes all of stderr, so report
		// only the status and the bounded detail.
		var commandErr *adapters.CommandError
		if errors.As(runErr, &commandErr) && commandErr.ExitCode >= 0 {
			return meta, fmt.Errorf("t3 backend exited %d%s", commandErr.ExitCode, response.detail(result.Stderr))
		}
		return meta, backendError("t3", runErr, response.detail(result.Stderr))
	}
	if result.ExitCode != 0 {
		return meta, fmt.Errorf("t3 backend exited %d%s", result.ExitCode, response.detail(result.Stderr))
	}
	if decodeErr != nil {
		return meta, fmt.Errorf("decode t3 result: %w", decodeErr)
	}
	if response.Status != "completed" {
		return meta, fmt.Errorf("t3 run did not complete%s", response.detail(result.Stderr))
	}
	if response.errorValue() != "" {
		return meta, fmt.Errorf("t3 run completed with an error%s", response.detail(result.Stderr))
	}
	payload, err := response.structuredOutput()
	if err != nil {
		return meta, fmt.Errorf("%w%s", err, response.detail(result.Stderr))
	}
	if err := decodeStrictPayload(payload, target); err != nil {
		return meta, fmt.Errorf("decode output: %w", err)
	}
	if call.validate != nil {
		if err := call.validate(); err != nil {
			return meta, fmt.Errorf("reject output: %w", err)
		}
	}
	// Persist the output where the cycle looks for it when it resumes.
	if call.outputPath != "" {
		if err := os.WriteFile(call.outputPath, payload, 0o600); err != nil {
			return meta, fmt.Errorf("write output: %w", err)
		}
		t.archive(ctx, response.ThreadID, &meta)
	}
	return meta, nil
}

// archive is best effort: the result is already saved, so a failure leaves the
// thread in the list and only adds a note to the run's stderr.
func (t T3) archive(ctx context.Context, threadID string, meta *Metadata) {
	if t.Archive == nil || threadID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t3ArchiveTimeout)
	defer cancel()
	if err := t.Archive(ctx, threadID); err != nil {
		note := fmt.Sprintf("remontoire: thread %s was not archived: %s", threadID, errorText(err.Error(), maxErrorDetail))
		meta.Stderr = append(meta.Stderr, "\n"+note+"\n"...)
		log.Print(note)
	}
}

// t3StageDir is where the files for one run are staged: beside the output
// artifact, which the t3 daemon can read even when this process has a private
// /tmp. "" means os.TempDir.
func t3StageDir(outputPath string) string {
	if outputPath != "" && filepath.IsAbs(outputPath) {
		return filepath.Dir(outputPath)
	}
	return ""
}

// t3SchemaFile returns a schema file for --output-schema that T3 accepts. It is
// path itself if that schema needs no change, and otherwise a private temporary
// file.
func t3SchemaFile(stageDir, path string, inline []byte) (string, func(), error) {
	keep := func() {}
	raw := inline
	if path != "" {
		var err error
		if raw, err = os.ReadFile(path); err != nil {
			return "", keep, fmt.Errorf("read schema: %w", err)
		}
	} else if len(raw) == 0 {
		return "", keep, fmt.Errorf("schema JSON or path is required")
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", keep, fmt.Errorf("schema is invalid JSON: %w", err)
	}
	schema, ok := value.(map[string]any)
	if !ok {
		return "", keep, fmt.Errorf("schema must be a JSON object")
	}
	changed, err := prepareT3Schema(schema)
	if err != nil {
		return "", keep, fmt.Errorf("prepare t3 schema: %w", err)
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return "", keep, fmt.Errorf("prepare t3 schema: %w", err)
	}
	if len(data) > t3MaxOutputSchemaBytes {
		return "", keep, fmt.Errorf("schema is %d bytes, exceeding the %d-byte T3 schema limit", len(data), t3MaxOutputSchemaBytes)
	}
	if path != "" && !changed {
		return path, keep, nil
	}
	file, remove, err := t3TempFile(stageDir, ".remontoire-t3-schema-*.json", data)
	if err != nil {
		return "", keep, fmt.Errorf("create t3 schema file: %w", err)
	}
	return file, remove, nil
}

// prepareT3Schema removes, in place, every "pattern" keyword from schema and its
// subschemas, and reports whether it found one. A digest pattern leaves its
// length behind; Remontoire checks digests itself after the run. It visits only
// the places that hold subschemas, so a property or definition that is named
// "pattern" stays. Removing "patternProperties" would change which objects are
// valid, so that is an error.
func prepareT3Schema(schema map[string]any) (bool, error) {
	if _, ok := schema["patternProperties"]; ok {
		return false, fmt.Errorf("patternProperties is not supported by T3")
	}
	changed := false
	if value, ok := schema["pattern"]; ok {
		pattern, isString := value.(string)
		if !isString {
			return false, fmt.Errorf("pattern must be a string")
		}
		delete(schema, "pattern")
		changed = true
		if kind, typed := schema["type"]; pattern == t3DigestPattern && (!typed || kind == "string") {
			for _, keyword := range []string{"minLength", "maxLength"} {
				if _, present := schema[keyword]; !present {
					schema[keyword] = float64(64)
				}
			}
		}
	}
	for keyword, value := range schema {
		var children []any
		switch keyword {
		case "items", "additionalProperties", "contains", "propertyNames", "not", "if", "then", "else",
			"unevaluatedItems", "unevaluatedProperties", "contentSchema":
			children = []any{value}
		case "properties", "$defs", "definitions", "dependentSchemas":
			named, _ := value.(map[string]any)
			for _, child := range named {
				children = append(children, child)
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			children, _ = value.([]any)
		}
		for _, child := range children {
			// A subschema can also be true or false.
			object, ok := child.(map[string]any)
			if !ok {
				continue
			}
			found, err := prepareT3Schema(object)
			if err != nil {
				return false, err
			}
			changed = changed || found
		}
	}
	return changed, nil
}

// t3StageJSON stages sanitized JSON for a thread to read. It indents it, which
// changes only whitespace, because the sanitized form is a single line and an
// agent's file reader pages by line. A long string value is still a long line,
// so the prompt also tells the thread to fall back to byte ranges.
func t3StageJSON(outputPath, kind string, sanitized []byte) (t3DataFile, func(), error) {
	var indented bytes.Buffer
	if err := json.Indent(&indented, sanitized, "", "  "); err != nil {
		return t3DataFile{}, func() {}, fmt.Errorf("indent t3 %s: %w", kind, err)
	}
	path, digest, remove, err := t3StageDataFile(t3StageDir(outputPath), kind, indented.Bytes())
	return t3DataFile{path: path, digest: digest, size: indented.Len()}, remove, err
}

// t3StageDataFile writes already-sanitized data to a private file in stageDir
// and returns its SHA-256. remove unlinks the file.
func t3StageDataFile(stageDir, kind string, data []byte) (path string, digest string, remove func(), err error) {
	path, remove, err = t3TempFile(stageDir, ".remontoire-t3-"+kind+"-*.json", data)
	if err != nil {
		return "", "", remove, fmt.Errorf("create t3 %s file: %w", kind, err)
	}
	sum := sha256.Sum256(data)
	return path, hex.EncodeToString(sum[:]), remove, nil
}

// t3TempFile writes data to a new file in dir. os.CreateTemp makes it 0600.
func t3TempFile(dir, pattern string, data []byte) (string, func(), error) {
	keep := func() {}
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", keep, err
	}
	remove := func() { _ = os.Remove(file.Name()) }
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		remove()
		return "", keep, err
	}
	return file.Name(), remove, nil
}

// t3Response is the `t3 thread start --wait --json` result.
type t3Response struct {
	ThreadID string          `json:"threadId"`
	Status   string          `json:"status"`
	Error    json.RawMessage `json:"error"`
	Output   json.RawMessage `json:"output"`
}

func decodeT3Response(stdout []byte) (t3Response, error) {
	var response t3Response
	if err := strictjson.RejectDuplicateKeys(stdout); err != nil {
		return t3Response{}, err
	}
	if err := strictjson.RejectCaseAliases(stdout, &response); err != nil {
		return t3Response{}, err
	}
	if err := json.Unmarshal(stdout, &response); err != nil {
		return t3Response{}, err
	}
	return response, nil
}

// structuredOutput accepts the output as a JSON object or as a string holding
// one.
func (r t3Response) structuredOutput() ([]byte, error) {
	payload := []byte(strings.TrimSpace(string(r.Output)))
	if len(payload) > 0 && payload[0] == '"' {
		var encoded string
		if err := json.Unmarshal(payload, &encoded); err != nil {
			return nil, fmt.Errorf("decode output: %w", err)
		}
		payload = []byte(strings.TrimSpace(encoded))
	}
	if len(payload) == 0 || string(payload) == "null" {
		return nil, fmt.Errorf("t3 run returned no structured output")
	}
	return payload, nil
}

// errorValue is the reported error, or "" when the field is absent, null or an
// empty string.
func (r t3Response) errorValue() string {
	switch value := strings.TrimSpace(string(r.Error)); value {
	case "null", `""`:
		return ""
	default:
		return value
	}
}

// detail describes a failed run for an error message, redacted and bounded.
func (r t3Response) detail(stderr []byte) string {
	var parts []string
	if r.ThreadID != "" {
		parts = append(parts, "thread="+r.ThreadID)
	}
	if r.Status != "" {
		parts = append(parts, "status="+r.Status)
	}
	if message := r.errorValue(); message != "" {
		parts = append(parts, "error="+message)
	} else if message := strings.TrimSpace(string(stderr)); message != "" {
		parts = append(parts, "stderr="+message)
	}
	if message := errorText(strings.Join(parts, " "), maxErrorDetail); message != "" {
		return "; " + message
	}
	return ""
}
