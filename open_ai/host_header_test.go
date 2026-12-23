package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProxyHostHeaderOverride(t *testing.T) {
	var gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(newProxyWithOptions(target, nil, false, proxyOptions{hostHeader: "compass.llm.shopee.io"}))
	defer proxy.Close()

	resp, err := http.Post(proxy.URL+"/v1/messages", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if gotHost != "compass.llm.shopee.io" {
		t.Fatalf("upstream Host = %q, want override", gotHost)
	}
}

func TestValidateUpstreamHostHeader(t *testing.T) {
	for _, value := range []string{"", "compass.llm.shopee.io", "compass.llm.shopee.io:31120", "127.0.0.1:31120", "[::1]:31120"} {
		if err := validateUpstreamHostHeader(value); err != nil {
			t.Errorf("valid hostHeader %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{" compass.llm.shopee.io", "compass.llm.shopee.io ", "compass.llm.shopee.io/path", "host:notaport", "host:99999", "user@host", "a\nb"} {
		if err := validateUpstreamHostHeader(value); err == nil {
			t.Errorf("invalid hostHeader %q accepted", value)
		}
	}
}

func TestProxyConfigHostHeaderValidationAndTarget(t *testing.T) {
	provider := configProvider{
		Name: "compass-api", Kind: "http-proxy", Protocol: "anthropic-messages",
		BaseURL: "http://127.0.0.1:31120/compass-api/v1", DummyToken: "PROXY_MANAGED",
		HostHeader: "compass.llm.shopee.io",
	}
	config := proxyConfig{
		Listen:    "127.0.0.1:8890",
		Providers: []configProvider{provider},
		Models: []configModel{{
			Protocol: "anthropic-messages", Provider: "compass-api",
			ProviderModelName: "m", Reasoning: &configReasoning{Disabled: true},
		}},
	}
	if _, err := validateProxyConfig(config); err != nil {
		t.Fatalf("valid hostHeader rejected: %v", err)
	}
	target, err := httpProxyTarget(provider)
	if err != nil {
		t.Fatal(err)
	}
	if target.HostHeader != "compass.llm.shopee.io" {
		t.Fatalf("catalog target HostHeader = %q", target.HostHeader)
	}

	bad := config
	bad.Providers = append([]configProvider(nil), config.Providers...)
	bad.Providers[0].HostHeader = "compass.llm.shopee.io/path"
	if _, err := validateProxyConfig(bad); err == nil || !strings.Contains(err.Error(), "hostHeader") {
		t.Fatalf("invalid hostHeader accepted: %v", err)
	}
}
