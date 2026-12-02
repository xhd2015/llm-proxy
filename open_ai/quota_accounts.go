package openai

import (
	"net"
	"net/http"
	"time"

	agentquota "github.com/xhd2015/agent-pro/agent/quota"
	"github.com/xhd2015/llm-proxy/commandcode"
	"github.com/xhd2015/llm-proxy/quota"
)

type accountsResponseV struct {
	LiveSessionForSeconds int        `json:"liveSessionForSeconds"`
	Accounts              []accountV `json:"accounts"`
}

type accountV struct {
	Name              string    `json:"name"`
	Home              string    `json:"home,omitempty"`
	Key               string    `json:"key,omitempty"`
	Kind              string    `json:"kind"`
	Available         bool      `json:"available"`
	Reason            string    `json:"reason,omitempty"`
	InFlight          int       `json:"inFlight"`
	Sessions          int       `json:"sessions"`
	Windows           []windowV `json:"windows,omitempty"`
	Credits           *float64  `json:"credits"`
	RefreshedAt       string    `json:"refreshedAt,omitempty"`
	LastError         string    `json:"lastError,omitempty"`
	LiveWindowSeconds int       `json:"liveWindowSeconds,omitempty"`
}

func (h *configHandler) serveAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !isLoopback(r) {
		http.NotFound(w, r)
		return
	}
	response := accountsResponseV{LiveSessionForSeconds: int((10 * time.Minute).Seconds())}
	h.mu.RLock()
	quotaPools := append([]*quota.Pool(nil), h.quotaPools...)
	h.mu.RUnlock()
	for _, pool := range h.commandCodePools {
		for _, stat := range pool.Snapshot() {
			response.Accounts = append(response.Accounts, accountV{
				Name:        stat.Name,
				Home:        stat.Home,
				Key:         stat.Home,
				Kind:        "commandcode",
				Available:   stat.Available,
				Reason:      stat.Reason,
				InFlight:    stat.InFlight,
				Sessions:    stat.Sessions,
				Windows:     commandCodeWindows(stat),
				Credits:     stat.Credits,
				RefreshedAt: formatAdminTime(stat.RefreshedAt),
				LastError:   stat.LastError,
			})
		}
	}
	for _, pool := range quotaPools {
		live := int(pool.LiveWindow().Seconds())
		for _, stat := range pool.Snapshot() {
			response.Accounts = append(response.Accounts, accountV{
				Name:              stat.Name,
				Key:               stat.Key,
				Kind:              "opencode",
				Available:         stat.Available,
				Reason:            stat.Reason,
				InFlight:          stat.InFlight,
				Sessions:          stat.Sessions,
				Windows:           quotaWindows(stat.Windows),
				Credits:           balanceCredits(stat.Balance),
				RefreshedAt:       formatAdminTime(stat.RefreshedAt),
				LastError:         stat.LastError,
				LiveWindowSeconds: live,
			})
		}
	}
	writeAdminJSON(w, http.StatusOK, response)
}

func commandCodeWindows(stat commandcode.AccountStat) []windowV {
	var windows []windowV
	if stat.FiveHour.Cap > 0 || stat.FiveHour.Used > 0 {
		windows = append(windows, windowV{Label: "5h", Used: stat.FiveHour.Used, Cap: stat.FiveHour.Cap, ResetAt: formatAdminTime(stat.FiveHour.ResetAt), Exceeded: stat.FiveHour.Exceeded})
	}
	if stat.Weekly.Cap > 0 || stat.Weekly.Used > 0 {
		windows = append(windows, windowV{Label: "weekly", Used: stat.Weekly.Used, Cap: stat.Weekly.Cap, ResetAt: formatAdminTime(stat.Weekly.ResetAt), Exceeded: stat.Weekly.Exceeded})
	}
	return windows
}

func quotaWindows(windows []agentquota.Window) []windowV {
	out := make([]windowV, 0, len(windows))
	for _, window := range windows {
		out = append(out, windowV{Label: window.Label, Used: window.Used, Cap: window.Cap, ResetAt: formatAdminTime(window.ResetAt), Exceeded: window.Exceeded})
	}
	return out
}

func balanceCredits(balance *agentquota.Balance) *float64 {
	if balance == nil {
		return nil
	}
	value := balance.Remaining
	return &value
}

func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
