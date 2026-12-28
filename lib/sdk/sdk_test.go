package sdk_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configmodels "github.com/xhd2015/llm-proxy/lib/models"
	"github.com/xhd2015/llm-proxy/lib/sdk"
	"github.com/xhd2015/llm-proxy/pkgs/modelcatalog"
)

func testConfig(baseURL string) configmodels.Config {
	return configmodels.Config{
		Providers: []configmodels.Provider{{
			Name: "gateway",
			Kind: "http-proxy",
			Credentials: []modelcatalog.Credential{{
				Name:       "one",
				Selected:   true,
				BaseURL:    baseURL + "/v1",
				DummyToken: "PROXY_MANAGED",
			}},
		}},
		Models: []configmodels.Model{{
			Protocol:          "anthropic-messages",
			Provider:          "gateway",
			ProviderModelName: "upstream",
			ClientModelName:   "gateway/served",
			Reasoning:         &configmodels.Reasoning{Disabled: true},
		}},
	}
}

func TestSDKNewUsesInMemoryConfigWithoutFiles(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	service, err := sdk.New(testConfig(upstream.URL), sdk.WithPublicBase("http://shim.test/api/llm-proxy/v1"))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	if got := service.Endpoint(); got != "http://shim.test/api/llm-proxy/v1" {
		t.Fatalf("endpoint = %q", got)
	}

	host := httptest.NewServer(service.Handler())
	defer host.Close()
	response, err := http.Get(host.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "gateway/served") {
		t.Fatalf("models = %d %s", response.StatusCode, body)
	}

	statusResponse, err := http.Get(host.URL + "/_llmproxy/status")
	if err != nil {
		t.Fatal(err)
	}
	statusBody, _ := io.ReadAll(statusResponse.Body)
	statusResponse.Body.Close()
	if statusResponse.StatusCode != http.StatusOK || !strings.Contains(string(statusBody), "http://shim.test/api/llm-proxy/v1") {
		t.Fatalf("status = %d %s", statusResponse.StatusCode, statusBody)
	}

	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("SDK unexpectedly created files under HOME: %v", names)
	}
}

func TestSDKCloseIsIdempotent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	service, err := sdk.New(testConfig(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}

func TestSDKDynamicListingDoesNotWriteCacheByDefault(t *testing.T) {
	var probes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			probes.Add(1)
			io.WriteString(w, `{"data":[{"id":"dynamic-model"}]}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	config := configmodels.Config{
		ModelListing: &configmodels.ModelListingConfig{Mode: "dynamic"},
		Providers: []configmodels.Provider{{
			Name:     "gateway",
			Kind:     "http-proxy",
			Protocol: "openai-responses",
			Credentials: []modelcatalog.Credential{{
				Name:       "one",
				Selected:   true,
				BaseURL:    upstream.URL + "/v1",
				DummyToken: "PROXY_MANAGED",
			}},
		}},
	}
	service, err := sdk.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	host := httptest.NewServer(service.Handler())
	defer host.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := http.Get(host.URL + "/v1/models")
		if err == nil {
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode == http.StatusOK && strings.Contains(string(body), "dynamic-model") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("dynamic listing did not become available; probes=%d", probes.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if probes.Load() == 0 {
		t.Fatal("provider listing probe did not run")
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("SDK dynamic listing unexpectedly created files under HOME: %v", names)
	}
}
