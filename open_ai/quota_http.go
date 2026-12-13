package openai

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xhd2015/llm-proxy/quota"
)

const maxQuotaBody = 32 << 20

// quotaRuntime is the per-provider routing state a quota-backed http-proxy
// provider needs. It is created once per provider and shared by every model
// route that points at it.
type quotaRuntime struct {
	pool          *quota.Pool
	sessionHeader string
	tokenOf       func(*quota.Account) (string, error)
}

// quotaProxyHandler buffers a request body once so the transport can replay it
// on a failover. Providers without quota never enter this handler.
func quotaProxyHandler(proxy http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxQuotaBody+1))
			if err != nil {
				http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			if len(body) > maxQuotaBody {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
			r.ContentLength = int64(len(body))
		}
		proxy.ServeHTTP(w, r)
	})
}

// quotaTransport picks one account per attempt, injects its bearer token and
// retries a request-level failure on the next account. A 2xx is streamed back
// untouched; retries stop at the first response byte.
func quotaTransport(base http.RoundTripper, runtime *quotaRuntime) http.RoundTripper {
	return &quotaRoundTripper{base: base, runtime: runtime}
}

type quotaRoundTripper struct {
	base    http.RoundTripper
	runtime *quotaRuntime
}

func (t *quotaRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	sessionID := req.Header.Get(t.runtime.sessionHeader)
	preferred := t.runtime.pool.Preferred(sessionID)
	excluded := map[string]bool{}
	attempts := t.runtime.pool.Len()
	if !t.runtime.pool.LoadBalance() {
		attempts = 1
	}
	var lastErr error
	var lastResponse *http.Response
	var lastBody []byte
	for attempt := 0; attempt < attempts; attempt++ {
		account := t.runtime.pool.AcquireSlot(req.Context(), preferred, excluded)
		if account == nil {
			break
		}
		token, err := t.runtime.tokenOf(account)
		if err != nil {
			t.runtime.pool.Release(account.Name)
			t.runtime.pool.Cooldown(account.Name, "credential unreadable", time.Minute)
			excluded[account.Name] = true
			lastErr = err
			continue
		}
		clone := req.Clone(req.Context())
		clone.Header = req.Header.Clone()
		clone.Header.Set("Authorization", "Bearer "+token)
		// The session header travels with every attempt. It names the CLIENT's
		// conversation, not the account serving it, so switching accounts has no
		// reason to hide it -- and removing it is not a harmless tidy-up: the
		// opencode Go endpoint treats it as required routing input and answers
		// 400 "Request is missing x-opencode-session" instead of reading the
		// request. That turned "the first account hit its limit, try the next"
		// into a failure the caller could only see as a malformed request.
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				t.runtime.pool.Release(account.Name)
				excluded[account.Name] = true
				lastErr = err
				continue
			}
			clone.Body = body
			clone.ContentLength = req.ContentLength
		}
		response, err := t.base.RoundTrip(clone)
		if err != nil {
			t.runtime.pool.Release(account.Name)
			excluded[account.Name] = true
			lastErr = err
			continue
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			t.runtime.pool.Bind(sessionID, account.Name)
			setAccount(req.Context(), account.Name)
			response.Body = &releaseBody{ReadCloser: response.Body, release: func() { t.runtime.pool.Release(account.Name) }}
			return response, nil
		}
		body := readBounded(response, 1<<16)
		refusal := t.runtime.pool.ClassifyRefusal(account.Name, response.StatusCode, body)
		if refusal.Kind == quota.RefusalRequest {
			return responseWithBody(response, body, func() { t.runtime.pool.Release(account.Name) }), nil
		}
		t.runtime.pool.BlockRefusal(account.Name, refusal)
		t.runtime.pool.Release(account.Name)
		go func(name string) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			t.runtime.pool.RefreshAccount(ctx, name)
		}(account.Name)
		excluded[account.Name] = true
		lastResponse = response
		lastBody = body
	}
	if t.runtime.pool.OutOfQuota() {
		return syntheticQuotaExhausted(), nil
	}
	if lastResponse != nil {
		return responseWithBody(lastResponse, lastBody, func() {}), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return syntheticQuotaExhausted(), nil
}

func syntheticQuotaExhausted() *http.Response {
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"every account is out of allowance"}}`)),
	}
}

type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseBody) Close() error {
	b.once.Do(b.release)
	return b.ReadCloser.Close()
}

func readBounded(response *http.Response, limit int64) []byte {
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, limit))
	return body
}

func responseWithBody(original *http.Response, body []byte, release func()) *http.Response {
	if original == nil {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(bytes.NewReader(body))}
	}
	copy := *original
	copy.Body = &releaseBody{ReadCloser: io.NopCloser(bytes.NewReader(body)), release: release}
	copy.ContentLength = int64(len(body))
	return &copy
}
