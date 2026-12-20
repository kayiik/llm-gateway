package llmgwclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DirectAttempt describes a reservation, including attempts that may fail.
// It contains no credentials or prompt data and does not estimate charges.
type DirectAttempt struct {
	Target  string
	Dialect string
	Stream  bool
	Attempt int
	Limit   int
}

// A directory lock and a same-directory replacement work across SDK languages.
// A crashed writer leaves a fail-closed lock. Never guess another writer is dead.
func (c *Client) updateCache(fn func(*Snapshot) (*Snapshot, error)) error {
	if err := os.MkdirAll(filepath.Dir(c.CachePath), 0700); err != nil {
		return err
	}
	lock := c.CachePath + ".lock"
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := os.Mkdir(lock, 0700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || time.Now().After(deadline) {
			return errors.New("offline cache unavailable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer os.Remove(lock)
	current, err := c.readCache()
	if err != nil {
		return err
	}
	next, err := fn(current)
	if err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := c.replaceCache(data); err != nil {
		if next.Revoked {
			_ = os.Remove(c.CachePath)
		}
		return err
	}
	c.mu.Lock()
	c.snapshot = next
	c.mu.Unlock()
	return nil
}

func (c *Client) replaceCache(data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(c.CachePath), ".snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), c.CachePath); err != nil {
		return err
	}
	return nil
}

func (c *Client) readCache() (*Snapshot, error) {
	info, err := os.Lstat(c.CachePath)
	if errors.Is(err, os.ErrNotExist) {
		return &Snapshot{}, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("offline cache must be a regular file")
	}
	data, err := os.ReadFile(c.CachePath)
	if err != nil {
		return nil, err
	}
	var s Snapshot
	if json.Unmarshal(data, &s) != nil || s.Version != 1 {
		return nil, errors.New("invalid saved client snapshot")
	}
	if s.CacheOwner != c.cacheOwner() {
		return nil, errors.New("saved snapshot belongs to a different gateway or key")
	}
	return &s, nil
}

func (c *Client) accessState() (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revocations, c.denied
}

func (c *Client) offlineSnapshot() (*Snapshot, error) {
	s, err := c.readCache()
	if err != nil {
		return nil, err
	}
	if _, denied := c.accessState(); denied || s.Revoked || s.Version == 0 || s.Generation == "" {
		return nil, errors.New("offline access requires a successful snapshot refresh")
	}
	return s, nil
}

func newGeneration() string {
	var generation [16]byte
	_, _ = rand.Read(generation[:])
	return hex.EncodeToString(generation[:])
}

// Only gateway failures reach this method. A direct provider refusal does
// not withdraw the gateway's authorization for other eligible providers.
func (c *Client) gatewayFailure(err error) error {
	var status *CallError
	if errors.As(err, &status) && (status.Status == 401 || status.Status == 403) {
		revoked := &Snapshot{Version: 1, CacheOwner: c.cacheOwner(), Generation: newGeneration(), Revoked: true}
		c.mu.Lock()
		c.snapshot = revoked
		c.revocations++
		c.denied = true
		c.mu.Unlock()
		if e := c.updateCache(func(*Snapshot) (*Snapshot, error) { return revoked, nil }); e != nil {
			return errors.Join(err, e)
		}
	}
	return err
}

func (c *Client) Refresh(ctx context.Context) error {
	epoch, _ := c.accessState()
	before, err := c.readCache()
	if err != nil {
		return err
	}
	answer, err := c.request(ctx, c.URL+"/v1/client-snapshot", c.Key, "chat", nil)
	if err != nil {
		return c.gatewayFailure(err)
	}
	s := Snapshot{Version: 1, CacheOwner: c.cacheOwner(), Generation: newGeneration()}
	data, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	var incoming Snapshot
	if json.Unmarshal(data, &incoming) != nil || incoming.Version != 1 || incoming.Selectors == nil || incoming.Targets == nil || incoming.ExpiresAt < 0 {
		return errors.New("unsupported client snapshot")
	}
	s.Selectors, s.Targets = incoming.Selectors, incoming.Targets
	s.FetchedUnix = float64(time.Now().Unix())
	s.ExpiresAt = int64(s.FetchedUnix) + 86400
	if incoming.ExpiresAt > 0 && incoming.ExpiresAt < s.ExpiresAt {
		s.ExpiresAt = incoming.ExpiresAt
	}
	err = c.updateCache(func(current *Snapshot) (*Snapshot, error) {
		if latest, _ := c.accessState(); latest != epoch || before.Generation != current.Generation {
			return nil, errors.New("snapshot changed during refresh")
		}
		return &s, nil
	})
	if err == nil {
		c.mu.Lock()
		if c.revocations == epoch {
			c.denied = false
		}
		c.mu.Unlock()
	}
	return err
}

func (c *Client) reserve(ctx context.Context, s *Snapshot, id string, stream bool) error {
	t := s.Targets[id]
	parsed, err := url.Parse(t.BaseURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(t.BaseURL, "\\?#") ||
		!(parsed.Scheme == "https" || parsed.Scheme == "http" && (parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "::1" || parsed.Hostname() == "localhost")) {
		return errors.New("invalid direct endpoint or insecure transport")
	}
	if c.AllowDirect != nil && !c.AllowDirect(id, t.Model, t.BaseURL) {
		return errors.New("direct target denied by application policy")
	}
	ttl, limit := c.MaxOfflineAge, c.MaxDirectAttempts
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	if limit == 0 {
		limit = 32
	}
	if ttl < 0 || ttl > 24*time.Hour || limit < 1 || limit > 32 {
		return errors.New("invalid offline limits")
	}
	usage := DirectAttempt{Target: id, Dialect: t.Dialect, Stream: stream, Limit: limit}
	err = c.updateCache(func(current *Snapshot) (*Snapshot, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now()
		fetched := time.Unix(int64(current.FetchedUnix), 0)
		if _, denied := c.accessState(); denied || current.Revoked || current.Generation != s.Generation || now.Before(fetched) || !now.Before(fetched.Add(ttl)) ||
			now.Unix() >= current.ExpiresAt || t.ExpiresAt != 0 && now.Unix() >= t.ExpiresAt {
			return nil, errors.New("offline authorization expired or changed")
		}
		if current.Attempts < 0 || current.Attempts >= limit {
			return nil, errors.New("direct attempt limit reached")
		}
		current.Attempts++
		usage.Attempt = current.Attempts
		return current, nil
	})
	if err != nil {
		return err
	}
	if c.OnDirectAttempt != nil {
		c.OnDirectAttempt(usage)
	}
	return nil
}

func noRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func dialFailure(ctx context.Context, err error) bool {
	var op *net.OpError
	return ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && errors.As(err, &op) && op.Op == "dial" && !op.Timeout()
}

// Handles pre-dispatch failures and explicit refusals of stateless text.
// Never retry delivered output, a malformed answer, or an ambiguous HTTP failure.
func canAdvance(ctx context.Context, err error, dialect string, body map[string]any) bool {
	if dialFailure(ctx, err) {
		return true
	}
	var upstream *CallError
	if !errors.As(err, &upstream) || (upstream.Status != 401 && upstream.Status != 403 && upstream.Status != 429) {
		return false
	}
	shape := make(map[string]any, len(body))
	for k, v := range body {
		if k != "stream" {
			shape[k] = v
		}
	}
	_, _, invalid := readTurns(dialect, shape)
	return invalid == nil
}

// A reverse proxy can return a gateway error even when a POST reached the
// model. Make that decision only on a separate, credential-free GET.
func (c *Client) probeGateway(ctx context.Context) (bool, error) {
	if !c.ProbeGateway {
		return false, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.URL+"/health", nil)
	if err != nil || req.URL.User != nil {
		return false, errors.New("invalid gateway health URL")
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	probe := *client
	probe.CheckRedirect = noRedirect
	probe.Jar = nil
	response, err := probe.Do(req)
	if err != nil {
		if dialFailure(probeCtx, err) {
			return true, nil
		}
		return false, err
	}
	_ = response.Body.Close()
	status := response.StatusCode
	if status >= 200 && status < 300 {
		return false, nil
	}
	refusal := &CallError{status}
	if (status == 502 || status == 503 || status == 504) && c.IsGatewayUnavailable != nil && c.IsGatewayUnavailable(refusal) {
		return true, nil
	}
	return false, refusal
}
