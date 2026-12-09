package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/iravelmakina/capstone-kv/internal/ops"
)

// The ops agent on the Gemini API (ADR-0041): the same tools, prompt and proposal as the
// Anthropic loop in agent.go, in Gemini's function-calling form. Gemini doesn't enforce a
// function's schema strictly, so parseProposal checks the proposal and a malformed one is
// sent back once; the checks in internal/ops still decide whether it can be approved.

// GeminiModel is genai's Models (client.Models), or a fake in tests.
type GeminiModel interface {
	GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
}

const (
	defaultGeminiModel = "gemini-3.5-flash-lite" // free tier, evaluated 6/6 (ADR-0041); 2.5 is closed to new keys
	maxRateRetries     = 3                       // 429s per request before giving up (ADR-0041)
	defaultRateDelay   = 20 * time.Second        // when the API doesn't say how long to wait
	maxRateDelay       = 2 * time.Minute         // longer means a daily quota: give up now
)

var errRateLimited = errors.New("rate limited")

// requestTimeout bounds one model request: the genai client has no timeout of its own, and
// a free-tier request was seen hanging for two hours (a var so tests can shorten it).
var requestTimeout = 2 * time.Minute

// geminiTools declares the read-only tools and propose as Gemini functions. Schemas go as
// JSON Schema without additionalProperties (not needed: the tools check their input).
func geminiTools() []*genai.Tool {
	var decls []*genai.FunctionDeclaration
	for _, tl := range ops.Tools() {
		d := &genai.FunctionDeclaration{Name: tl.Name, Description: tl.Description}
		if props, _ := tl.Schema["properties"].(map[string]any); len(props) > 0 {
			schema := maps.Clone(tl.Schema)
			delete(schema, "additionalProperties")
			d.ParametersJsonSchema = schema
		}
		decls = append(decls, d)
	}
	decls = append(decls, &genai.FunctionDeclaration{
		Name:        "propose",
		Description: proposeDescription,
		ParametersJsonSchema: map[string]any{"type": "object", "properties": proposeProperties(false),
			"required": proposeRequired},
	})
	return []*genai.Tool{{FunctionDeclarations: decls}}
}

// runGemini asks Gemini for one proposal, running its function calls, and returns the run.
// Every turn must call a function (mode ANY), so the run ends with propose or an error.
func runGemini(ctx context.Context, m GeminiModel, tools Tools, model, id string, now func() time.Time,
	sleep func(time.Duration)) (*Run, error) {
	run := &Run{ID: id, Started: now().UTC(), Provider: "gemini", Model: model}
	config := &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(systemPrompt, genai.RoleUser),
		Tools:             geminiTools(),
		ToolConfig: &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{
			Mode: genai.FunctionCallingConfigModeAny}},
	}
	contents := []*genai.Content{genai.NewContentFromText("Look at the store now and propose one action.", genai.RoleUser)}
	bad := 0
	for turn := 0; turn < maxTurns; turn++ {
		resp, err := generate(ctx, m, model, contents, config, sleep)
		if err != nil {
			return run, err
		}
		if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
			reason := "no candidate"
			if resp.PromptFeedback != nil {
				reason = string(resp.PromptFeedback.BlockReason)
			}
			return run, fmt.Errorf("the model returned nothing: %s", reason)
		}
		// The model's turn goes back as it came (with any thought signatures).
		contents = append(contents, resp.Candidates[0].Content)
		calls := resp.FunctionCalls()
		if len(calls) == 0 {
			return run, errNoProposal
		}
		var parts []*genai.Part
		for _, fc := range calls {
			input, _ := json.Marshal(fc.Args)
			if fc.Name == "propose" {
				p, err := parseProposal(input)
				call := Call{Tool: fc.Name, Input: input}
				if err != nil {
					call.Error = err.Error()
					run.Calls = append(run.Calls, call)
					if bad++; bad >= maxBad {
						return run, errMalformed
					}
					parts = append(parts, functionResponse(fc, map[string]any{"error": "invalid proposal: " + err.Error()}))
					continue
				}
				p.ID, p.Created = id, now().UTC()
				run.Proposal = &p
				run.Calls = append(run.Calls, call)
				return run, nil // one proposal ends the run
			}
			out, err := tools.Run(ctx, fc.Name, input)
			call := Call{Tool: fc.Name, Input: input, Result: out}
			result := map[string]any{"output": out}
			if err != nil {
				call.Error = err.Error()
				result = map[string]any{"error": err.Error()}
			}
			run.Calls = append(run.Calls, call)
			parts = append(parts, functionResponse(fc, result))
		}
		contents = append(contents, genai.NewContentFromParts(parts, genai.RoleUser))
	}
	return run, fmt.Errorf("no proposal after %d tool rounds", maxTurns)
}

func functionResponse(fc *genai.FunctionCall, response map[string]any) *genai.Part {
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: fc.ID, Name: fc.Name, Response: response}}
}

// generate calls the model, waiting and retrying on 429 (the free tier's limits) at most
// maxRateRetries times, for as long as the API asks (its RetryInfo), else defaultRateDelay.
func generate(ctx context.Context, m GeminiModel, model string, contents []*genai.Content,
	config *genai.GenerateContentConfig, sleep func(time.Duration)) (*genai.GenerateContentResponse, error) {
	for attempt := 0; ; attempt++ {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		resp, err := m.GenerateContent(rctx, model, contents, config)
		cancel()
		if err != nil && rctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return nil, fmt.Errorf("no answer from the model in %s: %w", requestTimeout, err)
		}
		var apiErr genai.APIError
		if err == nil || !errors.As(err, &apiErr) || apiErr.Code != 429 {
			return resp, err
		}
		if attempt == maxRateRetries {
			return nil, fmt.Errorf("%w after %d retries: %s", errRateLimited, maxRateRetries, apiErr.Message)
		}
		// A free-tier daily quota answers 429 with a wait of hours (17 h was seen): don't sleep
		// through it, end the run.
		d := retryDelay(apiErr)
		if d > maxRateDelay {
			return nil, fmt.Errorf("%w: the API asks to wait %s (a daily quota?): %s", errRateLimited, d.Round(time.Minute), apiErr.Message)
		}
		sleep(d)
	}
}

// retryDelay reads google.rpc.RetryInfo's retryDelay ("17s") from a 429's details.
func retryDelay(e genai.APIError) time.Duration {
	for _, d := range e.Details {
		if t, _ := d["@type"].(string); !strings.HasSuffix(t, "RetryInfo") {
			continue
		}
		if s, _ := d["retryDelay"].(string); s != "" {
			if v, err := time.ParseDuration(s); err == nil {
				return v + time.Second
			}
		}
	}
	return defaultRateDelay
}
