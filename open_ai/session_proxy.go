package openai

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SessionProxyOptions configures a private, single-model Responses API relay.
type SessionProxyOptions struct {
	UpstreamBaseURL string
	UpstreamBearer  string
	LocalBearer     string
	Model           string
}

type SessionProxy struct {
	BaseURL  string
	server   *http.Server
	finished chan struct{}
}

// StartSessionProxy binds before returning so the caller can launch its client
// with the actual address allocated by the kernel.
func StartSessionProxy(opts SessionProxyOptions) (*SessionProxy, error) {
	target, err := url.Parse(opts.UpstreamBaseURL)
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, errors.New("invalid upstream URL")
	}
	ip := net.ParseIP(target.Hostname())
	if target.Scheme != "https" && (target.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("upstream requires HTTPS")
	}
	if strings.TrimSpace(opts.Model) == "" || strings.TrimSpace(opts.LocalBearer) == "" || strings.TrimSpace(opts.UpstreamBearer) == "" {
		return nil, errors.New("model and both session credentials are required")
	}
	if opts.LocalBearer == opts.UpstreamBearer {
		return nil, errors.New("local and upstream credentials must be distinct")
	}

	relay := newProxyWithOptions(target, map[string]string{opts.Model: opts.Model}, false, proxyOptions{
		stripPathPrefix:     "/v1",
		staticAuthorization: opts.UpstreamBearer,
	})
	wantAuthorization := []byte("Bearer " + opts.LocalBearer)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), wantAuthorization) != 1 {
			http.Error(w, "session authorization required", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		// Forward only headers required for the Responses exchange. Upstream
		// authentication is substituted by the shared relay.
		in := r.Clone(r.Context())
		in.Header = http.Header{"Content-Type": {"application/json"}}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
		if err != nil {
			http.Error(w, "could not read session request", http.StatusBadRequest)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &request) != nil || request.Model != opts.Model {
			http.Error(w, "request must use the session model", http.StatusBadRequest)
			return
		}
		in.Body = io.NopCloser(bytes.NewReader(body))
		in.ContentLength = int64(len(body))
		in.TransferEncoding = nil
		relay.ServeHTTP(w, in)
	})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind session proxy: %w", err)
	}
	session := &SessionProxy{
		BaseURL:  "http://" + listener.Addr().String() + "/v1",
		server:   &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second},
		finished: make(chan struct{}),
	}
	go func() {
		defer close(session.finished)
		_ = session.server.Serve(listener)
	}()
	return session, nil
}

func (s *SessionProxy) Close(ctx context.Context) error {
	if err := s.server.Shutdown(ctx); err != nil {
		_ = s.server.Close()
		<-s.finished
		return err
	}
	<-s.finished
	return nil
}
