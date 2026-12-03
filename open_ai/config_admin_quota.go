package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/xhd2015/dot-pkgs/go-pkgs/pathfmt"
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
			if pool == nil {
				built, err := quotaPoolFor(provider)
				if err == nil {
					pool = built
				}
			}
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

// quotaImportAccount is one target credential in a full-list import.
type quotaImportAccount struct {
	Name        string `json:"name"`
	Home        string `json:"home,omitempty"`
	TokenFile   string `json:"tokenFile,omitempty"`
	BaseURL     string `json:"baseUrl,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
	MaxInFlight *int   `json:"maxInFlight,omitempty"`
}

type quotaImportRequest struct {
	DryRun   bool                 `json:"dryRun"`
	Accounts []quotaImportAccount `json:"accounts"`
}

type quotaImportChange struct {
	Name    string `json:"name"`
	Key     string `json:"key"`
	Action  string `json:"action"`
	Reason  string `json:"reason,omitempty"`
	Enabled bool   `json:"enabled"`
}

type quotaImportReport struct {
	Provider  string              `json:"provider"`
	Quota     string              `json:"quota"`
	DryRun    bool                `json:"dryRun"`
	Added     int                 `json:"added"`
	Updated   int                 `json:"updated"`
	Removed   int                 `json:"removed"`
	Unchanged int                 `json:"unchanged"`
	Changes   []quotaImportChange `json:"changes"`
}

// serveQuotaImport answers POST /_llmproxy/quotas/{provider}/import.
func (h *configHandler) serveQuotaImport(w http.ResponseWriter, r *http.Request, providerName string) bool {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return true
	}
	if !adminGuarded(w, r) || !adminLocal(w, r) {
		return true
	}
	var request quotaImportRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, adminMaxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return true
	}
	report, err := h.ImportQuotaAccounts(providerName, request)
	if err != nil {
		writeAdminResult(w, nil, err)
		return true
	}
	writeAdminJSON(w, http.StatusOK, report)
	return true
}

// ImportQuotaAccounts applies a full target list for one provider. Accounts in
// the list are added or updated; credentials absent from the list are removed.
// A dry run computes the same diff without writing the file.
func (h *configHandler) ImportQuotaAccounts(providerName string, request quotaImportRequest) (quotaImportReport, error) {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		return quotaImportReport{}, adminError(http.StatusBadRequest, "provider is required")
	}
	if strings.TrimSpace(h.configPath) == "" {
		return quotaImportReport{}, adminError(http.StatusConflict, "llm-proxy has no config file; import needs --config")
	}
	h.applyMu.Lock()
	defer h.applyMu.Unlock()
	store, err := newConfigWebStore(h.configPath)
	if err != nil {
		return quotaImportReport{}, adminError(http.StatusInternalServerError, "open config: %v", err)
	}
	text, revision, err := store.read()
	if err != nil {
		return quotaImportReport{}, adminError(http.StatusInternalServerError, "read config: %v", err)
	}
	config, err := decodeProxyConfig([]byte(text))
	if err != nil {
		return quotaImportReport{}, adminError(http.StatusBadRequest, "%v", err)
	}
	report := quotaImportReport{Provider: providerName, DryRun: request.DryRun}
	found := false
	for i := range config.Providers {
		provider := &config.Providers[i]
		if provider.Name != providerName {
			continue
		}
		source := providerQuotaSource(*provider)
		if source == "" {
			return quotaImportReport{}, adminError(http.StatusNotFound, "config has no quota provider %q", providerName)
		}
		report.Quota = source
		changes, err := applyQuotaImport(provider, request.Accounts)
		if err != nil {
			return quotaImportReport{}, adminError(http.StatusBadRequest, "%v", err)
		}
		report.Changes = changes
		for _, change := range changes {
			switch change.Action {
			case "added":
				report.Added++
			case "updated":
				report.Updated++
			case "removed":
				report.Removed++
			case "unchanged":
				report.Unchanged++
			}
		}
		found = true
		break
	}
	if !found {
		return quotaImportReport{}, adminError(http.StatusNotFound, "config has no provider %q", providerName)
	}
	if request.DryRun {
		return report, nil
	}
	encoded, err := encodeProxyConfig(config)
	if err != nil {
		return quotaImportReport{}, adminError(http.StatusInternalServerError, "%v", err)
	}
	next, seeded, diagnostics := inspectProxyConfigBytes(encoded)
	if err := diagnosticErrors(diagnostics); err != nil {
		return quotaImportReport{}, adminError(http.StatusBadRequest, "import: %v", err)
	}
	current := h.configSnapshot()
	if next.Listen != current.Listen {
		return quotaImportReport{}, adminError(http.StatusConflict, "import would change listen from %q to %q", current.Listen, next.Listen)
	}
	if _, err := h.buildRouteTable(seeded); err != nil {
		return quotaImportReport{}, adminError(http.StatusInternalServerError, "import: %v", err)
	}
	if _, _, err := configSaveText(store, string(encoded), revision); err != nil {
		return quotaImportReport{}, adminError(http.StatusConflict, "write config: %v", err)
	}
	if _, err := h.reloadFrom(next, seeded); err != nil {
		return quotaImportReport{}, adminError(http.StatusInternalServerError, "apply import: %v", err)
	}
	h.wakeModelListingLoop()
	return report, nil
}

// applyQuotaImport mutates one provider's credential list to the target set.
func applyQuotaImport(provider *configProvider, accounts []quotaImportAccount) ([]quotaImportChange, error) {
	source := providerQuotaSource(*provider)
	if source == "" {
		return nil, fmt.Errorf("provider %q has no quota source", provider.Name)
	}
	if len(accounts) == 0 {
		return nil, fmt.Errorf("an import must keep at least one account")
	}
	existing := make(map[string]configCredential, len(provider.Credentials))
	for _, credential := range provider.Credentials {
		key := credentialKey(credential, source)
		if key != "" {
			existing[key] = credential
		}
	}
	matched := map[string]bool{}
	target := make([]configCredential, 0, len(accounts))
	byName := map[string]bool{}
	changes := make([]quotaImportChange, 0, len(accounts)+len(provider.Credentials))
	inheritBaseURL := ""
	for _, credential := range provider.Credentials {
		if strings.TrimSpace(credential.BaseURL) != "" {
			inheritBaseURL = strings.TrimSpace(credential.BaseURL)
			break
		}
	}
	for _, account := range accounts {
		key, err := importAccountKey(account, source)
		if err != nil {
			return nil, err
		}
		if key == "" {
			return nil, fmt.Errorf("account %q has no key", account.Name)
		}
		previous, exists := existing[key]
		matched[key] = true
		name := strings.TrimSpace(account.Name)
		if exists && strings.TrimSpace(previous.Name) != "" {
			name = previous.Name
		}
		if name == "" {
			name = key
		}
		if byName[name] {
			name = uniqueCredentialName(name, byName)
		}
		byName[name] = true
		next := previous
		next.Name = name
		if source == "commandcode" {
			next.Home = key
			next.TokenFile = ""
			next.BaseURL = ""
		} else {
			next.Home = ""
			next.TokenFile = key
			next.BaseURL = strings.TrimSpace(account.BaseURL)
			if next.BaseURL == "" {
				next.BaseURL = inheritBaseURL
			}
		}
		enabled := true
		if exists && previous.Enabled != nil {
			enabled = *previous.Enabled
		}
		if account.Enabled != nil {
			enabled = *account.Enabled
		}
		next.Enabled = quotaBoolPtr(enabled)
		maxInFlight := 0
		if exists && previous.MaxInFlight != nil {
			maxInFlight = *previous.MaxInFlight
		}
		if account.MaxInFlight != nil {
			maxInFlight = *account.MaxInFlight
		}
		if maxInFlight < 0 || maxInFlight > maxAccountInFlight {
			return nil, fmt.Errorf("maxInFlight must be between 0 and %s", strconv.Itoa(maxAccountInFlight))
		}
		next.MaxInFlight = quotaIntPtr(maxInFlight)
		target = append(target, next)
		action, reason := "added", ""
		if exists {
			var reasons []string
			if pointerBool(previous.Enabled) != enabled {
				reasons = append(reasons, fmt.Sprintf("enabled %t → %t", pointerBool(previous.Enabled), enabled))
			}
			if pointerInt(previous.MaxInFlight) != maxInFlight {
				reasons = append(reasons, fmt.Sprintf("maxInFlight %d → %d", pointerInt(previous.MaxInFlight), maxInFlight))
			}
			if len(reasons) == 0 {
				action = "unchanged"
			} else {
				action = "updated"
				reason = strings.Join(reasons, ", ")
			}
		}
		changes = append(changes, quotaImportChange{Name: name, Key: key, Action: action, Reason: reason, Enabled: enabled})
	}
	for key, credential := range existing {
		if matched[key] {
			continue
		}
		changes = append(changes, quotaImportChange{Name: credential.Name, Key: key, Action: "removed", Reason: "not selected", Enabled: pointerBool(credential.Enabled)})
	}
	if len(target) == 0 {
		return nil, fmt.Errorf("an import must keep at least one account")
	}
	provider.Credentials = target
	if provider.LoadBalance != nil && !*provider.LoadBalance {
		hasSelected := false
		for i := range provider.Credentials {
			if provider.Credentials[i].Selected {
				hasSelected = true
				break
			}
		}
		if !hasSelected {
			provider.Credentials[0].Selected = true
		}
	}
	return changes, nil
}

func importAccountKey(account quotaImportAccount, source string) (string, error) {
	if source == "commandcode" {
		key := strings.TrimSpace(account.Home)
		if key == "" {
			return "", fmt.Errorf("account %q is missing home", account.Name)
		}
		return pathfmt.Expand(key), nil
	}
	key := strings.TrimSpace(account.TokenFile)
	if key == "" {
		return "", fmt.Errorf("account %q is missing tokenFile", account.Name)
	}
	return pathfmt.Expand(key), nil
}

func credentialKey(credential configCredential, source string) string {
	if source == "commandcode" {
		return pathfmt.Expand(strings.TrimSpace(credential.Home))
	}
	return pathfmt.Expand(strings.TrimSpace(credential.TokenFile))
}

func uniqueCredentialName(name string, used map[string]bool) string {
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", name, i)
		if !used[candidate] {
			return candidate
		}
	}
}

func quotaBoolPtr(value bool) *bool { return &value }
func quotaIntPtr(value int) *int    { return &value }
func pointerBool(value *bool) bool {
	if value == nil {
		return true
	}
	return *value
}
func pointerInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}
