// Package llmgwclient calls a live gateway first and uses application-selected
// local targets only when the gateway cannot be reached.
package llmgwclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

var paths = map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages"}

type CallError struct{ Status int }

func (e *CallError) Error() string { return fmt.Sprintf("upstream returned HTTP %d", e.Status) }

type UnsupportedRequest struct{ Reason string }

func (e *UnsupportedRequest) Error() string { return e.Reason }

type Target struct {
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model"`
	Dialect   string `json:"dialect"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}
type Selector struct {
	Targets         []string `json:"targets"`
	Ingress         []string `json:"ingress,omitempty"`
	AllowAdaptation bool     `json:"allow_adaptation"`
}
type Snapshot struct {
	Generation  string              `json:"generation,omitempty"`
	Revoked     bool                `json:"revoked,omitempty"`
	Attempts    int                 `json:"attempts"`
	ExpiresAt   int64               `json:"expires_at,omitempty"`
	Version     int                 `json:"version"`
	FetchedUnix float64             `json:"fetched_unix"`
	CacheOwner  string              `json:"cache_owner"`
	Selectors   map[string]Selector `json:"selectors"`
	Targets     map[string]Target   `json:"targets"`
}

type CallResult struct {
	Data   map[string]any
	Source string
	Target string
}

type Client struct {
	URL           string
	Key           string
	CachePath     string
	LocalTargets  func(selector, dialect string) []string
	ShouldTryNext func(error, string) bool
	// ProbeGateway enables an unauthenticated preflight with IsGatewayUnavailable.
	// The callback never sees inference errors and cannot authorize a replay.
	ProbeGateway         bool
	IsGatewayUnavailable func(error) bool
	MaxOfflineAge        time.Duration
	MaxDirectAttempts    int
	AllowDirect          func(targetID, model, baseURL string) bool
	OnDirectAttempt      func(DirectAttempt)
	HTTPClient           *http.Client
	StreamIdleTimeout    time.Duration
	mu                   sync.Mutex
	snapshot             *Snapshot
	refreshing           bool
	revocations          uint64
	denied               bool
	lastAttempt          time.Time
}

func New(url, key, cachePath string, localTargets func(string, string) []string) (*Client, error) {
	c := &Client{URL: strings.TrimRight(url, "/"), Key: key, CachePath: cachePath,
		LocalTargets: localTargets, HTTPClient: &http.Client{Timeout: 30 * time.Second}, StreamIdleTimeout: 30 * time.Second}
	s, err := c.readCache()
	if err != nil {
		return nil, err
	}
	if s.Version != 0 {
		c.snapshot = s
	}
	return c, nil
}

func (c *Client) cacheOwner() string {
	sum := sha256.Sum256([]byte(c.URL + "\x00" + c.Key))
	return hex.EncodeToString(sum[:])
}

func (c *Client) request(ctx context.Context, url, key, dialect string, body map[string]any) (map[string]any, error) {
	method := http.MethodGet
	var payload io.Reader
	if body != nil {
		method = http.MethodPost
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if dialect == "messages" && body != nil {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	safeClient := *client
	safeClient.CheckRedirect = noRedirect
	resp, err := safeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &CallError{resp.StatusCode}
	}
	var answer map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return nil, &UnsupportedRequest{"upstream response is not valid JSON"}
	}
	if answer == nil {
		return nil, &UnsupportedRequest{"upstream response is not a JSON object"}
	}
	return answer, nil
}

func (c *Client) refreshIfStale() {
	c.mu.Lock()
	stale := c.snapshot == nil || c.snapshot.Generation == "" || time.Since(time.Unix(int64(c.snapshot.FetchedUnix), 0)) > time.Hour
	if c.denied || c.snapshot != nil && c.snapshot.Revoked || !stale || c.refreshing || time.Since(c.lastAttempt) < time.Minute {
		c.mu.Unlock()
		return
	}
	c.refreshing = true
	c.lastAttempt = time.Now()
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = c.Refresh(ctx)
		c.mu.Lock()
		c.refreshing = false
		c.mu.Unlock()
	}()
}

func (c *Client) Call(ctx context.Context, dialect, selector string, body map[string]any) (map[string]any, error) {
	result, err := c.CallWithInfo(ctx, dialect, selector, body)
	return result.Data, err
}

func (c *Client) CallWithInfo(ctx context.Context, dialect, selector string, body map[string]any) (CallResult, error) {
	path, ok := paths[dialect]
	if !ok {
		return CallResult{}, errors.New("unknown caller dialect")
	}
	if body["stream"] == true {
		return CallResult{}, &UnsupportedRequest{"use Stream() for streaming output"}
	}
	c.refreshIfStale()
	input := make(map[string]any, len(body)+1)
	for k, v := range body {
		input[k] = v
	}
	input["model"] = selector
	local, err := c.probeGateway(ctx)
	if err != nil {
		return CallResult{}, err
	}
	if !local {
		answer, err := c.request(ctx, c.URL+path, c.Key, dialect, input)
		if err == nil {
			return CallResult{Data: answer, Source: "gateway"}, nil
		}
		if !dialFailure(ctx, err) {
			return CallResult{}, c.gatewayFailure(err)
		}
	}
	snapshot, err := c.offlineSnapshot()
	if err != nil {
		return CallResult{}, err
	}
	entry, ok := snapshot.Selectors[selector]
	if !ok {
		return CallResult{}, errors.New("selector is not available in the saved snapshot")
	}
	if len(entry.Ingress) > 0 {
		permitted := false
		for _, allowed := range entry.Ingress {
			if allowed == path {
				permitted = true
				break
			}
		}
		if !permitted {
			return CallResult{}, &UnsupportedRequest{"this route does not permit the caller dialect"}
		}
	}
	allowed := map[string]bool{}
	for _, id := range entry.Targets {
		allowed[id] = true
	}
	if c.LocalTargets == nil {
		return CallResult{}, errors.New("no local targets were selected")
	}
	var last error
	for _, id := range c.LocalTargets(selector, dialect) {
		dispatched := false
		last = nil
		if !allowed[id] {
			return CallResult{}, errors.New("local target is not permitted for this selector")
		}
		target, ok := snapshot.Targets[id]
		if !ok {
			return CallResult{}, errors.New("local target is missing from snapshot")
		}
		if paths[target.Dialect] == "" {
			return CallResult{}, &UnsupportedRequest{"unknown target dialect"}
		}
		var outbound map[string]any
		if target.ExpiresAt > 0 && time.Now().Unix() >= target.ExpiresAt {
			last = &UnsupportedRequest{"local credential has expired"}
		} else if target.Dialect == dialect {
			outbound = make(map[string]any, len(input))
			for k, v := range input {
				outbound[k] = v
			}
			outbound["model"] = target.Model
		} else if !entry.AllowAdaptation {
			last = &UnsupportedRequest{"conversion is not allowed for this selector"}
		} else {
			turns, limit, convErr := readTurns(dialect, input)
			if convErr == nil {
				outbound, convErr = encode(target.Dialect, target.Model, turns, limit)
			}
			last = convErr
		}
		if last == nil {
			if err := c.reserve(ctx, snapshot, id, false); err != nil {
				return CallResult{}, err
			}
			dispatched = true
			root := strings.TrimRight(target.BaseURL, "/")
			if !strings.HasSuffix(root, "/v1") {
				root += "/v1"
			}
			var answer map[string]any
			answer, last = c.request(ctx, root+paths[target.Dialect][3:], target.APIKey, target.Dialect, outbound)
			if last == nil {
				if target.Dialect == dialect {
					return CallResult{Data: answer, Source: "direct", Target: id}, nil
				}
				var value string
				value, last = readText(target.Dialect, answer)
				if last == nil {
					return CallResult{Data: decode(dialect, selector, value, answer), Source: "direct", Target: id}, nil
				}
			}
		}
		if (dispatched && !canAdvance(ctx, last, dialect, body)) || c.ShouldTryNext == nil || !c.ShouldTryNext(last, id) {
			return CallResult{}, last
		}
	}
	if last != nil {
		return CallResult{}, last
	}
	return CallResult{}, errors.New("no local targets were selected")
}
