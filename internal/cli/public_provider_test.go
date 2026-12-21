package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/provider"
)

func TestMCPZeroPooledAccountsFallsBackToFxTwitterWithoutTouchingPrimary(t *testing.T) {
	dir := t.TempDir()
	accFile := filepath.Join(dir, "accounts.json")
	stateFile := filepath.Join(dir, "account_pool.json")
	t.Setenv("TWITTER_ACCOUNTS_FILE", accFile)
	t.Setenv("TWITTER_ACCOUNT_STATE", stateFile)
	t.Setenv("TWITTER_AUTH_TOKEN", "")
	t.Setenv("TWITTER_CT0", "")
	t.Setenv(provider.ProvidersEnv, "")
	t.Setenv(provider.FxTwitterEndpointEnv, "")

	// Primary is isolated (pool: false) and all sub-accounts are quarantined (pool: false).
	rosterJSON := `{
	  "version": 1,
	  "accounts": [
	    {"alias": "main", "primary": true, "pool": false, "auth_token": "tok_primary_secret", "ct0": "ct_primary"},
	    {"alias": "sub1", "pool": false, "auth_token": "tok_sub1", "ct0": "ct_sub1"},
	    {"alias": "sub2", "pool": false, "auth_token": "tok_sub2", "ct0": "ct_sub2"}
	  ]
	}`
	if err := os.WriteFile(accFile, []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var fxCalls []string
	prevOpts := testClientOptions
	testClientOptions = []client.Option{
		client.WithoutTransaction(),
		client.WithSleep(func(time.Duration) {}),
		client.WithHTTP(funcDoer(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("Cookie"), "tok_primary_secret") {
				t.Fatalf("primary cookie leaked on public read request to %s", req.URL)
			}
			if req.URL.Host != "api.fxtwitter.com" {
				t.Fatalf("unexpected non-fxtwitter request when 0 pooled: %s", req.URL)
			}
			fxCalls = append(fxCalls, req.URL.Path+"?"+req.URL.RawQuery)
			switch req.URL.Path {
			case "/2/profile/OpenAI":
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(`{"code":200,"user":{"id":"4398","name":"OpenAI","screen_name":"OpenAI","followers":100}}`)),
				}, nil
			case "/2/profile/OpenAI/statuses":
				if req.URL.Query().Get("cursor") == "cur_p2" {
					return &http.Response{
						StatusCode: 200,
						Header:     http.Header{},
						Request:    req,
						Body:       io.NopCloser(strings.NewReader(`{"code":200,"results":[{"id":"502","text":"second page post","created_at":"Sun Dec 20 12:00:00 +0000 2026","author":{"id":"4398","name":"OpenAI","screen_name":"OpenAI"}}],"cursor":{"bottom":""}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(`{"code":200,"results":[{"id":"501","text":"first page post","created_at":"Sun Dec 20 13:00:00 +0000 2026","author":{"id":"4398","name":"OpenAI","screen_name":"OpenAI"}}],"cursor":{"bottom":"cur_p2"}}`)),
				}, nil
			case "/2/conversation/501":
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(`{"code":200,"status":{"id":"501","text":"focal","replies":1,"author":{"id":"4398","name":"OpenAI","screen_name":"OpenAI"}},"thread":[],"replies":[{"id":"509","text":"reply","replying_to":{"screen_name":"OpenAI","status":"501"},"author":{"id":"9","name":"Bob","screen_name":"bob"}}],"cursor":{"bottom":""}}`)),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(`{"code":404,"message":"NOT_FOUND"}`))}, nil
			}
		})),
	}
	defer func() { testClientOptions = prevOpts }()

	replies := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"user","arguments":{"screen_name":"OpenAI"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"posts","arguments":{"screen_name":"OpenAI","max":1}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"posts","arguments":{"screen_name":"OpenAI","max":1,"cursor":"fxtwitter:cur_p2"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tweet","arguments":{"id":"501","max":5}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search","arguments":{"query":"golang","max":1}}}`,
	)
	if len(replies) != 5 {
		t.Fatalf("expected 5 replies, got %d", len(replies))
	}

	for idx := 0; idx < 4; idx++ {
		res, _ := replies[idx]["result"].(map[string]any)
		if res["isError"] == true {
			t.Fatalf("call %d unexpectedly failed: %#v", idx+1, res)
		}
	}

	// Verify page 1 emitted fxtwitter:cur_p2 and provider="fxtwitter".
	p1Text := mcpResultText(t, replies[1])
	var p1Env map[string]any
	if err := json.Unmarshal([]byte(p1Text), &p1Env); err != nil {
		t.Fatal(err)
	}
	p1Pag, _ := p1Env["pagination"].(map[string]any)
	if p1Pag["provider"] != "fxtwitter" || p1Pag["nextCursor"] != "fxtwitter:cur_p2" {
		t.Fatalf("unexpected page 1 pagination: %#v", p1Pag)
	}

	// Verify page 2 resumed cleanly and returned post 502.
	p2Text := mcpResultText(t, replies[2])
	if !strings.Contains(p2Text, `"502"`) {
		t.Fatalf("expected post 502 on page 2, got %s", p2Text)
	}

	// Search is unsupported on FxTwitter, so 0-pooled roster still reports clean not_authenticated.
	resSearch, _ := replies[4]["result"].(map[string]any)
	if resSearch["isError"] != true {
		t.Fatalf("expected search to fail when 0 pooled accounts exist, got %#v", resSearch)
	}
	searchText := mcpResultText(t, replies[4])
	if !strings.Contains(searchText, "Account file has no pooled accounts") {
		t.Fatalf("unexpected search error payload: %s", searchText)
	}
}

func TestMCPOffloadFirstModeSkipsXForPostsAndKeepsExplicitAsPinnedToX(t *testing.T) {
	dir := t.TempDir()
	accFile := filepath.Join(dir, "accounts.json")
	stateFile := filepath.Join(dir, "account_pool.json")
	t.Setenv("TWITTER_ACCOUNTS_FILE", accFile)
	t.Setenv("TWITTER_ACCOUNT_STATE", stateFile)
	t.Setenv("TWITTER_AUTH_TOKEN", "")
	t.Setenv("TWITTER_CT0", "")
	t.Setenv(provider.ProvidersEnv, "fxtwitter,x")

	rosterJSON := `{
	  "version": 1,
	  "accounts": [
	    {"alias": "main", "primary": true, "pool": false, "auth_token": "tok_main", "ct0": "ct_main"},
	    {"alias": "spare", "pool": true, "auth_token": "tok_spare", "ct0": "ct_spare"}
	  ]
	}`
	if err := os.WriteFile(accFile, []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	xHits, fxHits := 0, 0
	prevOpts := testClientOptions
	testClientOptions = []client.Option{
		client.WithoutTransaction(),
		client.WithSleep(func(time.Duration) {}),
		client.WithHTTP(funcDoer(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "api.fxtwitter.com":
				fxHits++
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(`{"code":200,"results":[{"id":"901","text":"offloaded post","created_at":"Sun Dec 20 12:00:00 +0000 2026","author":{"id":"1","name":"Ada","screen_name":"ada"}}],"cursor":{"bottom":""}}`)),
				}, nil
			default:
				xHits++
				return &http.Response{
					StatusCode: 429,
					Header:     http.Header{},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(`{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`)),
				}, nil
			}
		})),
	}
	defer func() { testClientOptions = prevOpts }()

	replies1 := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"posts","arguments":{"screen_name":"ada","max":1}}}`,
	)
	if len(replies1) != 1 {
		t.Fatalf("expected 1 reply, got %d", len(replies1))
	}

	// Call 1 (no 'as') went directly to fxtwitter without touching X.
	res1, _ := replies1[0]["result"].(map[string]any)
	if res1["isError"] == true || fxHits != 1 || xHits != 0 {
		t.Fatalf("call 1 offload mismatch: fxHits=%d xHits=%d res=%#v", fxHits, xHits, res1)
	}

	// Call 2 (explicit as="spare") pinned strictly to X and did not failover to fxtwitter on 429.
	replies2 := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"posts","arguments":{"screen_name":"ada","max":1,"as":"spare"}}}`,
	)
	res2, _ := replies2[0]["result"].(map[string]any)
	if res2["isError"] != true || fxHits != 1 || xHits == 0 {
		t.Fatalf("call 2 explicit 'as' should hit X only and fail on 429 without fxtwitter fallback: fxHits=%d xHits=%d res=%#v", fxHits, xHits, res2)
	}
}

func TestInvalidProxyFailsFastBeforePublicFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("TWITTER_ACCOUNTS_FILE", "")
	t.Setenv("TWITTER_AUTH_TOKEN", "")
	t.Setenv("TWITTER_CT0", "")
	t.Setenv("TWITTER_PROXY", "://bad-proxy")

	replies := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"user","arguments":{"screen_name":"OpenAI"}}}`,
	)
	res, _ := replies[0]["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("expected invalid proxy to fail fast, got %#v", res)
	}
	text := mcpResultText(t, replies[0])
	if !strings.Contains(text, "invalid proxy URL in TWITTER_PROXY") {
		t.Fatalf("unexpected error message: %s", text)
	}
}

func mcpResultText(t *testing.T, reply map[string]any) string {
	t.Helper()
	res, _ := reply["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("empty content in reply: %#v", reply)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}
