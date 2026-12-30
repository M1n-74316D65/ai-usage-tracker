package pricing

import (
	"regexp"
	"strings"

	"github.com/Dukko/ai-usage-tracker/internal/core"
)

var (
	dateSuffixPatterns = []*regexp.Regexp{
		regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`),
		regexp.MustCompile(`-\d{8}$`),
		regexp.MustCompile(`-\d{4}$`),
		regexp.MustCompile(`-latest$`),
	}
	effortSuffixPattern  = regexp.MustCompile(`-(xhigh|high|medium|low|minimal|max|tiered|thinking)$`)
	dotVersionPattern    = regexp.MustCompile(`(\d)\.(\d)`)
	hyphenVersionPattern = regexp.MustCompile(`(\d)-(\d)`)
)

// modelAliases maps virtual orchestrator/worker model IDs to their canonical
// API model IDs so they resolve through overrides, catalog, and builtin prices.
var modelAliases = map[string]string{
	"gemini-flash-worker-agy":        "gemini-4-hydrogen",
	"gemini-pro-orchestrator":        "gemini-4-carbon",
	"gemini-pro-orchestrator-carbon": "gemini-4-carbon",
	"gemini-pro-orchestrator-neon":   "gemini-4-neon",
	"gemini-pro-orchestrator-g1-pro": "gemini-4-neon",
	"gemini-pro-orchestrator-argon":  "gemini-4-argon",
}

// Resolver is an immutable, concurrency-safe model price lookup table with
// precedence overrides > catalog > builtin.
type Resolver struct {
	overrides map[string]core.ModelPrice
	catalog   map[string]core.ModelPrice
	builtin   map[string]core.ModelPrice
}

// NewResolver constructs a Resolver from catalog and override price slices.
// Input slices are not mutated; keys are normalized to trimmed lowercase.
func NewResolver(catalog, overrides []core.ModelPrice) *Resolver {
	return &Resolver{
		overrides: indexPrices(overrides),
		catalog:   indexPrices(catalog),
		builtin:   BuiltinPrices(),
	}
}

func indexPrices(prices []core.ModelPrice) map[string]core.ModelPrice {
	out := make(map[string]core.ModelPrice, len(prices))
	for _, p := range prices {
		key := normalizeKey(p.Model)
		if key == "" {
			continue
		}
		cp := p
		if p.CacheRead != nil {
			cp.CacheRead = floatPtrCopy(*p.CacheRead)
		}
		if p.CacheWrite != nil {
			cp.CacheWrite = floatPtrCopy(*p.CacheWrite)
		}
		out[key] = cp
	}
	return out
}

func normalizeKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// Lookup finds the price for model, checking overrides, then catalog, then
// builtin prices. Explicit $0/$0 admin overrides are returned with ok == true.
func (r *Resolver) Lookup(model string) (core.ModelPrice, bool) {
	if r == nil {
		return core.ModelPrice{}, false
	}
	key := normalizeKey(model)
	if key == "" {
		return core.ModelPrice{}, false
	}
	candidates := candidateKeys(key)
	for _, table := range []map[string]core.ModelPrice{r.overrides, r.catalog, r.builtin} {
		for _, c := range candidates {
			if p, ok := table[c]; ok {
				return p, true
			}
		}
	}
	return core.ModelPrice{}, false
}

// Estimate computes the estimated USD cost for a DailyUsage record.
// Returns (0, false) if the model has no known price.
func (r *Resolver) Estimate(u core.DailyUsage) (float64, bool) {
	p, ok := r.Lookup(u.Model)
	if !ok {
		return 0, false
	}
	return p.CostUSD(u.Input, u.Output, u.CacheRead, u.CacheWrite), true
}

func candidateKeys(raw string) []string {
	var base []string
	seen := make(map[string]bool)
	add := func(dst *[]string, s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		*dst = append(*dst, s)
	}

	// 1. Raw key.
	add(&base, raw)

	// 2. Strip trailing :variant suffix when no '/' follows ':'.
	noVariant := raw
	if idx := strings.LastIndex(raw, ":"); idx >= 0 && !strings.Contains(raw[idx+1:], "/") {
		noVariant = raw[:idx]
		add(&base, noVariant)
	}

	// 3. Progressively strip leading provider/ segments.
	for _, seed := range []string{raw, noVariant} {
		s := seed
		for {
			idx := strings.IndexByte(s, '/')
			if idx < 0 {
				break
			}
			s = s[idx+1:]
			add(&base, s)
		}
	}

	out := make([]string, len(base))
	copy(out, base)

	// 4. Strip trailing date/version suffixes from steps 1-3.
	var stripped []string
	for _, c := range base {
		for _, re := range dateSuffixPatterns {
			if re.MatchString(c) {
				s := re.ReplaceAllString(c, "")
				add(&stripped, s)
			}
		}
	}
	out = append(out, stripped...)

	// 5. Iteratively strip trailing effort/tier suffixes (and any newly exposed
	// date/version suffixes) up to 4 passes, preserving intermediates.
	withEffort := make([]string, len(out))
	copy(withEffort, out)
	for _, c := range withEffort {
		cur := c
		for range 4 {
			next := effortSuffixPattern.ReplaceAllString(cur, "")
			if next == cur {
				for _, re := range dateSuffixPatterns {
					if re.MatchString(cur) {
						next = re.ReplaceAllString(cur, "")
						break
					}
				}
			}
			if next == cur || next == "" {
				break
			}
			add(&out, next)
			cur = next
		}
	}

	// 6. Expand virtual orchestrator/worker model aliases to canonical API model IDs.
	withAliases := make([]string, len(out))
	copy(withAliases, out)
	for _, c := range withAliases {
		if target, ok := modelAliases[c]; ok {
			add(&out, target)
		}
	}

	// 7. Try dot<->hyphen minor-version swaps on all candidates from steps 1-6.
	all := make([]string, len(out))
	copy(all, out)
	for _, c := range all {
		add(&out, replaceUntilStable(dotVersionPattern, c, "$1-$2"))
		add(&out, replaceUntilStable(hyphenVersionPattern, c, "$1.$2"))
	}

	return out
}

func replaceUntilStable(re *regexp.Regexp, s, repl string) string {
	for range 4 {
		next := re.ReplaceAllString(s, repl)
		if next == s {
			return s
		}
		s = next
	}
	return s
}
