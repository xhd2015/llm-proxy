package openai

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
	"github.com/xhd2015/llm-proxy/pkgs/modelcatalog"
	"github.com/xhd2015/llm-proxy/quota"
)

// openCodeAccount is the opaque per-account value an OpenCode Go pool carries.
type openCodeAccount struct {
	Name      string
	TokenFile string
}

var (
	quotaPoolMu sync.Mutex
	quotaPools  = map[string]*quota.Pool{}
)

// quotaPoolFor returns the independent pool for one quota-backed provider. A
// provider with no quota never reaches this function.
func quotaPoolFor(provider modelcatalog.Provider) (*quota.Pool, error) {
	if provider.Quota == nil {
		return nil, fmt.Errorf("provider %q has no quota source", provider.Name)
	}
	key := quotaPoolKey(provider)
	accounts := quotaPoolAccounts(provider)
	settings := quotaPoolSettings(provider)
	quotaPoolMu.Lock()
	defer quotaPoolMu.Unlock()
	if pool := quotaPools[key]; pool != nil {
		pool.Configure(accounts, settings)
		return pool, nil
	}
	source := agentquota.NewOpenCodeGoSource(openCodeUsageBaseURL(provider.BaseURL))
	pool, err := quota.NewPool(accounts, quota.Options{
		Source:   source,
		Policy:   quota.NewOpenCodeGoPolicy(),
		Settings: settings,
	})
	if err != nil {
		return nil, err
	}
	quotaPools[key] = pool
	return pool, nil
}

// openCodeUsageBaseURL turns the inference base (.../go/openai/v1) into the
// usage root (.../go) that opencodego.Fetch appends /v1/usage to.
func openCodeUsageBaseURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	base = strings.TrimSuffix(base, "/openai/v1")
	base = strings.TrimSuffix(base, "/openai")
	base = strings.TrimSuffix(base, "/v1")
	return base
}

func quotaPoolKey(provider modelcatalog.Provider) string {
	source := ""
	if provider.Quota != nil {
		source = provider.Quota.Source
	}
	return provider.Name + "\x00" + provider.BaseURL + "\x00" + source
}

func quotaPoolAccounts(provider modelcatalog.Provider) []quota.AccountConfig {
	accounts := make([]quota.AccountConfig, 0, len(provider.Credentials))
	for _, credential := range provider.Credentials {
		tokenFile := strings.TrimSpace(credential.TokenFile)
		if tokenFile == "" {
			continue
		}
		name := strings.TrimSpace(credential.Name)
		if name == "" {
			name = tokenFile
		}
		maxInFlight := 0
		if credential.MaxInFlight != nil {
			maxInFlight = *credential.MaxInFlight
		}
		accounts = append(accounts, quota.AccountConfig{
			Name:        name,
			Key:         tokenFile,
			Disabled:    credential.Enabled != nil && !*credential.Enabled,
			MaxInFlight: maxInFlight,
			Selected:    credential.Selected,
			Value:       openCodeAccount{Name: name, TokenFile: tokenFile},
		})
	}
	return accounts
}

func quotaPoolSettings(provider modelcatalog.Provider) quota.Settings {
	settings := quota.Settings{LoadBalance: len(provider.Credentials) > 1}
	if provider.LoadBalance != nil {
		settings.LoadBalance = *provider.LoadBalance
	}
	if index := provider.SelectedCredentialIndex(); index >= 0 && index < len(provider.Credentials) {
		credential := provider.Credentials[index]
		settings.Selected = strings.TrimSpace(credential.Name)
		if settings.Selected == "" {
			settings.Selected = strings.TrimSpace(credential.TokenFile)
		}
	}
	if provider.RefreshInterval != "" {
		if interval, err := time.ParseDuration(provider.RefreshInterval); err == nil {
			settings.RefreshEvery = interval
		}
	}
	if provider.Quota != nil {
		if interval, err := time.ParseDuration(provider.Quota.SessionTTL); err == nil {
			settings.SessionTTL = interval
		}
		if interval, err := time.ParseDuration(provider.Quota.LiveWindow); err == nil {
			settings.LiveWindow = interval
		}
	}
	return settings
}

func quotaSessionHeader(provider modelcatalog.Provider) string {
	if header := strings.TrimSpace(provider.SessionHeader); header != "" {
		return header
	}
	if provider.Quota != nil && provider.Quota.Source == "opencode-go" {
		return "x-opencode-session"
	}
	return ""
}

func quotaRuntimeFor(provider modelcatalog.Provider, pool *quota.Pool) *quotaRuntime {
	return &quotaRuntime{
		pool:          pool,
		sessionHeader: quotaSessionHeader(provider),
		tokenOf: func(account *quota.Account) (string, error) {
			data, ok := account.Value.(openCodeAccount)
			if !ok {
				return "", fmt.Errorf("account %q has no OpenCode token file", account.Name)
			}
			token, err := readHTTPProxyTokenFile(data.TokenFile)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(token) == "" {
				return "", fmt.Errorf("OpenCode token file %s is empty", data.TokenFile)
			}
			return strings.TrimSpace(token), nil
		},
	}
}

// reconcileQuotaPools applies the current config to every quota-backed pool and
// closes pools whose provider disappeared.
func reconcileQuotaPools(config proxyConfig) {
	keep := map[string]bool{}
	for _, provider := range config.Providers {
		if provider.Quota == nil {
			continue
		}
		key := quotaPoolKey(provider)
		keep[key] = true
		quotaPoolMu.Lock()
		pool := quotaPools[key]
		quotaPoolMu.Unlock()
		if pool != nil {
			pool.Configure(quotaPoolAccounts(provider), quotaPoolSettings(provider))
		}
	}
	quotaPoolMu.Lock()
	defer quotaPoolMu.Unlock()
	for key, pool := range quotaPools {
		if keep[key] {
			continue
		}
		pool.Close()
		delete(quotaPools, key)
	}
}

// quotaPoolsFor returns the live pools a view should show.
func quotaPoolsFor(config proxyConfig) []*quota.Pool {
	var pools []*quota.Pool
	seen := map[*quota.Pool]bool{}
	for _, provider := range config.Providers {
		if provider.Quota == nil {
			continue
		}
		quotaPoolMu.Lock()
		pool := quotaPools[quotaPoolKey(provider)]
		quotaPoolMu.Unlock()
		if pool == nil {
			// Dynamic model listing can add this provider's first route after
			// startup, so the pool may not exist yet. Build it on demand for views.
			built, err := quotaPoolFor(provider)
			if err != nil {
				continue
			}
			pool = built
		}
		if pool != nil && !seen[pool] {
			seen[pool] = true
			pools = append(pools, pool)
		}
	}
	return pools
}

// resolveQuotaTokenFile expands ~ so account values are comparable with the
// usage list, which stores expanded paths.
func resolveQuotaTokenFile(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return filepath.Clean(path)
}
