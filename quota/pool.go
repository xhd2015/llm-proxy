package quota

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
)

// AccountConfig is one credential a pool may route to. Value is opaque account
// data owned by the provider adapter (a client, a token file descriptor, ...).
type AccountConfig struct {
	Name        string
	Key         string
	Disabled    bool
	MaxInFlight int
	Selected    bool
	Value       any
}

// Settings are the per-pool knobs. SessionTTL is how long a conversation stays
// bound to one account; LiveWindow is how recently a conversation must have been
// seen to count as live. They are deliberately separate.
type Settings struct {
	LoadBalance  bool
	Selected     string
	RefreshEvery time.Duration
	SessionTTL   time.Duration
	LiveWindow   time.Duration
}

// Options configures a pool. The source only reads; the policy only decides.
type Options struct {
	Source         agentquota.Source
	Policy         Policy
	Settings       Settings
	Now            func() time.Time
	DisableRefresh bool
	WaitForSlot    time.Duration
}

const (
	defaultRefreshEvery = time.Minute
	defaultWaitForSlot  = 2 * time.Second
	defaultSessionTTL   = 60 * time.Minute
	defaultLiveWindow   = 10 * time.Minute
	parkTTL             = 15 * time.Minute
	failoverCooldown    = time.Minute
	slotPollInterval    = 50 * time.Millisecond
)

type binding struct {
	Account  string
	LastSeen time.Time
}

// Account is the public view of one routed account.
type Account struct {
	Name     string
	Key      string
	Value    any
	inFlight int
}

// InFlight reports the current in-flight count.
func (a *Account) InFlight() int { return a.inFlight }

type account struct {
	name         string
	key          string
	value        any
	enabled      bool
	maxInFlight  int
	selected     bool
	available    bool
	reason       string
	snapshot     agentquota.Snapshot
	parkedAt     agentquota.Snapshot
	refreshedAt  time.Time
	lastError    string
	cooldownTill time.Time
	parkedTill   time.Time
	inFlight     int
	refreshing   bool
}

func (a *account) parkedAtNow(now time.Time) bool { return now.Before(a.parkedTill) }

func (a *account) usable(now time.Time) bool {
	if !a.enabled || !a.available || a.parkedAtNow(now) {
		return false
	}
	return !now.Before(a.cooldownTill)
}

func (a *account) hasCapacity() bool { return a.maxInFlight <= 0 || a.inFlight < a.maxInFlight }

// AccountStat is one row of the pool's view.
type AccountStat struct {
	Name        string
	Key         string
	Available   bool
	Reason      string
	Enabled     bool
	MaxInFlight int
	Selected    bool
	InFlight    int
	Sessions    int
	Windows     []agentquota.Window
	Balance     *agentquota.Balance
	RefreshedAt time.Time
	LastError   string
}

// Pool owns one provider's accounts, quotas, in-flight counts and session
// bindings. It never sees another provider's pool.
type Pool struct {
	mu       sync.Mutex
	accounts []*account
	byName   map[string]*account

	source agentquota.Source
	policy Policy
	now    func() time.Time

	settings    Settings
	every       time.Duration
	waitForSlot time.Duration

	bindings map[string]binding

	refreshDisabled bool
	stop            chan struct{}
	wg              sync.WaitGroup
	closeOnce       sync.Once
}

// NewPool builds one provider's pool and starts its refresher unless disabled.
func NewPool(configs []AccountConfig, opts Options) (*Pool, error) {
	if len(configs) == 0 {
		return nil, fmt.Errorf("no accounts configured")
	}
	if opts.Source == nil {
		return nil, fmt.Errorf("quota source is required")
	}
	if opts.Policy == nil {
		return nil, fmt.Errorf("quota policy is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.WaitForSlot <= 0 {
		opts.WaitForSlot = defaultWaitForSlot
	}
	if opts.Settings.RefreshEvery <= 0 {
		opts.Settings.RefreshEvery = defaultRefreshEvery
	}
	if opts.Settings.SessionTTL <= 0 {
		opts.Settings.SessionTTL = defaultSessionTTL
	}
	if opts.Settings.LiveWindow <= 0 {
		opts.Settings.LiveWindow = defaultLiveWindow
	}
	if !opts.Settings.LoadBalance && opts.Settings.Selected == "" {
		opts.Settings.LoadBalance = true
	}
	pool := &Pool{
		byName:          map[string]*account{},
		source:          opts.Source,
		policy:          opts.Policy,
		now:             opts.Now,
		settings:        opts.Settings,
		every:           opts.Settings.RefreshEvery,
		waitForSlot:     opts.WaitForSlot,
		bindings:        map[string]binding{},
		refreshDisabled: opts.DisableRefresh,
		stop:            make(chan struct{}),
	}
	for _, config := range configs {
		name := config.Name
		if name == "" {
			name = config.Key
		}
		if _, exists := pool.byName[name]; exists {
			return nil, fmt.Errorf("duplicate account %q", name)
		}
		entry := &account{
			name:        name,
			key:         config.Key,
			value:       config.Value,
			enabled:     !config.Disabled,
			maxInFlight: config.MaxInFlight,
			selected:    config.Selected,
			available:   true,
			reason:      "quota not refreshed yet",
		}
		pool.accounts = append(pool.accounts, entry)
		pool.byName[name] = entry
	}
	if !opts.DisableRefresh {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		pool.Refresh(ctx)
		cancel()
		pool.wg.Add(1)
		go pool.loop()
	}
	return pool, nil
}

func (p *Pool) loop() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		every := p.every
		p.mu.Unlock()
		wait := every
		if every > 10*time.Millisecond {
			wait += time.Duration(rand.Int63n(int64(every / 10)))
		}
		timer := time.NewTimer(wait)
		select {
		case <-p.stop:
			timer.Stop()
			return
		case <-timer.C:
			p.Refresh(context.Background())
		}
	}
}

// Refresh polls every account once. A failure keeps the previous availability;
// an auth failure marks the account unavailable until a later success.
func (p *Pool) Refresh(ctx context.Context) {
	type target struct {
		name string
		key  string
	}
	p.mu.Lock()
	targets := make([]target, 0, len(p.accounts))
	for _, entry := range p.accounts {
		targets = append(targets, target{name: entry.name, key: entry.key})
	}
	source := p.source
	p.mu.Unlock()

	type result struct {
		name     string
		snapshot agentquota.Snapshot
		err      error
	}
	results := make(chan result, len(targets))
	var wg sync.WaitGroup
	for _, entry := range targets {
		wg.Add(1)
		go func(name, key string) {
			defer wg.Done()
			fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			snapshot, err := source.Fetch(fetchCtx, agentquota.AccountRef{Name: name, Home: key, TokenFile: key})
			results <- result{name: name, snapshot: snapshot, err: err}
		}(entry.name, entry.key)
	}
	wg.Wait()
	close(results)

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for outcome := range results {
		p.applyLocked(outcome.name, outcome.snapshot, outcome.err, now)
	}
}

// RefreshAccount polls one account. Concurrent refusals for the same account
// share one fetch.
func (p *Pool) RefreshAccount(ctx context.Context, name string) {
	p.mu.Lock()
	entry := p.byName[name]
	if entry == nil || entry.refreshing {
		p.mu.Unlock()
		return
	}
	entry.refreshing = true
	key := entry.key
	source := p.source
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if current := p.byName[name]; current != nil {
			current.refreshing = false
		}
		p.mu.Unlock()
	}()

	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	snapshot, err := source.Fetch(fetchCtx, agentquota.AccountRef{Name: name, Home: key, TokenFile: key})

	p.mu.Lock()
	defer p.mu.Unlock()
	p.applyLocked(name, snapshot, err, p.now())
}

func (p *Pool) applyLocked(name string, snapshot agentquota.Snapshot, err error, now time.Time) {
	entry := p.byName[name]
	if entry == nil {
		return
	}
	entry.refreshedAt = now
	if err != nil {
		if !entry.parkedAtNow(now) {
			entry.lastError = err.Error()
		}
		if agentquota.IsAuthError(err) {
			entry.available = false
			entry.reason = "credential rejected"
		}
		return
	}
	entry.snapshot = snapshot
	if entry.parkedAtNow(now) {
		if p.policy.ShouldUnpark(entry.parkedAt, snapshot) {
			entry.parkedTill = time.Time{}
			entry.parkedAt = agentquota.Snapshot{}
		} else {
			// Keep the parking evidence: a successful poll is not a refill.
			entry.available = false
			if entry.reason == "" {
				entry.reason = "allowance reached"
			}
			return
		}
	}
	exhausted, reason := p.policy.Exhausted(snapshot)
	if exhausted {
		entry.available = false
		entry.reason = reason
	} else {
		entry.available = true
		entry.reason = snapshot.Reason
	}
	if !entry.parkedAtNow(now) {
		entry.lastError = ""
	}
}

// Configure reconciles the pool with its provider's current credentials.
func (p *Pool) Configure(configs []AccountConfig, settings Settings) {
	p.mu.Lock()
	if settings.RefreshEvery > 0 {
		p.every = settings.RefreshEvery
	}
	if settings.SessionTTL <= 0 {
		settings.SessionTTL = p.settings.SessionTTL
	}
	if settings.LiveWindow <= 0 {
		settings.LiveWindow = p.settings.LiveWindow
	}
	if !settings.LoadBalance && settings.Selected == "" {
		settings.LoadBalance = true
	}
	settings.RefreshEvery = p.every
	p.settings = settings

	seen := make(map[string]bool, len(configs))
	var added []string
	for _, config := range configs {
		name := config.Name
		if name == "" {
			name = config.Key
		}
		seen[name] = true
		entry := p.byName[name]
		if entry != nil && entry.key != config.Key {
			p.removeLocked(entry)
			entry = nil
		}
		if entry == nil {
			entry = &account{name: name, key: config.Key, value: config.Value, available: true, reason: "quota not refreshed yet"}
			p.accounts = append(p.accounts, entry)
			p.byName[name] = entry
			added = append(added, name)
		}
		entry.value = config.Value
		entry.enabled = !config.Disabled
		entry.maxInFlight = config.MaxInFlight
		entry.selected = config.Selected
	}
	for _, entry := range append([]*account(nil), p.accounts...) {
		if !seen[entry.name] {
			p.removeLocked(entry)
		}
	}
	p.mu.Unlock()

	if len(added) > 0 && !p.refreshDisabled {
		go p.Refresh(context.Background())
	}
}

func (p *Pool) removeLocked(entry *account) {
	delete(p.byName, entry.name)
	for i, candidate := range p.accounts {
		if candidate == entry {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			break
		}
	}
	for session, bound := range p.bindings {
		if bound.Account == entry.name {
			delete(p.bindings, session)
		}
	}
}

// Select returns the account to serve one request.
func (p *Pool) Select(preferred string, exclude map[string]bool) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.selectLocked(preferred, exclude)
	if entry == nil {
		return nil
	}
	return &Account{Name: entry.name, Key: entry.key, Value: entry.value, inFlight: entry.inFlight}
}

func (p *Pool) selectLocked(preferred string, exclude map[string]bool) *account {
	now := p.now()
	if !p.settings.LoadBalance {
		entry := p.byName[p.settings.Selected]
		if entry == nil || exclude[entry.name] || !entry.usable(now) || !entry.hasCapacity() {
			return nil
		}
		return entry
	}
	if preferred != "" {
		if entry := p.byName[preferred]; entry != nil && !exclude[entry.name] && entry.usable(now) && entry.hasCapacity() {
			return entry
		}
	}
	var best *account
	bestIndex := -1
	for index, entry := range p.accounts {
		if exclude[entry.name] || !entry.usable(now) || !entry.hasCapacity() {
			continue
		}
		candidate := Candidate{Name: entry.name, Snapshot: entry.snapshot, InFlight: entry.inFlight, Order: index}
		if best == nil {
			best = entry
			bestIndex = index
			continue
		}
		bestCandidate := Candidate{Name: best.name, Snapshot: best.snapshot, InFlight: best.inFlight, Order: bestIndex}
		if p.policy.Compare(candidate, bestCandidate) < 0 {
			best = entry
			bestIndex = index
		}
	}
	return best
}

// Acquire reserves one in-flight slot on the named account.
func (p *Pool) Acquire(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.byName[name]
	if entry == nil || !entry.hasCapacity() {
		return false
	}
	entry.inFlight++
	return true
}

// AcquireSlot picks an account and reserves a slot, waiting up to the pool's
// WaitForSlot for a busy pool to drain.
func (p *Pool) AcquireSlot(ctx context.Context, preferred string, exclude map[string]bool) *Account {
	deadline := p.now().Add(p.waitForSlot)
	for {
		p.mu.Lock()
		entry := p.selectLocked(preferred, exclude)
		if entry != nil {
			entry.inFlight++
			p.mu.Unlock()
			return &Account{Name: entry.name, Key: entry.key, Value: entry.value, inFlight: entry.inFlight}
		}
		p.mu.Unlock()
		if !p.now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(slotPollInterval):
		}
	}
}

// Release returns an in-flight slot.
func (p *Pool) Release(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.byName[name]; entry != nil && entry.inFlight > 0 {
		entry.inFlight--
	}
}

// Cooldown takes an account out of rotation for a while.
func (p *Pool) Cooldown(name, reason string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.byName[name]
	if entry == nil {
		return
	}
	entry.cooldownTill = p.now().Add(d)
	if reason != "" {
		entry.reason = reason
	}
}

// ClassifyRefusal lets the pool's policy classify one upstream answer against
// the account's current snapshot.
func (p *Pool) ClassifyRefusal(name string, status int, body []byte) Refusal {
	p.mu.Lock()
	entry := p.byName[name]
	if entry == nil {
		p.mu.Unlock()
		return Refusal{Kind: RefusalRequest, Message: "unknown account"}
	}
	snapshot := entry.snapshot
	policy := p.policy
	p.mu.Unlock()
	return policy.ClassifyRefusal(status, body, snapshot)
}

// BlockRefusal reacts to one classified refusal. Park parks the account;
// otherwise the account only cools down. This is the whole rule: no balance
// shape is read here.
func (p *Pool) BlockRefusal(name string, refusal Refusal) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.byName[name]
	if entry == nil {
		return false
	}
	now := p.now()
	if refusal.Detail != "" {
		entry.lastError = refusal.Detail
	} else if refusal.Message != "" {
		entry.lastError = refusal.Message
	}
	switch refusal.Kind {
	case RefusalAuth:
		entry.available = false
		entry.reason = messageOr(refusal.Message, "credential rejected")
		return false
	case RefusalRequest:
		return false
	case RefusalAllowance:
		if refusal.Park {
			entry.parkedTill = now.Add(parkTTL)
			entry.parkedAt = entry.snapshot
			entry.reason = messageOr(refusal.Message, "allowance reached")
			return true
		}
	}
	entry.cooldownTill = now.Add(failoverCooldown)
	entry.reason = messageOr(refusal.Message, "upstream refused")
	return false
}

// OutOfQuota reports whether every routable account is parked.
func (p *Pool) OutOfQuota() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	routable := p.routableLocked()
	if len(routable) == 0 {
		return false
	}
	now := p.now()
	for _, entry := range routable {
		if !entry.enabled || !entry.parkedAtNow(now) {
			return false
		}
	}
	return true
}

func (p *Pool) routableLocked() []*account {
	if !p.settings.LoadBalance {
		entry := p.byName[p.settings.Selected]
		if entry == nil {
			return nil
		}
		return []*account{entry}
	}
	out := make([]*account, 0, len(p.accounts))
	for _, entry := range p.accounts {
		if entry.enabled {
			out = append(out, entry)
		}
	}
	return out
}

// Bind records that a conversation is served by an account.
func (p *Pool) Bind(sessionID, accountName string) {
	if sessionID == "" || accountName == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bindings[sessionID] = binding{Account: accountName, LastSeen: p.now()}
}

// Preferred returns the account a conversation is bound to, while the binding
// is still within SessionTTL.
func (p *Pool) Preferred(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	bound, ok := p.bindings[sessionID]
	if !ok {
		return ""
	}
	if p.now().Sub(bound.LastSeen) > p.settings.SessionTTL {
		delete(p.bindings, sessionID)
		return ""
	}
	return bound.Account
}

func (p *Pool) liveCountsLocked(now time.Time) map[string]int {
	counts := map[string]int{}
	for session, bound := range p.bindings {
		if now.Sub(bound.LastSeen) > p.settings.LiveWindow {
			delete(p.bindings, session)
			continue
		}
		counts[bound.Account]++
	}
	return counts
}

// Snapshot copies the current state for the stats endpoints.
func (p *Pool) Snapshot() []AccountStat {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	counts := p.liveCountsLocked(now)
	stats := make([]AccountStat, 0, len(p.accounts))
	for _, entry := range p.accounts {
		reason := entry.reason
		if entry.parkedAtNow(now) && reason == "" {
			reason = "allowance reached"
		}
		var balance *agentquota.Balance
		if entry.snapshot.Balance != nil {
			value := *entry.snapshot.Balance
			balance = &value
		}
		stats = append(stats, AccountStat{
			Name:        entry.name,
			Key:         entry.key,
			Available:   entry.usable(now),
			Reason:      reason,
			Enabled:     entry.enabled,
			MaxInFlight: entry.maxInFlight,
			Selected:    entry.selected,
			InFlight:    entry.inFlight,
			Sessions:    counts[entry.name],
			Windows:     append([]agentquota.Window(nil), entry.snapshot.Windows...),
			Balance:     balance,
			RefreshedAt: entry.refreshedAt,
			LastError:   entry.lastError,
		})
	}
	return stats
}

// AccountSnapshot returns one account's current quota.
func (p *Pool) AccountSnapshot(name string) (agentquota.Snapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.byName[name]
	if entry == nil {
		return agentquota.Snapshot{}, false
	}
	return entry.snapshot, true
}

// AccountParked reports whether one account is parked for quota right now.
func (p *Pool) AccountParked(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.byName[name]
	if entry == nil {
		return false
	}
	return entry.parkedAtNow(p.now())
}

// LoadBalance reports whether the pool routes across accounts.
func (p *Pool) LoadBalance() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings.LoadBalance
}

// Len reports the number of accounts.
func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.accounts)
}

// Names lists the configured accounts in order.
func (p *Pool) Names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.accounts))
	for _, entry := range p.accounts {
		names = append(names, entry.name)
	}
	return names
}

// RouteName reports which account would serve a request.
func (p *Pool) RouteName(preferred string, exclude map[string]bool) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.selectLocked(preferred, exclude)
	if entry == nil {
		return "", false
	}
	return entry.name, true
}

// HasCandidate reports whether any account could take a request.
func (p *Pool) HasCandidate(preferred string, exclude map[string]bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.selectLocked(preferred, exclude) != nil
}

// SessionTTL returns the pool's stickiness window.
func (p *Pool) SessionTTL() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings.SessionTTL
}

// LiveWindow returns the pool's live-count window.
func (p *Pool) LiveWindow() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings.LiveWindow
}

// Close stops the refresher.
func (p *Pool) Close() {
	p.closeOnce.Do(func() {
		close(p.stop)
		p.wg.Wait()
	})
}
