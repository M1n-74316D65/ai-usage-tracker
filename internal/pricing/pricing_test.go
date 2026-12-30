package pricing

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

func floatPtr(v float64) *float64 { return &v }

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "pricing.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func indexByModel(prices []core.ModelPrice) map[string]core.ModelPrice {
	out := make(map[string]core.ModelPrice, len(prices))
	for _, p := range prices {
		out[p.Model] = p
	}
	return out
}

func TestParseModelsDevJSON(t *testing.T) {
	const now int64 = 1700001234
	payload := `{
		"openrouter": {
			"models": {
				"claude-sonnet-4-5": {
					"cost": {"input": 3.5, "output": 17.5, "cache_read": 0.35, "cache_write": 4.0}
				},
				"anthropic/claude-sonnet-4.5": {
					"cost": {"input": 3.2, "output": 16.0, "cache_read": 0.32}
				},
				"vendor-only/unique-model": {
					"cost": {"input": 1.25, "output": 5.0, "cache_read": 0}
				}
			}
		},
		"togetherai": {
			"models": {
				"claude-sonnet-4-5": {
					"cost": {"input": 4.0, "output": 20.0}
				}
			}
		},
		"github-copilot": {
			"models": {
				"claude-sonnet-4-5": {
					"cost": {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}
				}
			}
		},
		"anthropic": {
			"models": {
				"claude-sonnet-4-5": {
					"cost": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write": 3.75}
				},
				"claude-sonnet-4.5": {
					"cost": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write": 3.75}
				},
				"no-cost": {},
				"negative-input": {
					"cost": {"input": -1.0, "output": 2.0}
				},
				"negative-cache": {
					"cost": {"input": 1.0, "output": 2.0, "cache_read": -0.5}
				},
				"zero-wrapper": {
					"cost": {"input": 0, "output": 0}
				},
				"zero-cache-read": {
					"cost": {"input": 2.0, "output": 8.0, "cache_read": 0}
				}
			}
		},
		"openai": {
			"models": {
				"gpt-4o": {
					"cost": {"input": 2.5, "output": 10.0, "cache_read": 1.25}
				}
			}
		},
		"google": {
			"models": {
				"gemini-2.5-pro": {
					"cost": {"input": 1.25, "output": 10.0}
				}
			}
		},
		"deepseek": {
			"models": {
				"deepseek-chat": {
					"cost": {"input": 0.27, "output": 1.10}
				}
			}
		},
		"xai": {
			"models": {
				"grok-4": {
					"cost": {"input": 3.0, "output": 15.0}
				}
			}
		},
		"mistral": {
			"models": {
				"mistral-large-latest": {
					"cost": {"input": 2.0, "output": 6.0}
				}
			}
		}
	}`

	prices, err := ParseModelsDevJSON(strings.NewReader(payload), now)
	if err != nil {
		t.Fatalf("ParseModelsDevJSON: %v", err)
	}
	byModel := indexByModel(prices)

	// Both prefixed and bare entries must exist with catalog source and timestamp.
	for _, key := range []string{
		"anthropic/claude-sonnet-4-5",
		"claude-sonnet-4-5",
		"openrouter/claude-sonnet-4-5",
		"togetherai/claude-sonnet-4-5",
		"openrouter/anthropic/claude-sonnet-4.5",
		"anthropic/claude-sonnet-4.5",
		"openai/gpt-4o",
		"gpt-4o",
		"google/gemini-2.5-pro",
		"gemini-2.5-pro",
		"deepseek/deepseek-chat",
		"deepseek-chat",
		"xai/grok-4",
		"grok-4",
		"mistral/mistral-large-latest",
		"mistral-large-latest",
		"openrouter/vendor-only/unique-model",
		"vendor-only/unique-model",
	} {
		p, ok := byModel[key]
		if !ok {
			t.Errorf("missing expected key %q", key)
			continue
		}
		if p.Source != core.PriceSourceCatalog {
			t.Errorf("%q: want source %q, got %q", key, core.PriceSourceCatalog, p.Source)
		}
		if p.UpdatedAt != now {
			t.Errorf("%q: want updated_at %d, got %d", key, now, p.UpdatedAt)
		}
	}

	// First-party lab beats resellers for bare model key regardless of JSON order.
	bare, ok := byModel["claude-sonnet-4-5"]
	if !ok || bare.Input != 3.0 || bare.Output != 15.0 {
		t.Fatalf("first-party anthropic should win bare claude-sonnet-4-5, got %+v (ok=%v)", bare, ok)
	}
	if orPrefixed := byModel["openrouter/claude-sonnet-4-5"]; orPrefixed.Input != 3.5 || orPrefixed.Output != 17.5 {
		t.Fatalf("openrouter prefixed entry should retain its own rate, got %+v", orPrefixed)
	}
	if unprefixed := byModel["anthropic/claude-sonnet-4.5"]; unprefixed.Input != 3.0 || unprefixed.Output != 15.0 {
		t.Fatalf("first-party anthropic should win anthropic/claude-sonnet-4.5 over openrouter, got %+v", unprefixed)
	}

	// Zero-priced subscription wrapper and invalid entries must be skipped.
	for _, skipped := range []string{
		"github-copilot/claude-sonnet-4-5",
		"anthropic/no-cost",
		"no-cost",
		"anthropic/negative-input",
		"negative-input",
		"anthropic/negative-cache",
		"negative-cache",
		"anthropic/zero-wrapper",
		"zero-wrapper",
	} {
		if p, exists := byModel[skipped]; exists {
			t.Errorf("expected %q to be skipped, got %+v", skipped, p)
		}
	}

	// Explicit cache_read: 0 must be preserved when input > 0.
	zeroCache, ok := byModel["anthropic/zero-cache-read"]
	if !ok {
		t.Fatal("missing anthropic/zero-cache-read")
	}
	if zeroCache.CacheRead == nil || *zeroCache.CacheRead != 0 {
		t.Fatalf("want explicit CacheRead=&0, got %v", zeroCache.CacheRead)
	}
	if zeroCache.CacheWrite != nil {
		t.Fatalf("want nil CacheWrite, got %v", *zeroCache.CacheWrite)
	}

	// Malformed JSON and empty catalogs must error.
	if _, err := ParseModelsDevJSON(strings.NewReader("{bad json"), now); err == nil {
		t.Error("expected error for malformed JSON")
	}
	if _, err := ParseModelsDevJSON(strings.NewReader(`{}`), now); err == nil {
		t.Error("expected error for empty catalog")
	}
	if _, err := ParseModelsDevJSON(strings.NewReader(`{"github-copilot":{"models":{"m":{"cost":{"input":0,"output":0}}}}}`), now); err == nil {
		t.Error("expected error when all models are filtered out")
	}
}

func TestParseModelsDevJSONPriorityIndependentOfOrder(t *testing.T) {
	// Verify every listed first-party lab beats openrouter and togetherai.
	labs := []string{"anthropic", "openai", "google", "deepseek", "xai", "mistral"}
	for _, lab := range labs {
		t.Run(lab, func(t *testing.T) {
			payload := `{
				"openrouter": {"models": {"shared-model": {"cost": {"input": 9, "output": 9}}}},
				"togetherai": {"models": {"shared-model": {"cost": {"input": 8, "output": 8}}}},
				"` + lab + `": {"models": {"shared-model": {"cost": {"input": 1, "output": 2}}}}
			}`
			prices, err := ParseModelsDevJSON(strings.NewReader(payload), 100)
			if err != nil {
				t.Fatalf("ParseModelsDevJSON: %v", err)
			}
			byModel := indexByModel(prices)
			got := byModel["shared-model"]
			if got.Input != 1 || got.Output != 2 {
				t.Fatalf("lab %s should beat resellers, got %+v", lab, got)
			}
		})
	}
}

func TestParseModelsDevJSONOpenRouterUnprefixedFallback(t *testing.T) {
	payload := `{
		"openrouter": {
			"models": {
				"anthropic/exclusive-model-4.5": {
					"cost": {"input": 4.2, "output": 21.0}
				}
			}
		}
	}`
	prices, err := ParseModelsDevJSON(strings.NewReader(payload), 200)
	if err != nil {
		t.Fatalf("ParseModelsDevJSON: %v", err)
	}
	byModel := indexByModel(prices)
	for _, key := range []string{
		"openrouter/anthropic/exclusive-model-4.5",
		"anthropic/exclusive-model-4.5",
	} {
		p, ok := byModel[key]
		if !ok || p.Input != 4.2 || p.Output != 21.0 {
			t.Errorf("key %q: got (%+v, ok=%v), want 4.2/21.0", key, p, ok)
		}
	}
}

func TestBuiltinPrices(t *testing.T) {
	bp := BuiltinPrices()
	required := []string{
		"claude-opus-4-6", "claude-opus-4-5", "claude-opus-4-1", "claude-opus-4",
		"claude-sonnet-4-6", "claude-sonnet-4-5", "claude-sonnet-4",
		"claude-haiku-4-5", "claude-3-7-sonnet", "claude-3-5-sonnet", "claude-3-5-haiku",
		"claude-3-opus", "claude-3-haiku",
		"gpt-5.2", "gpt-5.1", "gpt-5", "gpt-5-mini", "gpt-5-nano",
		"gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano", "gpt-4o", "gpt-4o-mini",
		"o4-mini", "o3", "o3-mini", "o1", "o1-mini", "codex-mini-latest",
		"gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.5-flash-lite", "gemini-2.0-flash",
		"deepseek-chat", "deepseek-reasoner", "deepseek-v3", "deepseek-r1",
		"grok-4", "grok-3", "grok-3-mini",
		"mistral-large-latest", "codestral-latest",
		"qwen3-coder",
		"llama-3.3-70b-instruct",
	}
	for _, m := range required {
		p, ok := bp[m]
		if !ok {
			t.Errorf("missing builtin model %q", m)
			continue
		}
		if p.Source != core.PriceSourceBuiltin {
			t.Errorf("%q: want source %q, got %q", m, core.PriceSourceBuiltin, p.Source)
		}
		if p.Input <= 0 || p.Output <= 0 {
			t.Errorf("%q: expected positive input/output rates, got %+v", m, p)
		}
	}

	// Returned map must be a copy so mutation does not affect future calls.
	bp["claude-sonnet-4-5"] = core.ModelPrice{Model: "claude-sonnet-4-5", Input: 999}
	bp2 := BuiltinPrices()
	if bp2["claude-sonnet-4-5"].Input == 999 {
		t.Fatal("mutating BuiltinPrices() result mutated internal table")
	}
}

func TestResolverLookup(t *testing.T) {
	catalog := []core.ModelPrice{
		{Model: "anthropic/claude-sonnet-4-5", Input: 3.1, Output: 15.1, Source: core.PriceSourceCatalog},
		{Model: "claude-sonnet-4-5", Input: 3.2, Output: 15.2, Source: core.PriceSourceCatalog},
		{Model: "claude-opus-4-6", Input: 5.5, Output: 25.5, Source: core.PriceSourceCatalog},
		{Model: "gpt-4o", Input: 2.6, Output: 10.6, Source: core.PriceSourceCatalog},
		{Model: "deepseek-chat-v3", Input: 0.28, Output: 1.12, Source: core.PriceSourceCatalog},
		{Model: "deepseek-chat", Input: 0.29, Output: 1.14, Source: core.PriceSourceCatalog},
		{Model: "claude-3-5-sonnet", Input: 3.3, Output: 15.3, Source: core.PriceSourceCatalog},
	}
	overrides := []core.ModelPrice{
		{Model: "claude-opus-4-6", Input: 9.9, Output: 49.9, Source: core.PriceSourceOverride},
		{Model: "ollama/llama3", Input: 0, Output: 0, CacheRead: floatPtr(0), Source: core.PriceSourceOverride},
	}
	r := NewResolver(catalog, overrides)

	// Override > catalog > builtin.
	p, ok := r.Lookup("claude-opus-4-6")
	if !ok || p.Source != core.PriceSourceOverride || p.Input != 9.9 {
		t.Fatalf("expected override for claude-opus-4-6, got (%+v, ok=%v)", p, ok)
	}
	// Explicit $0/$0 admin override must return ok == true and Input == 0.
	p, ok = r.Lookup("ollama/llama3")
	if !ok || p.Source != core.PriceSourceOverride || p.Input != 0 || p.Output != 0 {
		t.Fatalf("expected $0/$0 override for ollama/llama3, got (%+v, ok=%v)", p, ok)
	}
	// Catalog > builtin.
	p, ok = r.Lookup("gpt-4o")
	if !ok || p.Source != core.PriceSourceCatalog || p.Input != 2.6 {
		t.Fatalf("expected catalog for gpt-4o, got (%+v, ok=%v)", p, ok)
	}
	// Builtin fallback.
	p, ok = r.Lookup("gemini-2.5-flash")
	if !ok || p.Source != core.PriceSourceBuiltin {
		t.Fatalf("expected builtin for gemini-2.5-flash, got (%+v, ok=%v)", p, ok)
	}

	// Normalization cases.
	cases := []struct {
		query  string
		wantIn float64
		wantOk bool
	}{
		{"anthropic/claude-sonnet-4-5", 3.1, true},
		{"  ANTHROPIC/Claude-Sonnet-4-5  ", 3.1, true},
		{"openrouter/anthropic/claude-sonnet-4.5", 3.1, true},
		{"github-copilot/claude-sonnet-4-5", 3.2, true},
		{"opencode/claude-opus-4-6", 9.9, true},
		{"claude-sonnet-4-5-20250929", 3.2, true},
		{"gpt-4o-2024-08-06", 2.6, true},
		{"claude-3-5-sonnet-latest", 3.3, true},
		{"deepseek-chat-v3-0324", 0.28, true},
		{"claude-sonnet-4.5", 3.2, true},
		{"claude-3.5-sonnet", 3.3, true},
		{"openai/gpt-4o:extended", 2.6, true},
		{"deepseek/deepseek-chat:free", 0.29, true},
		{"custom-unpriced-model", 0, false},
		{"   ", 0, false},
	}
	for _, tc := range cases {
		got, ok := r.Lookup(tc.query)
		if ok != tc.wantOk {
			t.Errorf("Lookup(%q): ok=%v, want %v (got=%+v)", tc.query, ok, tc.wantOk, got)
			continue
		}
		if ok && got.Input != tc.wantIn {
			t.Errorf("Lookup(%q): Input=%v, want %v (model=%q, source=%q)", tc.query, got.Input, tc.wantIn, got.Model, got.Source)
		}
	}

	// Dot -> hyphen and hyphen -> dot both work against builtin/catalog.
	dotCatalog := NewResolver([]core.ModelPrice{
		{Model: "claude-3.5-sonnet", Input: 7.7, Output: 27.7, Source: core.PriceSourceCatalog},
	}, nil)
	if got, ok := dotCatalog.Lookup("claude-3-5-sonnet"); !ok || got.Input != 7.7 {
		t.Fatalf("expected hyphen->dot swap to match catalog 7.7, got (%+v, ok=%v)", got, ok)
	}
}

func TestResolverAntigravityModels(t *testing.T) {
	catalog := []core.ModelPrice{
		{Model: "claude-opus-5-5", Input: 4.1, Output: 20.1, CacheRead: floatPtr(0.21), CacheWrite: floatPtr(5.1), Source: core.PriceSourceCatalog},
		{Model: "gemini-4-carbon", Input: 4.2, Output: 20.2, CacheRead: floatPtr(0.22), Source: core.PriceSourceCatalog},
		{Model: "gemini-4-neon", Input: 3.1, Output: 15.1, CacheRead: floatPtr(0.16), Source: core.PriceSourceCatalog},
		{Model: "gemini-4-hydrogen", Input: 1.6, Output: 7.6, CacheRead: floatPtr(0.08), Source: core.PriceSourceCatalog},
		{Model: "gemini-helium", Input: 1.7, Output: 7.7, CacheRead: floatPtr(0.09), Source: core.PriceSourceCatalog},
		{Model: "qwen-max", Input: 2.0, Output: 6.0, Source: core.PriceSourceCatalog},
		{Model: "qwen", Input: 0.5, Output: 1.5, Source: core.PriceSourceCatalog},
	}
	overrides := []core.ModelPrice{
		{Model: "antigravity/gemini-pro-orchestrator", Input: 9.99, Output: 19.99, Source: core.PriceSourceOverride},
	}

	models := []struct {
		query     string
		wantModel string
		wantCatIn float64
		wantBuilt float64
		wantOut   float64
		wantCR    float64
		wantCW    *float64
	}{
		{"antigravity/claude-opus-5-5-high", "claude-opus-5-5", 4.1, 4.00, 20.00, 0.20, floatPtr(5.00)},
		{"antigravity/claude-opus-5-5-medium", "claude-opus-5-5", 4.1, 4.00, 20.00, 0.20, floatPtr(5.00)},
		{"antigravity/gemini-4-carbon-high", "gemini-4-carbon", 4.2, 4.00, 20.00, 0.20, nil},
		{"antigravity/gemini-4-hydrogen-high", "gemini-4-hydrogen", 1.6, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-4-hydrogen-medium", "gemini-4-hydrogen", 1.6, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-4-hydrogen-tiered-high", "gemini-4-hydrogen", 1.6, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-4-hydrogen-tiered-xhigh", "gemini-4-hydrogen", 1.6, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-4-neon-high", "gemini-4-neon", 3.1, 3.00, 15.00, 0.15, nil},
		{"antigravity/gemini-4-neon-medium", "gemini-4-neon", 3.1, 3.00, 15.00, 0.15, nil},
		{"antigravity/gemini-flash-worker-agy", "gemini-4-hydrogen", 1.6, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-helium-high", "gemini-helium", 1.7, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-helium-medium", "gemini-helium", 1.7, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-helium-tiered-xhigh", "gemini-helium", 1.7, 1.50, 7.50, 0.075, nil},
		{"antigravity/gemini-pro-orchestrator", "gemini-4-carbon", 4.2, 4.00, 20.00, 0.20, nil},
		{"antigravity/gemini-pro-orchestrator-neon", "gemini-4-neon", 3.1, 3.00, 15.00, 0.15, nil},
	}

	catResolver := NewResolver(catalog, nil)
	builtinResolver := NewResolver(nil, nil)

	for _, tc := range models {
		got, ok := catResolver.Lookup(tc.query)
		if !ok {
			t.Errorf("catalog Lookup(%q): got ok=false, want %q", tc.query, tc.wantModel)
			continue
		}
		if got.Model != tc.wantModel || got.Input != tc.wantCatIn || got.Source != core.PriceSourceCatalog {
			t.Errorf("catalog Lookup(%q): got (%q, in=%v, source=%q), want (%q, in=%v, %q)",
				tc.query, got.Model, got.Input, got.Source, tc.wantModel, tc.wantCatIn, core.PriceSourceCatalog)
		}

		bgot, ok := builtinResolver.Lookup(tc.query)
		if !ok {
			t.Errorf("builtin Lookup(%q): got ok=false, want %q", tc.query, tc.wantModel)
			continue
		}
		if bgot.Model != tc.wantModel || bgot.Input != tc.wantBuilt || bgot.Output != tc.wantOut || bgot.Source != core.PriceSourceBuiltin {
			t.Errorf("builtin Lookup(%q): got (%q, %v/%v, source=%q), want (%q, %v/%v, %q)",
				tc.query, bgot.Model, bgot.Input, bgot.Output, bgot.Source, tc.wantModel, tc.wantBuilt, tc.wantOut, core.PriceSourceBuiltin)
		}
		if bgot.CacheRead == nil || *bgot.CacheRead != tc.wantCR {
			t.Errorf("builtin Lookup(%q): CacheRead=%v, want %v", tc.query, bgot.CacheRead, tc.wantCR)
		}
		if tc.wantCW != nil {
			if bgot.CacheWrite == nil || *bgot.CacheWrite != *tc.wantCW {
				t.Errorf("builtin Lookup(%q): CacheWrite=%v, want %v", tc.query, bgot.CacheWrite, *tc.wantCW)
			}
		} else if bgot.CacheWrite != nil {
			t.Errorf("builtin Lookup(%q): CacheWrite=%v, want nil", tc.query, *bgot.CacheWrite)
		}
	}

	// antigravity/unknown must stay unpriced in both resolvers.
	if got, ok := catResolver.Lookup("antigravity/unknown"); ok {
		t.Errorf("catalog Lookup(antigravity/unknown): got %+v, want unpriced", got)
	}
	if got, ok := builtinResolver.Lookup("antigravity/unknown"); ok {
		t.Errorf("builtin Lookup(antigravity/unknown): got %+v, want unpriced", got)
	}

	// Exact match beats effort suffix stripping.
	if got, ok := catResolver.Lookup("qwen-max"); !ok || got.Model != "qwen-max" || got.Input != 2.0 {
		t.Errorf("Lookup(qwen-max): got (%+v, ok=%v), want qwen-max @ 2.0", got, ok)
	}

	// Admin override on an alias takes precedence over the canonical alias target.
	overrideResolver := NewResolver(catalog, overrides)
	if got, ok := overrideResolver.Lookup("antigravity/gemini-pro-orchestrator"); !ok || got.Input != 9.99 || got.Source != core.PriceSourceOverride {
		t.Errorf("override Lookup(antigravity/gemini-pro-orchestrator): got (%+v, ok=%v), want override @ 9.99", got, ok)
	}

	// Compound date + effort suffix resolves.
	if got, ok := catResolver.Lookup("anthropic/claude-opus-5-5-20260922-high"); !ok || got.Model != "claude-opus-5-5" || got.Input != 4.1 {
		t.Errorf("Lookup(anthropic/claude-opus-5-5-20260922-high): got (%+v, ok=%v), want claude-opus-5-5 @ 4.1", got, ok)
	}
}

func TestResolverEstimate(t *testing.T) {
	r := NewResolver([]core.ModelPrice{
		{
			Model:      "test-model",
			Input:      2.0,
			Output:     10.0,
			CacheRead:  floatPtr(0.5),
			CacheWrite: floatPtr(2.5),
			Source:     core.PriceSourceCatalog,
		},
	}, nil)

	cost, ok := r.Estimate(core.DailyUsage{
		Model:      "provider/test-model-20250101",
		Input:      1_000_000,
		Output:     500_000,
		CacheRead:  2_000_000,
		CacheWrite: 1_000_000,
	})
	if !ok {
		t.Fatal("expected priced model to return ok=true")
	}
	want := 2.0 + 5.0 + 1.0 + 2.5
	if math.Abs(cost-want) > 1e-9 {
		t.Fatalf("Estimate: got %v, want %v", cost, want)
	}

	cost, ok = r.Estimate(core.DailyUsage{Model: "custom-unpriced-model", Input: 1000})
	if ok || cost != 0 {
		t.Fatalf("unknown model Estimate: got (%v, %v), want (0, false)", cost, ok)
	}
}

func TestServiceSyncSuccessAndReload(t *testing.T) {
	st := openTestStore(t)
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"anthropic": {
				"models": {
					"claude-sonnet-4-5": {"cost": {"input": 3.25, "output": 16.25, "cache_read": 0.32}}
				}
			}
		}`))
	}))
	defer srv.Close()

	svc, err := New(st, Config{CatalogURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !svc.Enabled() {
		t.Fatal("expected Enabled() == true")
	}

	n, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if n <= 0 {
		t.Fatalf("expected count > 0, got %d", n)
	}
	if svc.CatalogCount() != n {
		t.Fatalf("CatalogCount()=%d, want %d", svc.CatalogCount(), n)
	}
	if gotUA != "github.com/Dukko/ai-usage-tracker" {
		t.Errorf("unexpected User-Agent: %q", gotUA)
	}

	p, ok := svc.Resolver().Lookup("claude-sonnet-4-5")
	if !ok || p.Source != core.PriceSourceCatalog || p.Input != 3.25 {
		t.Fatalf("expected catalog price 3.25, got (%+v, ok=%v)", p, ok)
	}

	syncedAt, lastErr, err := st.GetPricingSyncStatus()
	if err != nil {
		t.Fatalf("GetPricingSyncStatus: %v", err)
	}
	if syncedAt == 0 || lastErr != "" {
		t.Fatalf("unexpected sync status: syncedAt=%d, lastErr=%q", syncedAt, lastErr)
	}

	// Admin override + Reload immediately overrides catalog price.
	if err := st.UpsertPriceOverride(core.ModelPrice{
		Model:  "claude-sonnet-4-5",
		Input:  1.11,
		Output: 2.22,
	}); err != nil {
		t.Fatalf("UpsertPriceOverride: %v", err)
	}
	if err := svc.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	p, ok = svc.Resolver().Lookup("claude-sonnet-4-5")
	if !ok || p.Source != core.PriceSourceOverride || p.Input != 1.11 {
		t.Fatalf("expected override price 1.11 after Reload, got (%+v, ok=%v)", p, ok)
	}
}

func TestServiceSyncFailurePreservesCache(t *testing.T) {
	st := openTestStore(t)
	var mode atomic.Int32 // 0=ok, 1=500, 2=empty
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			_, _ = w.Write([]byte(`{"openai":{"models":{"gpt-4o":{"cost":{"input":2.5,"output":10.0}}}}}`))
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		case 2:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	svc, err := New(st, Config{CatalogURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	prevSyncedAt, lastErr, err := st.GetPricingSyncStatus()
	if err != nil || prevSyncedAt == 0 || lastErr != "" {
		t.Fatalf("unexpected initial sync status: syncedAt=%d, lastErr=%q, err=%v", prevSyncedAt, lastErr, err)
	}

	for _, tc := range []struct {
		name string
		mode int32
	}{
		{"http500", 1},
		{"empty_catalog", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode.Store(tc.mode)
			if _, err := svc.Sync(context.Background()); err == nil {
				t.Fatalf("expected Sync error for %s", tc.name)
			}
			syncedAt, syncErr, err := st.GetPricingSyncStatus()
			if err != nil {
				t.Fatalf("GetPricingSyncStatus: %v", err)
			}
			if syncedAt != prevSyncedAt {
				t.Fatalf("syncedAt changed from %d to %d", prevSyncedAt, syncedAt)
			}
			if syncErr == "" {
				t.Fatalf("expected non-empty pricing_sync_error for %s", tc.name)
			}
			p, ok := svc.Resolver().Lookup("gpt-4o")
			if !ok || p.Source != core.PriceSourceCatalog || p.Input != 2.5 {
				t.Fatalf("cached catalog model lost after %s: (%+v, ok=%v)", tc.name, p, ok)
			}
		})
	}
}

func TestServiceDisabledMode(t *testing.T) {
	for _, val := range []string{"off", "OFF", "none", "None"} {
		t.Run(val, func(t *testing.T) {
			st := openTestStore(t)
			if err := st.UpsertPriceOverride(core.ModelPrice{
				Model:  "my-local-model",
				Input:  0,
				Output: 0,
			}); err != nil {
				t.Fatalf("UpsertPriceOverride: %v", err)
			}

			svc, err := New(st, Config{CatalogURL: val, RefreshInterval: time.Hour})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if svc.Enabled() {
				t.Fatalf("expected Enabled()==false for CatalogURL=%q", val)
			}
			if _, err := svc.Sync(context.Background()); err == nil {
				t.Fatal("expected Sync error when disabled")
			}

			// Builtin and override prices still resolve.
			if p, ok := svc.Resolver().Lookup("claude-sonnet-4-5"); !ok || p.Source != core.PriceSourceBuiltin {
				t.Fatalf("expected builtin price, got (%+v, ok=%v)", p, ok)
			}
			if p, ok := svc.Resolver().Lookup("my-local-model"); !ok || p.Source != core.PriceSourceOverride || p.Input != 0 {
				t.Fatalf("expected $0 override price, got (%+v, ok=%v)", p, ok)
			}
		})
	}
}
