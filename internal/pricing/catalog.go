package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

// DefaultCatalogURL is the default endpoint for syncing model pricing.
const DefaultCatalogURL = "https://models.dev/api.json"

const (
	defaultRefreshInterval = 24 * time.Hour
	defaultHTTPTimeout     = 30 * time.Second
	maxCatalogBytes        = 32 << 20
	maxModelKeyLen         = 300
	catalogUserAgent       = "github.com/Dukko/ai-usage-tracker"
)

// providerPriorityOrder places first-party labs ahead of resellers so bare
// model keys always prefer official lab pricing regardless of JSON map order.
var providerPriorityOrder = map[string]int{
	"anthropic":    0,
	"openai":       1,
	"google":       2,
	"deepseek":     3,
	"xai":          4,
	"mistral":      5,
	"cohere":       6,
	"groq":         7,
	"fireworks-ai": 8,
	"togetherai":   9,
	"openrouter":   10,
}

func providerPriority(id string) int {
	if p, ok := providerPriorityOrder[id]; ok {
		return p
	}
	return len(providerPriorityOrder)
}

// Config configures the pricing catalog sync Service.
type Config struct {
	CatalogURL      string
	HTTPClient      *http.Client
	RefreshInterval time.Duration
}

type modelsDevProvider struct {
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	Cost *modelsDevCost `json:"cost"`
}

type modelsDevCost struct {
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

func isValidRate(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// ParseModelsDevJSON decodes a models.dev api.json stream into normalized
// catalog ModelPrice entries (USD per 1,000,000 tokens).
func ParseModelsDevJSON(r io.Reader, now int64) ([]core.ModelPrice, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read catalog: %w", err)
	}
	if len(data) > maxCatalogBytes {
		return nil, fmt.Errorf("catalog exceeds %d bytes", maxCatalogBytes)
	}

	var raw map[string]modelsDevProvider
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode catalog JSON: %w", err)
	}

	providerIDs := make([]string, 0, len(raw))
	for id := range raw {
		providerIDs = append(providerIDs, id)
	}
	sort.Slice(providerIDs, func(i, j int) bool {
		li, lj := normalizeKey(providerIDs[i]), normalizeKey(providerIDs[j])
		pi, pj := providerPriority(li), providerPriority(lj)
		if pi != pj {
			return pi < pj
		}
		if li != lj {
			return li < lj
		}
		return providerIDs[i] < providerIDs[j]
	})

	type candidate struct {
		modelKey string
		price    core.ModelPrice
	}

	byKey := make(map[string]core.ModelPrice)
	add := func(key string, p core.ModelPrice) {
		if key == "" || len(key) > maxModelKeyLen {
			return
		}
		if _, exists := byKey[key]; exists {
			return
		}
		cp := p
		cp.Model = key
		if p.CacheRead != nil {
			cp.CacheRead = floatPtrCopy(*p.CacheRead)
		}
		if p.CacheWrite != nil {
			cp.CacheWrite = floatPtrCopy(*p.CacheWrite)
		}
		byKey[key] = cp
	}

	var slashModels []candidate
	for _, providerID := range providerIDs {
		providerKey := normalizeKey(providerID)
		if providerKey == "" {
			continue
		}
		models := raw[providerID].Models
		modelIDs := make([]string, 0, len(models))
		for id := range models {
			modelIDs = append(modelIDs, id)
		}
		sort.Slice(modelIDs, func(i, j int) bool {
			li, lj := normalizeKey(modelIDs[i]), normalizeKey(modelIDs[j])
			if li != lj {
				return li < lj
			}
			return modelIDs[i] < modelIDs[j]
		})

		for _, modelID := range modelIDs {
			m := models[modelID]
			if m.Cost == nil {
				continue
			}
			c := m.Cost
			if !isValidRate(c.Input) || !isValidRate(c.Output) {
				continue
			}
			if c.Input <= 0 && c.Output <= 0 {
				continue
			}
			if c.CacheRead != nil && !isValidRate(*c.CacheRead) {
				continue
			}
			if c.CacheWrite != nil && !isValidRate(*c.CacheWrite) {
				continue
			}

			modelKey := normalizeKey(modelID)
			if modelKey == "" {
				continue
			}

			p := core.ModelPrice{
				Input:     c.Input,
				Output:    c.Output,
				Source:    core.PriceSourceCatalog,
				UpdatedAt: now,
			}
			if c.CacheRead != nil {
				p.CacheRead = floatPtrCopy(*c.CacheRead)
			}
			if c.CacheWrite != nil {
				p.CacheWrite = floatPtrCopy(*c.CacheWrite)
			}

			add(providerKey+"/"+modelKey, p)
			add(modelKey, p)
			if strings.Contains(modelKey, "/") {
				slashModels = append(slashModels, candidate{modelKey: modelKey, price: p})
			}
		}
	}

	// Emit bare suffixes for nested model IDs (e.g. OpenRouter's vendor/model)
	// only after all exact model keys have had a chance to claim the bare key.
	for _, sm := range slashModels {
		if idx := strings.LastIndexByte(sm.modelKey, '/'); idx >= 0 && idx+1 < len(sm.modelKey) {
			add(sm.modelKey[idx+1:], sm.price)
		}
	}

	if len(byKey) == 0 {
		return nil, errors.New("catalog contains no priced models")
	}

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]core.ModelPrice, len(keys))
	for i, k := range keys {
		out[i] = byKey[k]
	}
	return out, nil
}

// Service manages loading, syncing, and hot-reloading model prices backed by Store.
type Service struct {
	st              *store.Store
	catalogURL      string
	enabled         bool
	client          *http.Client
	refreshInterval time.Duration

	syncMu       sync.Mutex
	mu           sync.RWMutex
	res          *Resolver
	catalogCount int
}

// New creates a Service and initializes its Resolver from prices currently in st.
func New(st *store.Store, cfg Config) (*Service, error) {
	if st == nil {
		return nil, errors.New("store must not be nil")
	}
	rawURL := strings.TrimSpace(cfg.CatalogURL)
	enabled := true
	switch {
	case rawURL == "":
		rawURL = DefaultCatalogURL
	case strings.EqualFold(rawURL, "off") || strings.EqualFold(rawURL, "none"):
		enabled = false
		rawURL = ""
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	interval := cfg.RefreshInterval
	if interval <= 0 {
		interval = defaultRefreshInterval
	}

	s := &Service{
		st:              st,
		catalogURL:      rawURL,
		enabled:         enabled,
		client:          client,
		refreshInterval: interval,
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Enabled reports whether remote catalog syncing is enabled.
func (s *Service) Enabled() bool {
	return s.enabled
}

// Reload rebuilds the in-memory Resolver from SQLite catalog and override rows.
func (s *Service) Reload() error {
	catalog, err := s.st.ListModelPrices(core.PriceSourceCatalog)
	if err != nil {
		return fmt.Errorf("list catalog prices: %w", err)
	}
	overrides, err := s.st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		return fmt.Errorf("list price overrides: %w", err)
	}
	res := NewResolver(catalog, overrides)

	s.mu.Lock()
	s.res = res
	s.catalogCount = len(catalog)
	s.mu.Unlock()
	return nil
}

// Resolver returns the current immutable Resolver snapshot.
func (s *Service) Resolver() *Resolver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.res
}

// CatalogCount returns the number of catalog price rows loaded in the Resolver.
func (s *Service) CatalogCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.catalogCount
}

func (s *Service) recordSyncError(syncErr error) {
	prevSyncedAt, _, _ := s.st.GetPricingSyncStatus()
	_ = s.st.SetPricingSyncStatus(prevSyncedAt, syncErr.Error())
}

// Sync fetches the remote pricing catalog, replaces stored catalog rows atomically,
// updates sync status, and reloads the in-memory Resolver.
// On failure, existing catalog rows and the previous pricing_synced_at timestamp are preserved.
func (s *Service) Sync(ctx context.Context) (int, error) {
	if !s.enabled {
		return 0, errors.New("pricing catalog sync is disabled")
	}

	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.catalogURL, nil)
	if err != nil {
		s.recordSyncError(err)
		return 0, fmt.Errorf("build catalog request: %w", err)
	}
	req.Header.Set("User-Agent", catalogUserAgent)

	resp, err := s.client.Do(req)
	if err != nil {
		s.recordSyncError(err)
		return 0, fmt.Errorf("fetch catalog: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("catalog fetch returned HTTP %d", resp.StatusCode)
		s.recordSyncError(err)
		return 0, err
	}

	now := time.Now().Unix()
	prices, err := ParseModelsDevJSON(resp.Body, now)
	if err != nil {
		s.recordSyncError(err)
		return 0, err
	}

	if err := s.st.ReplaceCatalogPrices(prices); err != nil {
		s.recordSyncError(err)
		return 0, fmt.Errorf("replace catalog prices: %w", err)
	}
	if err := s.st.SetPricingSyncStatus(now, ""); err != nil {
		return len(prices), fmt.Errorf("update pricing sync status: %w", err)
	}
	if err := s.Reload(); err != nil {
		return len(prices), err
	}
	return len(prices), nil
}

// Run performs an initial catalog sync if the cache is missing or stale, then
// refreshes periodically until ctx is cancelled.
func (s *Service) Run(ctx context.Context) {
	if !s.enabled {
		return
	}
	syncedAt, _, err := s.st.GetPricingSyncStatus()
	if err != nil {
		log.Printf("pricing: failed to read sync status: %v", err)
	} else if syncedAt == 0 || time.Since(time.Unix(syncedAt, 0)) >= s.refreshInterval {
		if _, err := s.Sync(ctx); err != nil && ctx.Err() == nil {
			log.Printf("pricing: initial catalog sync failed: %v", err)
		}
	}

	ticker := time.NewTicker(s.refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.Sync(ctx); err != nil && ctx.Err() == nil {
				log.Printf("pricing: catalog sync failed: %v", err)
			}
		}
	}
}
