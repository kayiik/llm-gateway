package llmgwclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOfflineAuthorizationBoundaries(t *testing.T) {
	var status, received, forwarded atomic.Int32
	leaked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { forwarded.Add(1) }))
	defer leaked.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, leaked.URL, http.StatusTemporaryRedirect)
	}))
	defer direct.Close()
	started, release := make(chan struct{}), make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := status.Load()
		if code == -1 {
			close(started)
			<-release
		} else if code != 0 {
			w.WriteHeader(int(code))
			return
		}
		_ = json.NewEncoder(w).Encode(Snapshot{Version: 1, Selectors: map[string]Selector{"r": {Targets: []string{"p/m"}}},
			Targets: map[string]Target{"p/m": {Dialect: "chat", Model: "m", BaseURL: direct.URL, APIKey: "fixture"}}})
	}))
	defer gateway.Close()
	path := filepath.Join(t.TempDir(), "cache")
	newClient := func() *Client {
		c, err := New(gateway.URL, "fixture", path, func(string, string) []string { return []string{"p/m"} })
		if err != nil {
			t.Fatal(err)
		}
		c.MaxDirectAttempts = 2
		return c
	}
	ctx := context.Background()
	a := newClient()
	refresh := func() {
		if err := a.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	b := newClient()
	status.Store(-1)
	result := make(chan error, 1)
	go func() { result <- b.Refresh(ctx) }()
	<-started
	status.Store(http.StatusForbidden)
	if a.Refresh(ctx) == nil {
		t.Fatal("denial accepted")
	}
	close(release)
	if <-result == nil {
		t.Fatal("late success resurrected a revoked snapshot")
	}
	for _, client := range []*Client{a, b, newClient()} {
		if _, err := client.offlineSnapshot(); err == nil {
			t.Fatal("revoked cache was usable")
		}
	}
	status.Store(0)
	refresh()
	if err := os.Mkdir(path+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	status.Store(401)
	if a.Refresh(ctx) == nil {
		t.Fatal("busy cache accepted denial")
	}
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.offlineSnapshot(); err == nil {
		t.Fatal("storage failure bypassed local denial")
	}
	status.Store(0)
	refresh()
	b = newClient()
	status.Store(503)
	if err := a.Refresh(ctx); err == nil {
		t.Fatal("transient error undetected")
	}
	gateway.Close()
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	b.AllowDirect = func(_, _, _ string) bool { return false }
	if _, err := b.Call(ctx, "chat", "r", body); err == nil || received.Load() != 0 {
		t.Fatal("direct policy bypassed")
	}
	b.AllowDirect = nil
	var events atomic.Int32
	var wg sync.WaitGroup
	for _, c := range []*Client{a, b} {
		c.OnDirectAttempt = func(event DirectAttempt) {
			if event.Attempt < 1 || event.Attempt > 2 || event.Target != "p/m" {
				t.Error("invalid attempt event")
			}
			events.Add(1)
		}
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			_, err := c.Call(ctx, "chat", "r", body)
			var status *CallError
			if err == nil || errors.As(err, &status) && status.Status != 307 {
				t.Error("unexpected redirect outcome")
			}
		}([]*Client{a, b}[i%2])
	}
	wg.Wait()
	if events.Load() != 2 || received.Load() != 2 || forwarded.Load() != 0 {
		t.Fatal("shared attempt ceiling or redirect boundary failed")
	}
	if _, err := newClient().Stream(ctx, "chat", "r", body); err == nil || received.Load() != 2 {
		t.Fatal("stream bypassed shared limit")
	}
	if err := a.updateCache(func(s *Snapshot) (*Snapshot, error) {
		s.Attempts = 0
		s.ExpiresAt = time.Now().Unix() - 1
		return s, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Call(ctx, "chat", "r", body); err == nil || received.Load() != 2 {
		t.Fatal("expired snapshot was usable")
	}
}

func TestHealthPreflightNeverReplays(t *testing.T) {
	var health, posts, directAttempts, status atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directAttempts.Add(1)
		var input map[string]any
		_ = json.NewDecoder(r.Body).Decode(&input)
		if input["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer direct.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			health.Add(1)
			if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
				t.Error("credentialed preflight")
			}
			w.WriteHeader(int(status.Load()))
		case "/v1/client-snapshot":
			_ = json.NewEncoder(w).Encode(Snapshot{Version: 1, Selectors: map[string]Selector{"r": {Targets: []string{"p/m"}}}, Targets: map[string]Target{"p/m": {BaseURL: direct.URL, Model: "m", Dialect: "chat", APIKey: "fixture"}}})
		default:
			posts.Add(1)
			w.WriteHeader(504)
		}
	}))
	defer gateway.Close()
	client, e := New(gateway.URL, "fixture", filepath.Join(t.TempDir(), "snapshot"), func(string, string) []string { return []string{"p/m"} })
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if err := client.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	client.IsGatewayUnavailable = func(error) bool { return true }
	status.Store(503)
	if _, err := client.Call(ctx, "chat", "r", nil); err == nil || health.Load() != 0 || posts.Load() != 1 {
		t.Fatal("default client probed or replayed")
	}
	client.ProbeGateway = true
	client.IsGatewayUnavailable = nil
	if _, err := client.Call(ctx, "chat", "r", nil); err == nil || health.Load() != 1 || posts.Load() != 1 || directAttempts.Load() != 0 {
		t.Fatal("probe without callback did not fail closed")
	}
	client.IsGatewayUnavailable = func(error) bool { return true }
	for _, code := range []int32{401, 403, 429, 502, 503, 504} {
		status.Store(code)
		result, err := client.CallWithInfo(ctx, "chat", "r", nil)
		stream, streamErr := client.Stream(ctx, "chat", "r", nil)
		if stream != nil {
			_ = stream.Close()
		}
		if code >= 500 {
			if err != nil || streamErr != nil || stream == nil || result.Source != "direct" || stream.Source != "direct" {
				t.Fatalf("preflight %d did not admit direct use", code)
			}
		} else if err == nil || streamErr == nil {
			t.Fatalf("denial %d entered direct mode", code)
		}
	}
	if directAttempts.Load() != 6 || posts.Load() != 1 || health.Load() != 13 {
		t.Fatal("preflight counts wrong")
	}
	status.Store(200)
	if _, err := client.Call(ctx, "chat", "r", nil); err == nil || posts.Load() != 2 || directAttempts.Load() != 6 {
		t.Fatal("successful preflight followed by a failed POST replayed")
	}
}
