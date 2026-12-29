// Package poller periodically fetches usage for every account.
package poller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/providers"
	"github.com/Dukko/ai-usage-tracker/internal/secrets"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

type Poller struct {
	st          *store.Store
	box         *secrets.Box
	locksMu     sync.Mutex
	locks       map[int64]*sync.Mutex // serializes polls per account so token refreshes never race
	sweeping    atomic.Bool
	getProvider func(string) (providers.Provider, bool) // defaults to providers.Get; overridden in tests
	interval    atomic.Int64
	changed     chan struct{}
}

func New(st *store.Store, box *secrets.Box, interval time.Duration) *Poller {
	p := &Poller{
		st:          st,
		box:         box,
		locks:       map[int64]*sync.Mutex{},
		getProvider: providers.Get,
		changed:     make(chan struct{}, 1),
	}
	p.interval.Store(int64(interval))
	return p
}

func (p *Poller) lockFor(id int64) *sync.Mutex {
	p.locksMu.Lock()
	defer p.locksMu.Unlock()
	if p.locks == nil {
		p.locks = map[int64]*sync.Mutex{}
	}
	mu := p.locks[id]
	if mu == nil {
		mu = &sync.Mutex{}
		p.locks[id] = mu
	}
	return mu
}

func (p *Poller) provider(id string) (providers.Provider, bool) {
	if p.getProvider != nil {
		return p.getProvider(id)
	}
	return providers.Get(id)
}

// Interval is the time between automatic checks.
func (p *Poller) Interval() time.Duration { return time.Duration(p.interval.Load()) }

// SetInterval changes the time between checks; the next check is rescheduled from now.
func (p *Poller) SetInterval(d time.Duration) {
	if d < time.Minute {
		d = time.Minute
	}
	p.interval.Store(int64(d))
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *Poller) Run(ctx context.Context) {
	p.PollAll(ctx)
	t := time.NewTimer(p.Interval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.changed:
			t.Reset(p.Interval())
		case <-t.C:
			p.PollAll(ctx)
			t.Reset(p.Interval())
		}
	}
}

// TriggerPollAll starts a background PollAll sweep if none is already running.
// It returns false when a sweep is already in progress.
func (p *Poller) TriggerPollAll(ctx context.Context) bool {
	if !p.sweeping.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer p.sweeping.Store(false)
		p.PollAll(ctx)
	}()
	return true
}

func (p *Poller) PollAll(ctx context.Context) {
	accounts, err := p.st.ListAccounts()
	if err != nil {
		slog.Error("list accounts", "err", err)
		return
	}
	for _, a := range accounts {
		if ctx.Err() != nil {
			return
		}
		if prov, ok := p.provider(a.Provider); ok && (prov.Kind() == providers.KindPush || prov.Kind() == providers.KindSnapshot) {
			continue // fed by /api/ingest or a provider push endpoint, nothing to poll
		}
		if err := p.Poll(ctx, a.ID); err != nil {
			slog.Warn("poll failed", "account", a.Name, "provider", a.Provider, "err", err)
		}
	}
}

// Poll fetches one account now and records the outcome on the account.
func (p *Poller) Poll(ctx context.Context, id int64) error {
	lock := p.lockFor(id)
	lock.Lock()
	defer lock.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	a, err := p.st.GetAccount(id)
	if err != nil {
		return err
	}
	if prov, ok := p.provider(a.Provider); ok && (prov.Kind() == providers.KindPush || prov.Kind() == providers.KindSnapshot) {
		return nil
	}
	err = p.poll(ctx, a)
	if err != nil {
		_ = p.st.RecordError(a.ID, err.Error())
	}
	return err
}

func (p *Poller) poll(ctx context.Context, a store.Account) error {
	prov, ok := p.provider(a.Provider)
	if !ok {
		return fmt.Errorf("unknown provider %q", a.Provider)
	}
	plain, err := p.box.Open(a.Secret)
	if err != nil {
		return err
	}
	var creds core.Credentials
	if err := json.Unmarshal(plain, &creds); err != nil {
		return fmt.Errorf("decode credentials: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, fetchErr := prov.Fetch(ctx, &creds)

	// Persist refreshed tokens even if the fetch itself failed afterwards,
	// otherwise a rotated refresh token would be lost.
	if updated, err := json.Marshal(creds); err == nil && !bytes.Equal(updated, plain) {
		if sealed, err := p.box.Seal(updated); err == nil {
			if err := p.st.UpdateSecret(a.ID, sealed); err != nil {
				slog.Error("save refreshed credentials", "account", a.Name, "err", err)
			}
		}
	}
	if fetchErr != nil {
		return fetchErr
	}
	return p.st.SaveResult(a.ID, res)
}
