package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// LLM wraps the Claude Messages API for the three jobs in ARCHITECTURE.md §9.
// Every call: frozen system prompt (cached) -> stable per-call context
// (cached) -> volatile tail. Output is constrained JSON (structured outputs).
type LLM struct {
	cfg    Config
	client anthropic.Client
	http   *http.Client
}

func NewLLM(cfg Config) *LLM {
	return &LLM{cfg: cfg, client: anthropic.NewClient(), http: &http.Client{Timeout: 15 * time.Second}}
}

type Req struct {
	System    string         // frozen per job
	Stable    string         // per-call context; cached
	Volatile  string         // changes every request
	Schema    map[string]any // JSON schema for the reply
	Effort    anthropic.BetaOutputConfigEffort
	Fast      bool
	MaxTokens int64
}

type Usage struct {
	CacheRead, CacheWrite, Input, Output int64
	Took                                 time.Duration
}

var ErrRefused = errors.New("model declined the request")

// JSON runs one request and unmarshals the structured reply into out.
func (l *LLM) JSON(ctx context.Context, r Req, out any) (Usage, error) {
	start := time.Now()
	content := []anthropic.BetaContentBlockParamUnion{}
	if r.Stable != "" {
		content = append(content, anthropic.BetaContentBlockParamUnion{OfText: &anthropic.BetaTextBlockParam{
			Text: r.Stable, CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}})
	}
	content = append(content, anthropic.NewBetaTextBlock(r.Volatile))
	if r.MaxTokens == 0 {
		r.MaxTokens = 4000
	}
	p := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(l.cfg.Model),
		MaxTokens: r.MaxTokens,
		System: []anthropic.BetaTextBlockParam{{
			Text: r.System, CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(content...)},
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: r.Effort, Format: anthropic.BetaJSONOutputFormatParam{Schema: r.Schema}},
		Fallbacks:    anthropic.BetaFallbacksParamOfDefault(),
		Betas:        []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	if r.Fast {
		p.Speed = anthropic.BetaMessageNewParamsSpeedFast
	}
	msg, err := l.client.Beta.Messages.New(ctx, p)
	u := Usage{Took: time.Since(start)}
	if err != nil {
		return u, err
	}
	u.CacheRead, u.CacheWrite = msg.Usage.CacheReadInputTokens, msg.Usage.CacheCreationInputTokens
	u.Input, u.Output = msg.Usage.InputTokens, msg.Usage.OutputTokens
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		return u, ErrRefused
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	if msg.StopReason == anthropic.BetaStopReasonMaxTokens {
		return u, fmt.Errorf("reply cut off at max_tokens (%d)", r.MaxTokens)
	}
	if err := json.Unmarshal([]byte(text.String()), out); err != nil {
		return u, fmt.Errorf("parse structured reply: %w", err)
	}
	return u, nil
}

// Prewarm writes the cache for System+Stable so the first tap reads it.
func (l *LLM) Prewarm(ctx context.Context, system, stable string, schema map[string]any) {
	var out map[string]any
	_, err := l.JSON(ctx, Req{System: system, Stable: stable, Volatile: "Warm-up request. Reply with the minimum valid JSON.",
		Schema: schema, Effort: anthropic.BetaOutputConfigEffortLow, MaxTokens: 2000}, &out)
	if err != nil {
		log.Printf("prewarm: %v", err)
	}
}

// Embed returns Voyage embeddings, or nil when VOYAGE_API_KEY is not set.
func (l *LLM) Embed(ctx context.Context, texts []string, inputType string) ([][]float32, error) {
	if l.cfg.VoyageKey == "" || len(texts) == 0 {
		return nil, nil
	}
	body, _ := json.Marshal(map[string]any{"input": texts, "model": l.cfg.VoyageModel, "input_type": inputType})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.voyageai.com/v1/embeddings", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+l.cfg.VoyageKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("voyage %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	res := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < len(res) {
			res[d.Index] = d.Embedding
		}
	}
	return res, nil
}

// ---- JSON schema helpers (structured outputs need closed objects) ----

func obj(props map[string]any) map[string]any {
	req := make([]string, 0, len(props))
	for k := range props {
		req = append(req, k)
	}
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}
func str() map[string]any                     { return map[string]any{"type": "string"} }
func num() map[string]any                     { return map[string]any{"type": "number"} }
func integer() map[string]any                 { return map[string]any{"type": "integer"} }
func boolean() map[string]any                 { return map[string]any{"type": "boolean"} }
func arr(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
func enum(vals ...string) map[string]any      { return map[string]any{"type": "string", "enum": vals} }
