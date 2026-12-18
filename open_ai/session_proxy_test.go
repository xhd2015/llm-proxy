package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionProxy(t *testing.T) {
	var proxied atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer upstream" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected upstream request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer upstream.Close()
	opts := SessionProxyOptions{UpstreamBaseURL: upstream.URL + "/v1", LocalBearer: "local", UpstreamBearer: "upstream", Model: "test-model"}
	first, err := StartSessionProxy(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer first.Close(ctx)
	second, err := StartSessionProxy(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(ctx)
	if first.BaseURL == second.BaseURL {
		t.Fatal("sessions shared a listener")
	}
	for _, test := range []struct {
		token, model string
		want         int
	}{
		{"wrong", "test-model", 401},
		{"local", "different-model", 400},
		{"local", "test-model", 200},
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, first.BaseURL+"/responses", strings.NewReader(`{"model":"`+test.model+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+test.token)
		req.Header.Set("Cookie", "ignored=test")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != test.want {
			t.Fatalf("HTTP %d %q, want %d (%v)", resp.StatusCode, body, test.want, err)
		}
		if test.want == 200 && !strings.Contains(string(body), "response.completed") {
			t.Fatalf("expected Responses event, got %q", body)
		}
	}
	if proxied.Load() != 1 {
		t.Fatalf("proxied %d requests, want 1", proxied.Load())
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.Get(first.BaseURL); err == nil {
		resp.Body.Close()
		t.Fatal("closed listener still accepted requests")
	}
}
