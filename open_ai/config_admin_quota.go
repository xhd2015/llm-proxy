package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/xhd2015/llm-proxy/commandcode"
)

// quotaConfigView is the read-only aggregate of independent provider pools.
type quotaConfigView struct {
	ConfigPath string              `json:"configPath"`
	Writable   bool                `json:"writable"`
	Providers  []quotaProviderView `json:"providers"`
}

type quotaProviderView struct {
	Name            string             `json:"name"`
	Kind            string             `json:"kind"`
	Quota           string             `json:"quota"`
	LoadBalance     bool               `json:"loadBalance"`
	RefreshInterval string             `json:"refreshInterval,omitempty"`
	SessionTTL      string             `json:"sessionTtl,omitempty"`
	LiveWindow      string             `json:"liveWindow,omitempty"`
	Next            *quotaNextView     `json:"next,omitempty"`
	Accounts        []quotaAccountView `json:"accounts"`
}

type quotaNextView struct {
	Account string `json:"account"`
	Window  string `json:"window"`
	Percent int    `json:"percent"`
}

type quotaAccountView struct {
	Name        string    `json:"name"`
	Key         string    `json:"key,omitempty"`
	Home        string    `json:"home,omitempty"`
	Enabled     bool      `json:"enabled"`
	MaxInFlight int       `json:"maxInFlight"`
	Selected    bool      `json:"selected"`
	Available   bool      `json:"available"`
	Reason      string    `json:"reason,omitempty"`
	InFlight    int       `json:"inFlight"`
	Sessions    int       `json:"sessions"`
	Windows     []windowV `json:"windows,omitempty"`
	Credits     *float64  `json:"credits"`
	RefreshedAt string    `json:"refreshedAt,omitempty"`
	LastError   string    `json:"lastError,omitempty"`
}

type quotaSettingsRequest struct {
	LoadBalance     *bool   `json:"loadBalance"`
	RefreshInterval *string `json:"refreshInterval"`
	Accounts        []struct {
		Name        string `json:"name"`
		Enabled     *bool  `json:"enabled"`
		MaxInFlight *int   `json:"maxInFlight"`
	} `json:"accounts"`
}

// serveQuotas answers the aggregate list and one provider.
func (h *configHandler) serveQuotas(w http.ResponseWriter, r *http.Request, providerName string) bool {
	switch r.Method {
	case http.MethodGet:
		if !adminLocal(w, r) {
			return true
		}
		view := h.quotaView(providerName)
		if providerName != "" && len(view.Providers) == 0 {
			writeAdminError(w, http.StatusNotFound, fmt.Sprintf("config has no quota provider %q", providerName))
			return true
		}
		writeAdminJSON(w, http.StatusOK, view)
		return true
	case http.MethodPut:
		if providerName == "" {
			writeAdminError(w, http.StatusBadRequest, "provider is required in the path")
			return true
		}
		if !adminGuarded(w, r) || !adminLocal(w, r) {
			return true
		}
		var request quotaSettingsRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, adminMaxBody))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return true
		}
		report, err := h.SetQuotaSettings(providerName, request)
		if err != nil {
			writeAdminResult(w, nil, err)
			return true
		}
		writeAdminJSON(w, http.StatusOK, map[string]any{"ok": true, "configPath": h.configPath, "reload": report})
		return true
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return true
	}
}

func (h *configHandler) quotaView(only string) quotaConfigView {
	config := h.configSnapshot()
	view := quotaConfigView{ConfigPath: h.configPath, Writable: strings.TrimSpace(h.configPath) != ""}
	for _, provider := range config.Providers {
		source := providerQuotaSource(provider)
		if source == "" {
			continue
		}
		if only != "" && provider.Name != only {
			continue
		}
		entry := quotaProviderView{
			Name:            provider.Name,
			Kind:            provider.Kind,
			Quota:           source,
			LoadBalance:     quotaProviderSettings(provider).LoadBalance,
			RefreshInterval: provider.RefreshInterval,
		}
		if provider.Quota != nil {
			entry.SessionTTL = provider.Quota.SessionTTL
			entry.LiveWindow = provider.Quota.LiveWindow
		}
		if provider.Kind == "commandcode" {
			commandCodePoolMu.Lock()
			pool := commandCodePools[commandCodePoolKey(provider)]
			commandCodePoolMu.Unlock()
			if pool != nil {
				for _, stat := range pool.Snapshot() {
					entry.Accounts = append(entry.Accounts, quotaAccountView{
						Name: stat.Name, Home: stat.Home, Key: stat.Home,
						Enabled: stat.Enabled, MaxInFlight: stat.MaxInFlight, Selected: stat.Selected,
						Available: stat.Available, Reason: stat.Reason, InFlight: stat.InFlight, Sessions: stat.Sessions,
						Windows: commandCodeWindows(stat), Credits: stat.Credits,
						RefreshedAt: formatAdminTime(stat.RefreshedAt), LastError: stat.LastError,
					})
				}
				if name, ok := pool.RouteName("", nil); ok {
					entry.Next = nextViewForAccounts(entry.Accounts, name, "weekly")
				}
			}
		} else {
			quotaPoolMu.Lock()
			pool := quotaPools[quotaPoolKey(provider)]
			quotaPoolMu.Unlock()
			if pool != nil {
				for _, stat := range pool.Snapshot() {
					entry.Accounts = append(entry.Accounts, quotaAccountView{
						Name: stat.Name, Key: stat.Key, Enabled: stat.Enabled, MaxInFlight: stat.MaxInFlight,
						Selected: stat.Selected, Available: stat.Available, Reason: stat.Reason,
						InFlight: stat.InFlight, Sessions: stat.Sessions, Windows: quotaWindows(stat.Windows),
						Credits: balanceCredits(stat.Balance), RefreshedAt: formatAdminTime(stat.RefreshedAt), LastError: stat.LastError,
					})
				}
				if name, ok := pool.RouteName("", nil); ok {
					entry.Next = nextViewForAccounts(entry.Accounts, name, "monthly")
				}
			}
		}
		view.Providers = append(view.Providers, entry)
	}
	return view
}

func quotaProviderSettings(provider configProvider) commandcode.PoolSettings {
	settings := commandcode.PoolSettings{LoadBalance: len(provider.Credentials) > 1}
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
	return settings
}

func nextViewForAccounts(accounts []quotaAccountView, name, label string) *quotaNextView {
	for _, account := range accounts {
		if account.Name != name {
			continue
		}
		next := &quotaNextView{Account: name, Window: label}
		for _, window := range account.Windows {
			if window.Label != label {
				continue
			}
			if window.Cap > 0 {
				next.Percent = int(window.Used / window.Cap * 100)
			}
			return next
		}
		return next
	}
	return nil
}

// SetQuotaSettings patches one provider's block, validates it, writes and
// reloads. It never touches another pool.
func (h *configHandler) SetQuotaSettings(providerName string, request quotaSettingsRequest) (ReloadReport, error) {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		return ReloadReport{}, adminError(http.StatusBadRequest, "provider is required")
	}
	if strings.TrimSpace(h.configPath) == "" {
		return ReloadReport{}, adminError(http.StatusConflict, "llm-proxy has no config file; settings need --config")
	}
	h.applyMu.Lock()
	defer h.applyMu.Unlock()
	store, err := newConfigWebStore(h.configPath)
	if err != nil {
		return ReloadReport{}, adminError(http.StatusInternalServerError, "open config: %v", err)
	}
	text, revision, err := store.read()
	if err != nil {
		return ReloadReport{}, adminError(http.StatusInternalServerError, "read config: %v", err)
	}
	config, err := decodeProxyConfig([]byte(text))
	if err != nil {
		return ReloadReport{}, adminError(http.StatusBadRequest, "%v", err)
	}
	found := false
	for i := range config.Providers {
		if config.Providers[i].Name != providerName {
			continue
		}
		if providerQuotaSource(config.Providers[i]) == "" {
			return ReloadReport{}, adminError(http.StatusNotFound, "config has no quota provider %q", providerName)
		}
		found = true
		if err := applyQuotaProviderSettings(&config.Providers[i], request); err != nil {
			return ReloadReport{}, adminError(http.StatusBadRequest, "%v", err)
		}
	}
	if !found {
		return ReloadReport{}, adminError(http.StatusNotFound, "config has no provider %q", providerName)
	}
	encoded, err := encodeProxyConfig(config)
	if err != nil {
		return ReloadReport{}, adminError(http.StatusInternalServerError, "%v", err)
	}
	next, seeded, diagnostics := inspectProxyConfigBytes(encoded)
	if err := diagnosticErrors(diagnostics); err != nil {
		return ReloadReport{}, adminError(http.StatusBadRequest, "settings: %v", err)
	}
	current := h.configSnapshot()
	if next.Listen != current.Listen {
		return ReloadReport{}, adminError(http.StatusConflict, "settings would change listen from %q to %q", current.Listen, next.Listen)
	}
	if _, err := h.buildRouteTable(seeded); err != nil {
		return ReloadReport{}, adminError(http.StatusInternalServerError, "settings: %v", err)
	}
	if _, _, err := configSaveText(store, string(encoded), revision); err != nil {
		return ReloadReport{}, adminError(http.StatusConflict, "write config: %v", err)
	}
	models, err := h.reloadFrom(next, seeded)
	if err != nil {
		return ReloadReport{}, adminError(http.StatusInternalServerError, "apply settings: %v", err)
	}
	h.wakeModelListingLoop()
	return ReloadReport{Listen: next.Listen, Endpoint: h.endpoint, Models: models, Providers: len(next.Providers)}, nil
}

func applyQuotaProviderSettings(provider *configProvider, request quotaSettingsRequest) error {
	if request.LoadBalance != nil {
		value := *request.LoadBalance
		provider.LoadBalance = &value
	}
	if request.RefreshInterval != nil {
		value := strings.TrimSpace(*request.RefreshInterval)
		if interval, err := time.ParseDuration(value); err != nil || interval <= 0 {
			return fmt.Errorf("refreshInterval must be a positive duration")
		}
		provider.RefreshInterval = value
	}
	for _, account := range request.Accounts {
		name := strings.TrimSpace(account.Name)
		index := -1
		for i := range provider.Credentials {
			if strings.TrimSpace(provider.Credentials[i].Name) == name {
				index = i
				break
			}
		}
		if index < 0 {
			return fmt.Errorf("provider %q has no credential %q", provider.Name, name)
		}
		if account.MaxInFlight != nil && (*account.MaxInFlight < 0 || *account.MaxInFlight > maxAccountInFlight) {
			return fmt.Errorf("maxInFlight must be between 0 and %s", strconv.Itoa(maxAccountInFlight))
		}
		if account.Enabled != nil {
			value := *account.Enabled
			provider.Credentials[index].Enabled = &value
		}
		if account.MaxInFlight != nil {
			value := *account.MaxInFlight
			provider.Credentials[index].MaxInFlight = &value
		}
	}
	return nil
}
