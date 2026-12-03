package openai

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/xhd2015/llm-proxy/pkgs/modelcatalog"
)

func TestApplyQuotaImportAddsUpdatesAndRemoves(t *testing.T) {
	provider := configProvider{
		Name: "commandcode",
		Kind: "commandcode",
		Credentials: []configCredential{
			{Name: "a", Home: "/home/a", Selected: true},
			{Name: "b", Home: "/home/b"},
		},
	}
	enabled := false
	changes, err := applyQuotaImport(&provider, []quotaImportAccount{
		{Name: "ignored-name", Home: "/home/a", Enabled: &enabled},
		{Name: "c", Home: "/home/c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(provider.Credentials) != 2 {
		t.Fatalf("credentials = %+v", provider.Credentials)
	}
	if provider.Credentials[0].Name != "a" || provider.Credentials[0].Home != "/home/a" || pointerBool(provider.Credentials[0].Enabled) {
		t.Fatalf("updated credential = %+v", provider.Credentials[0])
	}
	if provider.Credentials[1].Name != "c" || provider.Credentials[1].Home != "/home/c" {
		t.Fatalf("added credential = %+v", provider.Credentials[1])
	}
	want := map[string]string{"a": "updated", "c": "added", "b": "removed"}
	for _, change := range changes {
		if want[change.Name] != change.Action {
			t.Fatalf("change %+v, want %s", change, want[change.Name])
		}
	}
}

func TestApplyQuotaImportRejectsEmptyAndMissingKeys(t *testing.T) {
	provider := configProvider{Name: "commandcode", Kind: "commandcode"}
	if _, err := applyQuotaImport(&provider, nil); err == nil {
		t.Fatal("empty import was accepted")
	}
	if _, err := applyQuotaImport(&provider, []quotaImportAccount{{Name: "a"}}); err == nil {
		t.Fatal("missing home was accepted")
	}
}

func TestApplyQuotaImportInheritsOpenCodeBaseURL(t *testing.T) {
	provider := configProvider{
		Name:  "opencode",
		Kind:  "http-proxy",
		Quota: &modelcatalog.Quota{Source: "opencode-go"},
		Credentials: []configCredential{
			{Name: "a", TokenFile: "/tmp/a", BaseURL: "https://opencode.example/go/openai/v1"},
		},
	}
	if _, err := applyQuotaImport(&provider, []quotaImportAccount{
		{Name: "a", TokenFile: "/tmp/a"},
		{Name: "b", TokenFile: "/tmp/b"},
	}); err != nil {
		t.Fatal(err)
	}
	if provider.Credentials[1].BaseURL != "https://opencode.example/go/openai/v1" {
		t.Fatalf("baseUrl = %q", provider.Credentials[1].BaseURL)
	}
}

func TestImportQuotaAccountsDryRunAndApply(t *testing.T) {
	handler, path := newCommandCodeTestHandler(t)
	provider, ok := providerByName(handler.configSnapshot(), "commandcode")
	if !ok || len(provider.Credentials) < 2 {
		t.Fatalf("provider = %+v", provider)
	}
	before := readFile(t, path)
	dry := quotaImportRequest{
		DryRun: true,
		Accounts: []quotaImportAccount{
			{Name: "one", Home: provider.Credentials[0].Home, Enabled: quotaBoolPtr(false)},
		},
	}
	report, err := handler.ImportQuotaAccounts("commandcode", dry)
	if err != nil {
		t.Fatal(err)
	}
	if !report.DryRun || report.Removed != 1 || report.Updated == 0 {
		t.Fatalf("dry report = %+v", report)
	}
	if after := readFile(t, path); after != before {
		t.Fatal("dry run changed the config")
	}

	dry.DryRun = false
	report, err = handler.ImportQuotaAccounts("commandcode", dry)
	if err != nil {
		t.Fatal(err)
	}
	if report.Removed != 1 {
		t.Fatalf("apply report = %+v", report)
	}
	if after := readFile(t, path); after == before {
		t.Fatal("apply did not write the config")
	}
	if len(handler.configSnapshot().Providers[0].Credentials) != 1 {
		t.Fatal("removed credential stayed live")
	}
}

func TestAdminQuotaImportRoute(t *testing.T) {
	handler, _ := newCommandCodeTestHandler(t)
	provider, _ := providerByName(handler.configSnapshot(), "commandcode")
	body := fmt.Sprintf(`{"dryRun":true,"accounts":[{"name":"one","home":%q}]}`, provider.Credentials[0].Home)
	response := serveLocal(t, handler, http.MethodPost, AdminPrefix+"/quotas/commandcode/import", body)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body)
	}
	if !strings.Contains(response.Body.String(), `"dryRun":true`) {
		t.Fatalf("body = %s", response.Body)
	}
}
