package http_test

import (
	"context"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	libhttp "github.com/xhd2015/llm-proxy/lib/http"
	configmodels "github.com/xhd2015/llm-proxy/lib/models"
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

func TestHTTPNewHandlerServesModels(t *testing.T) {
	upstream := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	handler, err := libhttp.NewHandler(testConfig(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(handler)
	defer host.Close()
	response, err := stdhttp.Get(host.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != stdhttp.StatusOK || !strings.Contains(string(body), "gateway/served") {
		t.Fatalf("models = %d %s", response.StatusCode, body)
	}
}

func TestHTTPServeUsesListenerAndStopsOnContextCancel(t *testing.T) {
	upstream := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- libhttp.Serve(ctx, listener, testConfig(upstream.URL))
	}()

	client := &stdhttp.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(3 * time.Second)
	var response *stdhttp.Response
	for {
		response, err = client.Get("http://" + listener.Addr().String() + "/v1/models")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != stdhttp.StatusOK || !strings.Contains(string(body), "gateway/served") {
		t.Fatalf("models = %d %s", response.StatusCode, body)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop after context cancellation")
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("HTTP Serve unexpectedly created files under HOME: %v", entries)
	}
}
