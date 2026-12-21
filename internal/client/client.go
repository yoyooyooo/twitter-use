package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net"
	"strings"
	"syscall"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/yoyooyooo/twitter-use/internal/accounts"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/graphql"
	"github.com/yoyooyooo/twitter-use/internal/jsonx"
	"github.com/yoyooyooo/twitter-use/internal/model"
	"github.com/yoyooyooo/twitter-use/internal/xid"
)

const (
	absoluteMax                 = 500
	emptyPageLimit              = 2
	readOnlyTransportRetryDelay = 175 * time.Millisecond
)

var resumeStops = map[string]struct{}{"max_count": {}, "rate_limited": {}, "attempt_limit": {}}

var readOnlyPostOperations = map[string]struct{}{
	"HomeTimeline":       {},
	"HomeLatestTimeline": {},
	"Bookmarks":          {},
	"SearchTimeline":     {},
	"Followers":          {},
	"Following":          {},
	"Viewer":             {},
}

// Credentials is one login. Cookie is the full browser cookie header, if any.
type Credentials struct {
	AuthToken string
	CT0       string
	Cookie    string
}

// Rate is the retry policy. It does not cap how many items a command may request.
type Rate struct {
	RequestDelay   time.Duration
	MaxRetries     int
	RetryBaseDelay time.Duration
}

// Client talks to the X GraphQL API through a Chrome-impersonating transport.
type Client struct {
	creds       Credentials
	pool        *accounts.Pool
	current     *accounts.Account
	rate        Rate
	ctx         context.Context
	http        Doer
	customHTTP  bool
	bootstrap   Doer
	fetch       model.FetchStatus
	since       time.Time
	until       time.Time
	transaction *xid.Generator
	triedTx     bool
	sleep       func(time.Duration)
	customSleep bool
	now         func() time.Time
	tx          bool
}

// Option configures a client.
type Option func(*Client)

// WithContext attaches a request context for cancellation and retry backoff.
func WithContext(ctx context.Context) Option {
	return func(c *Client) {
		if ctx != nil {
			c.ctx = ctx
		}
	}
}

// WithHTTP replaces the transport. Tests use this.
func WithHTTP(doer Doer) Option {
	return func(c *Client) {
		c.http = doer
		c.customHTTP = doer != nil
	}
}

// WithBootstrap replaces the homepage/script bootstrap transport. Tests use this.
func WithBootstrap(doer Doer) Option { return func(c *Client) { c.bootstrap = doer } }

// WithNow replaces the clock. Tests use this.
func WithNow(fn func() time.Time) Option { return func(c *Client) { c.now = fn } }

// WithSleep replaces delays. Tests use a no-op.
func WithSleep(fn func(time.Duration)) Option {
	return func(c *Client) {
		if fn != nil {
			c.sleep = fn
			c.customSleep = true
		}
	}
}

// WithoutTransaction skips homepage transaction-id setup.
func WithoutTransaction() Option { return func(c *Client) { c.tx = false } }

// ProbeOptions extracts transport, delay, and clock overrides configured by
// Option values without opening a network transport or fetching homepage scripts.
// The returned sleep function is non-nil only when WithSleep was explicitly provided.
func ProbeOptions(opts ...Option) (Doer, func(time.Duration), func() time.Time) {
	probe := &Client{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(probe)
		}
	}
	var customSleep func(time.Duration)
	if probe.customSleep {
		customSleep = probe.sleep
	}
	return probe.http, customSleep, probe.now
}

// IsTransientTransportError reports whether err is a transient read-only
// connection drop eligible for a single retry when ctx is still active.
func IsTransientTransportError(err error, ctx context.Context) bool {
	return isTransientTransportError(err, ctx)
}

// New builds a client. A nil pool means the single login in creds.
func New(creds Credentials, pool *accounts.Pool, rate Rate, opts ...Option) (*Client, error) {
	c := &Client{
		creds: creds,
		pool:  pool,
		rate:  rate,
		ctx:   context.Background(),
		sleep: time.Sleep,
		now:   time.Now,
		tx:    true,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.http == nil {
		transport, err := newTransport()
		if err != nil {
			return nil, err
		}
		c.http = transport
	}
	if c.tx {
		c.ensureTransaction()
	}
	return c, nil
}

func (c *Client) context() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

// FetchStatus is the latest pagination record.
func (c *Client) FetchStatus() model.FetchStatus { return c.fetch }

// SetWindow limits a reverse-chronological timeline. Zero means unset.
func (c *Client) SetWindow(since, until time.Time) { c.since, c.until = since, until }

// EnforceCount rejects a request above the single ceiling.
func EnforceCount(count int) (int, error) {
	if count > absoluteMax {
		return 0, fmt.Errorf("Requested %d items, which exceeds the fetch ceiling of %d", count, absoluteMax)
	}
	return count, nil
}

func (c *Client) graphqlGet(operation string, variables map[string]any, features map[string]any, toggles map[string]any) (map[string]any, error) {
	queryID, err := graphql.Resolve(operation, true, c.fetchText)
	if err != nil {
		return nil, err
	}
	data, err := c.api(graphql.BuildURL(queryID, operation, variables, features, toggles), http.MethodGet, nil)
	if err == nil {
		return data, nil
	}
	return c.retryQuery(operation, queryID, err, func(id string) (map[string]any, error) {
		return c.api(graphql.BuildURL(id, operation, variables, features, toggles), http.MethodGet, nil)
	})
}

func (c *Client) graphqlPost(operation string, variables map[string]any, features map[string]any) (map[string]any, error) {
	queryID, err := graphql.Resolve(operation, true, c.fetchText)
	if err != nil {
		return nil, err
	}
	do := func(id string) (map[string]any, error) {
		body := map[string]any{"variables": variables, "queryId": id}
		if features != nil {
			body["features"] = features
		}
		return c.api("https://x.com/i/api/graphql/"+id+"/"+operation, http.MethodPost, body)
	}
	data, err := do(queryID)
	if err == nil {
		return data, nil
	}
	return c.retryQuery(operation, queryID, err, do)
}

func (c *Client) retryQuery(operation, queryID string, err error, do func(string) (map[string]any, error)) (map[string]any, error) {
	currentID := queryID
	currentErr := err
	for attempt := 0; attempt < 2; attempt++ {
		apiErr, ok := currentErr.(*errs.Error)
		if !ok || (apiErr.Status != 404 && apiErr.Status != 422) {
			return nil, currentErr
		}
		graphql.Invalidate(operation)
		nextID, resolveErr := graphql.Resolve(operation, false, c.fetchText)
		if resolveErr != nil {
			if attempt > 0 {
				return nil, currentErr
			}
			return nil, resolveErr
		}
		if nextID == "" || nextID == currentID {
			return nil, currentErr
		}
		data, nextErr := do(nextID)
		if nextErr == nil {
			return data, nil
		}
		currentID = nextID
		currentErr = nextErr
	}
	return nil, currentErr
}

func (c *Client) api(rawURL, method string, body map[string]any) (result map[string]any, err error) {
	defer func() { err = c.redactError(err) }()
	operation := accounts.OperationKey(rawURL)
	readOnly := isReadOnlyRequest(method, operation)
	var bodyBytes []byte
	if body != nil {
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	tried := map[string]bool{}
	if c.pool != nil && len(c.pool.Accounts) > 0 {
		account, err := c.pool.AcquireAt(operation, c.now(), tried)
		if err != nil {
			return nil, err
		}
		if account == nil {
			return nil, errs.API(429, "All pooled accounts are cooling down for "+operation)
		}
		tried[account.Label] = true
		c.use(account)
	}
	attempt := 0
	transportRetries := 0
	for {
		headers := c.headers(rawURL, method)
		var req *http.Request
		var err error
		if bodyBytes != nil {
			req, err = http.NewRequestWithContext(c.context(), method, rawURL, bytes.NewReader(bodyBytes))
			if err == nil {
				snapshot := bodyBytes
				req.ContentLength = int64(len(snapshot))
				req.GetBody = func() (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(snapshot)), nil
				}
			}
		} else {
			req, err = http.NewRequestWithContext(c.context(), method, rawURL, nil)
		}
		if err != nil {
			return nil, errs.Network(err.Error())
		}
		req.Header = headers
		resp, err := c.http.Do(req)
		if err != nil {
			if readOnly && transportRetries < 1 && isTransientTransportError(err, c.context()) {
				if !c.waitContext(readOnlyTransportRetryDelay) {
					if ctxErr := c.context().Err(); ctxErr != nil {
						return nil, errs.Network(ctxErr.Error())
					}
					return nil, errs.Network(err.Error())
				}
				c.resetDefaultTransport()
				transportRetries++
				continue
			}
			return nil, errs.Network(err.Error())
		}
		payload, err := readBody(resp)
		if err != nil {
			if readOnly && transportRetries < 1 && isTransientTransportError(err, c.context()) {
				if !c.waitContext(readOnlyTransportRetryDelay) {
					if ctxErr := c.context().Err(); ctxErr != nil {
						return nil, errs.Network(ctxErr.Error())
					}
					return nil, errs.Network(err.Error())
				}
				c.resetDefaultTransport()
				transportRetries++
				continue
			}
			return nil, errs.Network(err.Error())
		}
		status := resp.StatusCode
		emptyForbidden := status == 403 && len(bytes.TrimSpace(payload)) == 0
		if emptyForbidden && attempt < 2 {
			c.resetDefaultTransport()
			attempt++
			continue
		}
		if (status == 401 || (status == 403 && !emptyForbidden)) && c.switchAccount(operation, "auth failure", accounts.AuthBlockUntil(c.now()), true, tried) {
			attempt = 0
			transportRetries = 0
			continue
		}
		if status == 429 && c.switchAccount(operation, "429", c.cooldown(resp.Header), false, tried) {
			attempt = 0
			transportRetries = 0
			continue
		}
		if status == 429 && attempt < c.rate.MaxRetries {
			c.backoff(attempt)
			attempt++
			continue
		}
		if status >= 400 {
			if status != 404 && status != 422 && isOperationGateError(string(payload)) &&
				c.switchAccount(operation, "operation gate", accounts.GateCooldownUntil(c.now()), false, tried) {
				attempt = 0
				transportRetries = 0
				continue
			}
			return nil, errs.API(status, clip(c.redact(string(payload)), 500))
		}
		if len(bytes.TrimSpace(payload)) == 0 {
			return map[string]any{}, nil
		}
		var parsed any
		if err := json.Unmarshal(payload, &parsed); err != nil {
			return nil, errs.API(status, "Twitter API returned non-JSON: "+clip(c.redact(string(payload)), 200))
		}
		obj, _ := parsed.(map[string]any)
		if obj == nil {
			if list, ok := parsed.([]any); ok {
				return map[string]any{"_list": list}, nil
			}
			return map[string]any{}, nil
		}
		if errors, ok := obj["errors"].([]any); ok && len(errors) > 0 {
			code, message, hasCode88, hasGate, hasAuthBlock, hasRate348 := classifyGraphQLErrors(errors)
			if hasCode88 && c.switchAccount(operation, "code 88", c.cooldown(resp.Header), false, tried) {
				attempt = 0
				transportRetries = 0
				continue
			}
			if hasCode88 && attempt < c.rate.MaxRetries {
				c.backoff(attempt)
				attempt++
				continue
			}
			if hasGate && c.switchAccount(operation, "operation gate", accounts.GateCooldownUntil(c.now()), false, tried) {
				attempt = 0
				transportRetries = 0
				continue
			}
			if hasAuthBlock && c.switchAccount(operation, "account blocked", accounts.AuthBlockUntil(c.now()), true, tried) {
				attempt = 0
				transportRetries = 0
				continue
			}
			if hasRate348 || code == 348 || code == 349 {
				return nil, errs.API(429, "Rate limited: "+message+" (try again later, recommended wait: 15+ minutes)")
			}
			return nil, errs.API(0, "Twitter API returned errors: "+message)
		}
		return obj, nil
	}
}

func isReadOnlyRequest(method, operation string) bool {
	if method == http.MethodGet {
		return true
	}
	if method == http.MethodPost {
		_, ok := readOnlyPostOperations[operation]
		return ok
	}
	return false
}

func isTransientTransportError(err error, ctx context.Context) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if msg == "eof" || strings.HasSuffix(msg, ": eof") {
		return true
	}
	for _, marker := range []string{
		"unexpected eof",
		"connection reset",
		"broken pipe",
		"use of closed network connection",
		"goaway",
		"stream error:",
		"server closed idle connection",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (c *Client) waitContext(d time.Duration) bool {
	ctx := c.context()
	if ctx.Err() != nil {
		return false
	}
	if c.customSleep {
		c.sleep(d)
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func (c *Client) resetDefaultTransport() {
	if c.customHTTP {
		return
	}
	if transport, nerr := newTransport(); nerr == nil {
		c.http = transport
	}
}

func classifyGraphQLErrors(rawErrors []any) (code int, message string, hasCode88, hasGate, hasAuthBlock, hasRate348 bool) {
	for i, raw := range rawErrors {
		item, _ := raw.(map[string]any)
		msg := jsonx.String(item["message"])
		c := jsonx.Int(item["code"], 0)
		if c == 0 {
			c = jsonx.Int(jsonx.Get(item, "extensions", "code"), 0)
		}
		if i == 0 {
			message = msg
			code = c
		}
		if c == 88 {
			hasCode88 = true
		}
		if isOperationGateError(msg) {
			if !hasGate && msg != "" {
				message = msg
				code = c
			}
			hasGate = true
		}
		if isAccountAuthBlockedError(c, msg) {
			hasAuthBlock = true
		}
		if c == 348 || c == 349 {
			hasRate348 = true
		}
	}
	if message == "" {
		message = "Unknown error"
	}
	return code, message, hasCode88, hasGate, hasAuthBlock, hasRate348
}

func isOperationGateError(message string) bool {
	return strings.Contains(message, "DenySuspendedUsers") ||
		strings.Contains(message, "ProductDisabled")
}

func isAccountAuthBlockedError(code int, message string) bool {
	if code == 64 || code == 326 {
		return true
	}
	return strings.Contains(strings.ToLower(message), "account is suspended")
}

func (c *Client) switchAccount(operation, kind string, until float64, block bool, tried map[string]bool) bool {
	if c.pool == nil || c.current == nil {
		return false
	}
	current := *c.current
	if tried != nil {
		tried[current.Label] = true
	}
	var err error
	if block {
		err = c.pool.BlockAuth(current, until)
	} else {
		err = c.pool.Cool(current, operation, until)
	}
	if err != nil {
		log.Printf("account state update failed: %s", err)
		return false
	}
	if tried != nil && len(tried) >= len(c.pool.Accounts) {
		return false
	}
	next, err := c.pool.AcquireAt(operation, c.now(), tried)
	if err != nil || next == nil || next.Label == current.Label || (tried != nil && tried[next.Label]) {
		return false
	}
	if tried != nil {
		tried[next.Label] = true
	}
	c.use(next)
	log.Printf("Switched to account %s after %s on %s", next.Label, kind, operation)
	return true
}

func (c *Client) use(account *accounts.Account) {
	c.current = account
	c.creds.AuthToken = account.AuthToken
	c.creds.CT0 = account.CT0
	c.creds.Cookie = ""
}

func (c *Client) cooldown(h http.Header) float64 {
	if reset, ok := resetUnix(h); ok {
		now := float64(c.now().Unix())
		if reset > now {
			return reset
		}
		return now + 1
	}
	return accounts.DefaultCooldownUntil(c.now())
}

func (c *Client) backoff(attempt int) {
	wait := c.rate.RetryBaseDelay * time.Duration(math.Pow(2, float64(attempt)))
	wait += time.Duration(rand.Float64() * float64(2*time.Second))
	log.Printf("Rate limited, retrying in %s (attempt %d/%d)", wait, attempt+1, c.rate.MaxRetries)
	c.sleep(wait)
}

func (c *Client) fetchText(rawURL string) (text string, err error) {
	defer func() { err = c.redactError(err) }()
	// Homepage and script fetches stay off the API client. A failed
	// bootstrap otherwise poisons the connection used for GraphQL.
	transport := c.bootstrap
	if transport == nil {
		var err error
		transport, err = newBootstrap()
		if err != nil {
			return "", err
		}
		c.bootstrap = transport
	}
	req, err := c.bootstrapRequest(rawURL)
	if err != nil {
		return "", err
	}
	resp, err := transport.Do(req)
	if err != nil {
		return "", err
	}
	body, err := readBody(resp)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return string(body), nil
}

func (c *Client) bootstrapRequest(rawURL string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	if credentialURL(req.URL) {
		if cookie := c.cookieHeader(); cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
	}
	return req, nil
}

func clip(text string, n int) string {
	if len(text) <= n {
		return text
	}
	return text[:n]
}

func (c *Client) pageDelay() {
	if c.rate.RequestDelay <= 0 {
		return
	}
	factor := 0.7 + rand.Float64()*0.8
	c.sleep(time.Duration(float64(c.rate.RequestDelay) * factor))
}

func (c *Client) writeDelay() {
	c.sleep(time.Duration(1500+rand.Intn(2500)) * time.Millisecond)
}

func minCount(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func containsDigitID(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func trimAt(value string) string { return strings.TrimPrefix(strings.TrimSpace(value), "@") }
