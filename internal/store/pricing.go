package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
)

const (
	pricingSyncedAtKey  = "pricing_synced_at"
	pricingSyncErrorKey = "pricing_sync_error"
	maxModelKeyLen      = 300
)

const upsertModelPriceSQL = `INSERT INTO model_prices(model, source, input, output, cache_read, cache_write, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(model, source) DO UPDATE SET
		input = excluded.input,
		output = excluded.output,
		cache_read = excluded.cache_read,
		cache_write = excluded.cache_write,
		updated_at = excluded.updated_at`

func normalizeModelKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

func validateRate(name string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return fmt.Errorf("invalid %s rate: %v", name, v)
	}
	return nil
}

func normalizeAndValidatePrice(p core.ModelPrice, source string, now int64) (core.ModelPrice, error) {
	model := normalizeModelKey(p.Model)
	if model == "" {
		return core.ModelPrice{}, errors.New("model name must not be empty")
	}
	if len(model) > maxModelKeyLen {
		return core.ModelPrice{}, fmt.Errorf("model name exceeds %d bytes", maxModelKeyLen)
	}
	if err := validateRate("input", p.Input); err != nil {
		return core.ModelPrice{}, err
	}
	if err := validateRate("output", p.Output); err != nil {
		return core.ModelPrice{}, err
	}
	if p.CacheRead != nil {
		if err := validateRate("cache_read", *p.CacheRead); err != nil {
			return core.ModelPrice{}, err
		}
	}
	if p.CacheWrite != nil {
		if err := validateRate("cache_write", *p.CacheWrite); err != nil {
			return core.ModelPrice{}, err
		}
	}
	updatedAt := p.UpdatedAt
	if updatedAt == 0 {
		updatedAt = now
	}
	return core.ModelPrice{
		Model:      model,
		Input:      p.Input,
		Output:     p.Output,
		CacheRead:  p.CacheRead,
		CacheWrite: p.CacheWrite,
		Source:     source,
		UpdatedAt:  updatedAt,
	}, nil
}

// ReplaceCatalogPrices atomically replaces all catalog price entries while
// leaving override rows untouched. Empty slices are rejected so existing
// catalog data is never wiped accidentally.
func (s *Store) ReplaceCatalogPrices(prices []core.ModelPrice) error {
	if len(prices) == 0 {
		return errors.New("catalog prices must not be empty")
	}
	now := time.Now().Unix()
	normalized := make([]core.ModelPrice, len(prices))
	for i, p := range prices {
		v, err := normalizeAndValidatePrice(p, core.PriceSourceCatalog, now)
		if err != nil {
			return fmt.Errorf("catalog price %d (%q): %w", i, p.Model, err)
		}
		normalized[i] = v
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM model_prices WHERE source = ?`, core.PriceSourceCatalog); err != nil {
		return err
	}
	stmt, err := tx.Prepare(upsertModelPriceSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, p := range normalized {
		if _, err := stmt.Exec(p.Model, p.Source, p.Input, p.Output, ptrValue(p.CacheRead), ptrValue(p.CacheWrite), p.UpdatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertPriceOverride validates and stores a user price override.
func (s *Store) UpsertPriceOverride(p core.ModelPrice) error {
	v, err := normalizeAndValidatePrice(p, core.PriceSourceOverride, time.Now().Unix())
	if err != nil {
		return err
	}
	_, err = s.db.Exec(upsertModelPriceSQL,
		v.Model, v.Source, v.Input, v.Output, ptrValue(v.CacheRead), ptrValue(v.CacheWrite), v.UpdatedAt)
	return err
}

// DeletePriceOverride removes the override for model, returning ErrNotFound if absent.
func (s *Store) DeletePriceOverride(model string) error {
	res, err := s.db.Exec(`DELETE FROM model_prices WHERE model = ? AND source = ?`,
		normalizeModelKey(model), core.PriceSourceOverride)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListModelPrices returns stored model prices, filtered by source when non-empty.
// NULL cache_read/cache_write values scan as nil pointers, distinct from &0.0.
func (s *Store) ListModelPrices(source string) ([]core.ModelPrice, error) {
	var rows *sql.Rows
	var err error
	if source != "" {
		rows, err = s.db.Query(`SELECT model, source, input, output, cache_read, cache_write, updated_at
			FROM model_prices WHERE source = ? ORDER BY model COLLATE NOCASE, source`, source)
	} else {
		rows, err = s.db.Query(`SELECT model, source, input, output, cache_read, cache_write, updated_at
			FROM model_prices ORDER BY model COLLATE NOCASE, source`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.ModelPrice
	for rows.Next() {
		var p core.ModelPrice
		var cr, cw sql.NullFloat64
		if err := rows.Scan(&p.Model, &p.Source, &p.Input, &p.Output, &cr, &cw, &p.UpdatedAt); err != nil {
			return nil, err
		}
		if cr.Valid {
			v := cr.Float64
			p.CacheRead = &v
		}
		if cw.Valid {
			v := cw.Float64
			p.CacheWrite = &v
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPricingSyncStatus reads the last pricing catalog sync timestamp (unix seconds)
// and last sync error message from the settings table.
func (s *Store) GetPricingSyncStatus() (syncedAt int64, lastError string, err error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings WHERE key IN (?, ?)`, pricingSyncedAtKey, pricingSyncErrorKey)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return 0, "", err
		}
		switch k {
		case pricingSyncedAtKey:
			if v != "" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					return 0, "", fmt.Errorf("parse %s: %w", pricingSyncedAtKey, err)
				}
				syncedAt = n
			}
		case pricingSyncErrorKey:
			lastError = v
		}
	}
	return syncedAt, lastError, rows.Err()
}

// SetPricingSyncStatus persists the pricing catalog sync timestamp and error message.
func (s *Store) SetPricingSyncStatus(syncedAt int64, lastError string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, kv := range [][2]string{
		{pricingSyncedAtKey, strconv.FormatInt(syncedAt, 10)},
		{pricingSyncErrorKey, lastError},
	} {
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
