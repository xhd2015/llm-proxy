package commandcode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	agentcc "github.com/xhd2015/agent-pro/agent/commandcode"
	agentquota "github.com/xhd2015/agent-pro/agent/quota"
	"github.com/xhd2015/llm-proxy/quota"
)

// AccountConfig is one credential the pool may route to.
type AccountConfig struct {
	Name string
	Home string
	// Disabled parks the account without removing it.
	Disabled bool
	// MaxInFlight caps concurrent requests; 0 means unlimited.
	MaxInFlight int
	// Selected marks the credential the config's own selected flag names.
	Selected bool
}

// PoolSettings are the provider-level knobs the config file controls.
type PoolSettings struct {
	LoadBalance  bool
	Selected     string
	RefreshEvery time.Duration
}

// WindowUsage is one rate-limit window as the usage endpoint reports it.
type WindowUsage struct {
	Used     float64
	Cap      float64
	ResetAt  time.Time
	Exceeded bool
}

// Remaining is the unused fraction of the window.
func (w WindowUsage) Remaining() float64 {
	if w.Cap <= 0 {
		return 1
	}
	remaining := 1 - w.Used/w.Cap
	if remaining < 0 {
		return 0
	}
	return remaining
}

// CreditSnapshot is the Command Code view kept for the stats API and tests.
type CreditSnapshot struct {
	FiveHour     WindowUsage
	Weekly       WindowUsage
	Credits      float64
	CreditsKnown bool
	Exceeded     bool
	Reason       string
}

// UsageFetcher reads an account's quota. Tests replace it.
type UsageFetcher func(ctx context.Context, home string) (*CreditSnapshot, error)

// FetchCredits is the production fetcher. It reuses agent-pro's quota source so
// the proxy and every other consumer read the same payload.
func FetchCredits(baseURL string) UsageFetcher {
	source := agentquota.NewCommandCodeSource(baseURL)
	return func(ctx context.Context, home string) (*CreditSnapshot, error) {
		snapshot, err := source.Fetch(ctx, agentquota.AccountRef{Home: home})
		if err != nil {
			return nil, err
		}
		return creditSnapshotFrom(snapshot), nil
	}
}

func creditSnapshotFrom(snapshot agentquota.Snapshot) *CreditSnapshot {
	out := &CreditSnapshot{Exceeded: snapshot.Exhausted, Reason: snapshot.Reason}
	if window, ok := snapshot.Window("5h"); ok {
		out.FiveHour = windowUsageFrom(window)
	}
	if window, ok := snapshot.Window("weekly"); ok {
		out.Weekly = windowUsageFrom(window)
	}
	if snapshot.Balance != nil {
		out.Credits = snapshot.Balance.Remaining
		out.CreditsKnown = true
	}
	return out
}

func windowUsageFrom(window agentquota.Window) WindowUsage {
	return WindowUsage{Used: window.Used, Cap: window.Cap, ResetAt: window.ResetAt, Exceeded: window.Exceeded}
}

func quotaSnapshotFrom(credit *CreditSnapshot) agentquota.Snapshot {
	if credit == nil {
		return agentquota.Snapshot{}
	}
	snapshot := agentquota.Snapshot{
		Windows: []agentquota.Window{
			{Label: "5h", Used: credit.FiveHour.Used, Cap: credit.FiveHour.Cap, ResetAt: credit.FiveHour.ResetAt, Exceeded: credit.FiveHour.Exceeded},
			{Label: "weekly", Used: credit.Weekly.Used, Cap: credit.Weekly.Cap, ResetAt: credit.Weekly.ResetAt, Exceeded: credit.Weekly.Exceeded},
		},
		Exhausted: credit.Exceeded,
		Reason:    credit.Reason,
	}
	for i := range snapshot.Windows {
		snapshot.Windows[i].Percent = agentquota.PercentOf(snapshot.Windows[i].Used, snapshot.Windows[i].Cap)
	}
	if credit.CreditsKnown {
		snapshot.Balance = &agentquota.Balance{Remaining: credit.Credits, Total: credit.Credits}
	}
	return snapshot
}

// PoolOptions configures an AccountPool.
type PoolOptions struct {
	BaseURL        string
	Version        string
	VersionSource  *VersionSource
	HTTP           *http.Client
	RefreshEvery   time.Duration
	Now            func() time.Time
	Fetch          UsageFetcher
	DisableRefresh bool
	SessionWindow  int
	SessionTTL     time.Duration
	Settings       PoolSettings
	WaitForSlot    time.Duration
	LiveSessionFor time.Duration
}

// AccountStat is one row of the pool's public view.
type AccountStat struct {
	Name        string      `json:"name"`
	Home        string      `json:"home,omitempty"`
	Available   bool        `json:"available"`
	Reason      string      `json:"reason,omitempty"`
	InFlight    int         `json:"inFlight"`
	Enabled     bool        `json:"enabled"`
	MaxInFlight int         `json:"maxInFlight"`
	Selected    bool        `json:"selected"`
	Sessions    int         `json:"sessions"`
	FiveHour    WindowUsage `json:"fiveHour"`
	Weekly      WindowUsage `json:"weekly"`
	Credits     *float64    `json:"credits"`
	RefreshedAt time.Time   `json:"refreshedAt,omitempty"`
	LastError   string      `json:"lastError,omitempty"`
}

// account is the handler-facing wrapper around one pool account.
type account struct {
	name   string
	client *Client
}

// Client returns the upstream client bound to the account.
func (a *account) Client() *Client { return a.client }

// AccountPool is Command Code's compatibility wrapper around the generic pool.
// The provider-specific parts are the client per account, the session registry
// and the credit-shaped stats view; selection, parking and refusal semantics
// live in quota.CommandCodePolicy.
type AccountPool struct {
	pool          *quota.Pool
	registry      *Registry
	versionSource *VersionSource

	mu      sync.Mutex
	clients map[string]*Client
	options PoolOptions
}

// NewAccountPool builds the pool and, unless disabled, starts the refresher.
func NewAccountPool(configs []AccountConfig, opts PoolOptions) (*AccountPool, error) {
	if len(configs) == 0 {
		return nil, fmt.Errorf("no commandcode accounts configured")
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultBaseURL
	}
	if opts.VersionSource == nil {
		opts.VersionSource = NewVersionSource(opts.Version)
	}
	if opts.Version == "" {
		opts.Version = DefaultVersion
	}
	if opts.Fetch == nil {
		opts.Fetch = FetchCredits(opts.BaseURL)
	}
	if opts.SessionTTL <= 0 {
		opts.SessionTTL = 60 * time.Minute
	}
	if opts.LiveSessionFor <= 0 {
		opts.LiveSessionFor = 10 * time.Minute
	}
	if opts.Settings.RefreshEvery <= 0 {
		opts.Settings.RefreshEvery = opts.RefreshEvery
	}
	registry := NewRegistry(RegistryOptions{Window: opts.SessionWindow, TTL: opts.SessionTTL})
	wrapper := &AccountPool{registry: registry, versionSource: opts.VersionSource, clients: map[string]*Client{}, options: opts}
	accounts := make([]quota.AccountConfig, 0, len(configs))
	for _, config := range configs {
		name := config.Name
		if name == "" {
			name = config.Home
		}
		client := &Client{BaseURL: opts.BaseURL, Home: config.Home, Version: opts.Version, VersionSource: opts.VersionSource, HTTP: opts.HTTP}
		wrapper.clients[name] = client
		accounts = append(accounts, quota.AccountConfig{
			Name:        name,
			Key:         config.Home,
			Disabled:    config.Disabled,
			MaxInFlight: config.MaxInFlight,
			Selected:    config.Selected,
			Value:       client,
		})
	}
	pool, err := quota.NewPool(accounts, quota.Options{
		Source: &fetcherSource{fetch: opts.Fetch},
		Policy: quota.NewCommandCodePolicy(),
		Settings: quota.Settings{
			LoadBalance:  opts.Settings.LoadBalance,
			Selected:     opts.Settings.Selected,
			RefreshEvery: opts.Settings.RefreshEvery,
			SessionTTL:   opts.SessionTTL,
			LiveWindow:   opts.LiveSessionFor,
		},
		Now:            opts.Now,
		DisableRefresh: opts.DisableRefresh,
		WaitForSlot:    opts.WaitForSlot,
	})
	if err != nil {
		return nil, err
	}
	wrapper.pool = pool
	return wrapper, nil
}

type fetcherSource struct{ fetch UsageFetcher }

func (s *fetcherSource) ID() string { return "commandcode" }

func (s *fetcherSource) Fetch(ctx context.Context, account agentquota.AccountRef) (agentquota.Snapshot, error) {
	snapshot, err := s.fetch(ctx, account.Home)
	if err != nil {
		var apiErr *agentcc.APIError
		if errors.As(err, &apiErr) && apiErr.Unauthorized() {
			return agentquota.Snapshot{}, agentquota.Auth(err)
		}
		return agentquota.Snapshot{}, err
	}
	return quotaSnapshotFrom(snapshot), nil
}

// Registry returns the session registry shared by every route of this provider.
func (p *AccountPool) Registry() *Registry { return p.registry }

// Configure reconciles the pool with the provider's current credentials.
func (p *AccountPool) Configure(configs []AccountConfig, settings PoolSettings) {
	accounts := make([]quota.AccountConfig, 0, len(configs))
	p.mu.Lock()
	for _, config := range configs {
		name := config.Name
		if name == "" {
			name = config.Home
		}
		client := p.clients[name]
		if client == nil || client.Home != config.Home {
			client = &Client{BaseURL: p.options.BaseURL, Home: config.Home, Version: p.options.Version, VersionSource: p.versionSource, HTTP: p.options.HTTP}
			p.clients[name] = client
		}
		accounts = append(accounts, quota.AccountConfig{
			Name: name, Key: config.Home, Disabled: config.Disabled,
			MaxInFlight: config.MaxInFlight, Selected: config.Selected, Value: client,
		})
	}
	p.mu.Unlock()
	p.pool.Configure(accounts, quota.Settings{
		LoadBalance:  settings.LoadBalance,
		Selected:     settings.Selected,
		RefreshEvery: settings.RefreshEvery,
		SessionTTL:   p.options.SessionTTL,
		LiveWindow:   p.options.LiveSessionFor,
	})
}

// Refresh polls every account.
func (p *AccountPool) Refresh(ctx context.Context) { p.pool.Refresh(ctx) }

// RefreshAccount polls one account.
func (p *AccountPool) RefreshAccount(ctx context.Context, name string) {
	p.pool.RefreshAccount(ctx, name)
}

// Select returns the account to serve one request.
func (p *AccountPool) Select(preferred string, exclude map[string]bool) *account {
	entry := p.pool.Select(preferred, exclude)
	if entry == nil {
		return nil
	}
	client, _ := entry.Value.(*Client)
	return &account{name: entry.Name, client: client}
}

// SelectName returns the account name that would serve a request.
func (p *AccountPool) SelectName(preferred string, exclude map[string]bool) (string, bool) {
	return p.pool.RouteName(preferred, exclude)
}

// Acquire reserves one in-flight slot on the named account.
func (p *AccountPool) Acquire(name string) bool { return p.pool.Acquire(name) }

// AcquireSlot picks an account and reserves a slot.
func (p *AccountPool) AcquireSlot(ctx context.Context, preferred string, exclude map[string]bool) *account {
	entry := p.pool.AcquireSlot(ctx, preferred, exclude)
	if entry == nil {
		return nil
	}
	client, _ := entry.Value.(*Client)
	return &account{name: entry.Name, client: client}
}

// Release returns an in-flight slot.
func (p *AccountPool) Release(name string) { p.pool.Release(name) }

// Cooldown takes an account out of rotation for a while.
func (p *AccountPool) Cooldown(name, reason string, d time.Duration) {
	p.pool.Cooldown(name, reason, d)
}

// OutOfQuota reports whether every routable account is parked.
func (p *AccountPool) OutOfQuota() bool { return p.pool.OutOfQuota() }

// LoadBalance reports whether the pool routes across accounts.
func (p *AccountPool) LoadBalance() bool { return p.pool.LoadBalance() }

// Len reports the number of accounts.
func (p *AccountPool) Len() int { return p.pool.Len() }

// Names lists the configured accounts in order.
func (p *AccountPool) Names() []string { return p.pool.Names() }

// RouteName reports which account would serve a request.
func (p *AccountPool) RouteName(preferred string, exclude map[string]bool) (string, bool) {
	return p.pool.RouteName(preferred, exclude)
}

// HasCandidate reports whether any account could take a request.
func (p *AccountPool) HasCandidate(preferred string, exclude map[string]bool) bool {
	return p.pool.HasCandidate(preferred, exclude)
}

// ClassifyRefusal classifies one upstream answer against the account snapshot.
func (p *AccountPool) ClassifyRefusal(name string, status int, body []byte) quota.Refusal {
	return p.pool.ClassifyRefusal(name, status, body)
}

// BlockRefusal reacts to a classified refusal.
func (p *AccountPool) BlockRefusal(name string, refusal quota.Refusal) bool {
	return p.pool.BlockRefusal(name, refusal)
}

// BlockQuota is the legacy test-facing wrapper for a parsed QuotaRefusal. The
// credit threshold stays here, in the Command Code adapter, so the generic pool
// never reads a credit shape.
func (p *AccountPool) BlockQuota(name string, refusal QuotaRefusal) bool {
	snapshot, ok := p.pool.AccountSnapshot(name)
	low := ok && snapshot.Balance != nil && snapshot.Balance.Remaining <= 1.0
	return p.pool.BlockRefusal(name, quota.Refusal{
		Kind:    quota.RefusalAllowance,
		Message: "insufficient credits",
		Park:    low,
	})
}

// Snapshot copies the current state for the stats endpoint.
func (p *AccountPool) Snapshot() []AccountStat {
	stats := p.pool.Snapshot()
	liveFor := p.options.LiveSessionFor
	if liveFor <= 0 {
		liveFor = 10 * time.Minute
	}
	counts := map[string]int{}
	for _, session := range p.registry.Snapshot(liveFor) {
		if session.Account != "" {
			counts[session.Account]++
		}
	}
	out := make([]AccountStat, 0, len(stats))
	for _, stat := range stats {
		view := AccountStat{
			Name:        stat.Name,
			Home:        stat.Key,
			Available:   stat.Available,
			Reason:      stat.Reason,
			InFlight:    stat.InFlight,
			Enabled:     stat.Enabled,
			MaxInFlight: stat.MaxInFlight,
			Selected:    stat.Selected,
			Sessions:    counts[stat.Name],
			RefreshedAt: stat.RefreshedAt,
			LastError:   stat.LastError,
		}
		for _, window := range stat.Windows {
			switch window.Label {
			case "5h":
				view.FiveHour = windowUsageFrom(window)
			case "weekly":
				view.Weekly = windowUsageFrom(window)
			}
		}
		if stat.Balance != nil {
			credits := stat.Balance.Remaining
			view.Credits = &credits
		}
		out = append(out, view)
	}
	return out
}

// quotaBlocked reports whether the named account is parked for quota.
func (p *AccountPool) quotaBlocked(name string) bool {
	return p.pool.AccountParked(name)
}

// Version returns the client version that will be sent upstream.
func (p *AccountPool) Version(ctx context.Context) string {
	if p.versionSource != nil {
		return p.versionSource.Version(ctx)
	}
	return p.options.Version
}

// InvalidateVersion drops the cached CLI detection after an upgrade_required.
func (p *AccountPool) InvalidateVersion() {
	if p.versionSource != nil {
		p.versionSource.Invalidate()
	}
}

// Close stops the refresher.
func (p *AccountPool) Close() { p.pool.Close() }
