package modelcatalog_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/xhd2015/llm-proxy/pkgs/modelcatalog"
)

func TestConfiguredSourceHostHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"providers":[{"name":"compass-api","kind":"http-proxy","protocol":"anthropic-messages","hostHeader":"compass.llm.shopee.io","credentials":[{"selected":true,"baseUrl":"http://127.0.0.1:31120/compass-api/v1","dummyToken":"PROXY_MANAGED"}]}],"models":[{"provider":"compass-api","protocol":"anthropic-messages","providerModelName":"m","reasoning":{"disabled":true}}]}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	src, err := modelcatalog.ReadSource(path, "compass-api")
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := src.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	if src.HostHeader != "compass.llm.shopee.io" || endpoint.HostHeader != "compass.llm.shopee.io" {
		t.Fatalf("host header not propagated: src=%q endpoint=%q", src.HostHeader, endpoint.HostHeader)
	}
}

func TestFetchUsesHostHeaderOverride(t *testing.T) {
	var gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	defer upstream.Close()

	_, err := (&modelcatalog.Client{}).Fetch(context.Background(), modelcatalog.Endpoint{
		URL:        upstream.URL + "/models",
		HostHeader: "compass.llm.shopee.io",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotHost != "compass.llm.shopee.io" {
		t.Fatalf("upstream Host = %q, want override", gotHost)
	}
}
