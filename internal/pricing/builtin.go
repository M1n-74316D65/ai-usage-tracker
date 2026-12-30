// Package pricing resolves per-model token pricing from admin overrides,
// a synced models.dev catalog, and a curated built-in fallback table.
package pricing

import "github.com/Dukko/ai-usage-tracker/internal/core"

func floatPtrCopy(v float64) *float64 {
	c := v
	return &c
}

type builtinEntry struct {
	model      string
	input      float64
	output     float64
	cacheRead  *float64
	cacheWrite *float64
}

func cr(v float64) *float64 { return &v }
func cw(v float64) *float64 { return &v }

// Curated USD-per-1M-token fallback prices for flagship models across major labs.
var builtinEntries = []builtinEntry{
	// Anthropic
	{model: "claude-opus-5-6", input: 4.00, output: 20.00, cacheRead: cr(0.20), cacheWrite: cw(5.00)},
	{model: "claude-opus-5-5", input: 4.00, output: 20.00, cacheRead: cr(0.20), cacheWrite: cw(5.00)},
	{model: "claude-opus-5", input: 5.00, output: 25.00, cacheRead: cr(0.50), cacheWrite: cw(6.25)},
	{model: "claude-sonnet-5-6", input: 2.00, output: 10.00, cacheRead: cr(0.10), cacheWrite: cw(2.50)},
	{model: "claude-sonnet-5-5", input: 2.00, output: 10.00, cacheRead: cr(0.10), cacheWrite: cw(2.50)},
	{model: "claude-haiku-5-5", input: 0.10, output: 0.50, cacheRead: cr(0.01), cacheWrite: cw(0.125)},
	{model: "claude-opus-4-6", input: 5.00, output: 25.00, cacheRead: cr(0.50), cacheWrite: cw(6.25)},
	{model: "claude-opus-4-5", input: 5.00, output: 25.00, cacheRead: cr(0.50), cacheWrite: cw(6.25)},
	{model: "claude-opus-4-1", input: 15.00, output: 75.00, cacheRead: cr(1.50), cacheWrite: cw(18.75)},
	{model: "claude-opus-4", input: 15.00, output: 75.00, cacheRead: cr(1.50), cacheWrite: cw(18.75)},
	{model: "claude-sonnet-4-6", input: 3.00, output: 15.00, cacheRead: cr(0.30), cacheWrite: cw(3.75)},
	{model: "claude-sonnet-4-5", input: 3.00, output: 15.00, cacheRead: cr(0.30), cacheWrite: cw(3.75)},
	{model: "claude-sonnet-4", input: 3.00, output: 15.00, cacheRead: cr(0.30), cacheWrite: cw(3.75)},
	{model: "claude-haiku-4-5", input: 1.00, output: 5.00, cacheRead: cr(0.10), cacheWrite: cw(1.25)},
	{model: "claude-3-7-sonnet", input: 3.00, output: 15.00, cacheRead: cr(0.30), cacheWrite: cw(3.75)},
	{model: "claude-3-5-sonnet", input: 3.00, output: 15.00, cacheRead: cr(0.30), cacheWrite: cw(3.75)},
	{model: "claude-3-5-haiku", input: 0.80, output: 4.00, cacheRead: cr(0.08), cacheWrite: cw(1.00)},
	{model: "claude-3-opus", input: 15.00, output: 75.00, cacheRead: cr(1.50), cacheWrite: cw(18.75)},
	{model: "claude-3-haiku", input: 0.25, output: 1.25, cacheRead: cr(0.03), cacheWrite: cw(0.30)},

	// OpenAI
	{model: "gpt-5.2", input: 1.75, output: 14.00, cacheRead: cr(0.175)},
	{model: "gpt-5.1", input: 1.25, output: 10.00, cacheRead: cr(0.125)},
	{model: "gpt-5", input: 1.25, output: 10.00, cacheRead: cr(0.125)},
	{model: "gpt-5-mini", input: 0.25, output: 2.00, cacheRead: cr(0.025)},
	{model: "gpt-5-nano", input: 0.05, output: 0.40, cacheRead: cr(0.005)},
	{model: "gpt-4.1", input: 2.00, output: 8.00, cacheRead: cr(0.50)},
	{model: "gpt-4.1-mini", input: 0.40, output: 1.60, cacheRead: cr(0.10)},
	{model: "gpt-4.1-nano", input: 0.10, output: 0.40, cacheRead: cr(0.025)},
	{model: "gpt-4o", input: 2.50, output: 10.00, cacheRead: cr(1.25)},
	{model: "gpt-4o-mini", input: 0.15, output: 0.60, cacheRead: cr(0.075)},
	{model: "o4-mini", input: 1.10, output: 4.40, cacheRead: cr(0.275)},
	{model: "o3", input: 2.00, output: 8.00, cacheRead: cr(0.50)},
	{model: "o3-mini", input: 1.10, output: 4.40, cacheRead: cr(0.55)},
	{model: "o1", input: 15.00, output: 60.00, cacheRead: cr(7.50)},
	{model: "o1-mini", input: 1.10, output: 4.40, cacheRead: cr(0.55)},
	{model: "codex-mini-latest", input: 1.50, output: 6.00, cacheRead: cr(0.375)},

	// Google
	{model: "gemini-4-carbon", input: 4.00, output: 20.00, cacheRead: cr(0.20)},
	{model: "gemini-4-argon", input: 4.00, output: 20.00, cacheRead: cr(0.20)},
	{model: "gemini-4-neon", input: 3.00, output: 15.00, cacheRead: cr(0.15)},
	{model: "gemini-helium", input: 1.50, output: 7.50, cacheRead: cr(0.075)},
	{model: "gemini-4-hydrogen", input: 1.50, output: 7.50, cacheRead: cr(0.075)},
	{model: "gemini-3.8-flash", input: 0.75, output: 3.75, cacheRead: cr(0.075)},
	{model: "gemini-2.5-pro", input: 1.25, output: 10.00, cacheRead: cr(0.31)},
	{model: "gemini-2.5-flash", input: 0.30, output: 2.50, cacheRead: cr(0.075)},
	{model: "gemini-2.5-flash-lite", input: 0.10, output: 0.40, cacheRead: cr(0.025)},
	{model: "gemini-2.0-flash", input: 0.10, output: 0.40, cacheRead: cr(0.025)},

	// DeepSeek
	{model: "deepseek-chat", input: 0.27, output: 1.10, cacheRead: cr(0.07)},
	{model: "deepseek-reasoner", input: 0.55, output: 2.19, cacheRead: cr(0.14)},
	{model: "deepseek-v3", input: 0.27, output: 1.10, cacheRead: cr(0.07)},
	{model: "deepseek-r1", input: 0.55, output: 2.19, cacheRead: cr(0.14)},

	// xAI
	{model: "grok-4", input: 3.00, output: 15.00, cacheRead: cr(0.75)},
	{model: "grok-3", input: 3.00, output: 15.00, cacheRead: cr(0.75)},
	{model: "grok-3-mini", input: 0.30, output: 0.50, cacheRead: cr(0.075)},

	// Mistral
	{model: "mistral-large-latest", input: 2.00, output: 6.00},
	{model: "codestral-latest", input: 0.30, output: 0.90},

	// Qwen
	{model: "qwen3-coder", input: 0.29, output: 1.20},

	// Meta
	{model: "llama-3.3-70b-instruct", input: 0.12, output: 0.30},
}

// BuiltinPrices returns a fresh copy of the curated built-in fallback price table.
// Rates are USD per 1,000,000 tokens.
func BuiltinPrices() map[string]core.ModelPrice {
	out := make(map[string]core.ModelPrice, len(builtinEntries))
	for _, e := range builtinEntries {
		p := core.ModelPrice{
			Model:  e.model,
			Input:  e.input,
			Output: e.output,
			Source: core.PriceSourceBuiltin,
		}
		if e.cacheRead != nil {
			p.CacheRead = floatPtrCopy(*e.cacheRead)
		}
		if e.cacheWrite != nil {
			p.CacheWrite = floatPtrCopy(*e.cacheWrite)
		}
		out[e.model] = p
	}
	return out
}
