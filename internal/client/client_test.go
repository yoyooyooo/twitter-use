package client

import (
	"encoding/base64"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/yoyooyooo/twitter-use/internal/accounts"
)

type scripted struct{ calls []script }

type script struct {
	status int
	body   string
	reset  string
}

func (s *scripted) Do(req *http.Request) (*http.Response, error) {
	if len(s.calls) == 0 {
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("no script")), Header: http.Header{}, Request: req}, nil
	}
	next := s.calls[0]
	s.calls = s.calls[1:]
	header := http.Header{}
	if next.reset != "" {
		header.Set("x-rate-limit-reset", next.reset)
	}
	return &http.Response{StatusCode: next.status, Body: io.NopCloser(strings.NewReader(next.body)), Header: header, Request: req}, nil
}

func TestSwitchesAccountOn429AndRetriesSameRequest(t *testing.T) {
	list, err := accounts.ParseAccounts("alpha ct0a\nbeta ct0b\n")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := accounts.New(list, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	transport := &scripted{calls: []script{
		{status: 429, body: "slow", reset: "4102444800"},
		{status: 200, body: `{"data":{"ok":true}}`},
	}}
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, pool, Rate{MaxRetries: 0}, WithHTTP(transport), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := api.api("https://x.com/i/api/graphql/abc/TweetDetail", http.MethodGet, nil)
	if err != nil {
		t.Fatal(err)
	}
	if data["data"] == nil {
		t.Fatalf("%#v", data)
	}
	if api.current == nil || api.current.Label != list[1].Label {
		t.Fatalf("stuck on %#v", api.current)
	}
	if len(transport.calls) != 0 {
		t.Fatal("unused script")
	}
}

func TestSearchGateCoolsOnlySearchOperationWhileKeepingOtherReadsUsable(t *testing.T) {
	list, err := accounts.ParseAccounts("alpha ct0a\nbeta ct0b\n")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	pool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	transport := &scripted{calls: []script{
		{status: 200, body: `{"errors":[{"code":37,"message":"InvalidArgument: ProductDisabled: Closed gate stopped execution of the pipeline (TopTabSrpDenySuspendedUsers)"}]}`},
		{status: 200, body: `{"data":{"ok":true}}`},
	}}
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, pool, Rate{MaxRetries: 0}, WithHTTP(transport), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := api.api("https://x.com/i/api/graphql/abc/SearchTimeline", http.MethodGet, nil)
	if err != nil {
		t.Fatal(err)
	}
	if data["data"] == nil || api.current == nil || api.current.Label != list[1].Label {
		t.Fatalf("did not switch away from suspended account: %#v", api.current)
	}

	freshPool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	searchPick, err := freshPool.Acquire("SearchTimeline")
	if err != nil || searchPick == nil || searchPick.Label != list[1].Label {
		t.Fatalf("SearchTimeline picked gated account: %#v (%v)", searchPick, err)
	}
	otherPool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	// Touch beta on TweetDetail first so LRU prefers alpha if alpha is still usable.
	if err := otherPool.Cool(list[1], "TweetDetail", float64(time.Now().Add(time.Minute).Unix())); err != nil {
		t.Fatal(err)
	}
	tweetPick, err := otherPool.Acquire("TweetDetail")
	if err != nil || tweetPick == nil || tweetPick.Label != list[0].Label {
		t.Fatalf("expected gated search account to remain usable for TweetDetail, got %#v (%v)", tweetPick, err)
	}
}

func TestGlobalSuspensionErrorBlocksAccountAcrossOperations(t *testing.T) {
	list, err := accounts.ParseAccounts("alpha ct0a\nbeta ct0b\n")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	pool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	transport := &scripted{calls: []script{
		{status: 200, body: `{"errors":[{"code":64,"message":"Your account is suspended and is not permitted to access this feature."}]}`},
		{status: 200, body: `{"data":{"ok":true}}`},
	}}
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, pool, Rate{MaxRetries: 0}, WithHTTP(transport), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.api("https://x.com/i/api/graphql/abc/TweetDetail", http.MethodGet, nil); err != nil {
		t.Fatal(err)
	}
	otherPool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	pick, err := otherPool.Acquire("UserTweets")
	if err != nil || pick == nil || pick.Label != list[1].Label {
		t.Fatalf("expected globally suspended account alpha to stay blocked on UserTweets, got %#v", pick)
	}
}

func TestTweetDetailFollowsShowMoreThreads(t *testing.T) {
	first := timelineBody("focal", "ShowMoreThreads", "more")
	reply := timelineBody("reply", "", "")
	transport := &scripted{calls: []script{{status: 200, body: first}, {status: 200, body: reply}}}
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(transport), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	tweets, err := api.TweetDetail("focal", 10, "Relevance", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tweets) != 2 || tweets[0].ID != "focal" || tweets[1].ID != "reply" {
		t.Fatalf("%#v", tweets)
	}
	if len(transport.calls) != 0 {
		t.Fatal("unused script")
	}
}

func timelineBody(id, cursorType, cursor string) string {
	cursorEntry := ""
	if cursorType != "" {
		cursorEntry = `,{"entryId":"cursor","content":{"cursorType":"` + cursorType + `","value":"` + cursor + `"}}`
	}
	return `{"data":{"tweetResult":{"result":{"timeline":{"instructions":[{"entries":[` +
		`{"entryId":"tweet-` + id + `","content":{"itemContent":{"tweet_results":{"result":{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"9","core":{"screen_name":"ada","name":"Ada"}}}},"legacy":{"full_text":"` + id + `","conversation_id_str":"focal"}}}}}}` +
		cursorEntry +
		`]}]}}}}}`
}

func TestCeiling(t *testing.T) {
	if _, err := EnforceCount(501); err == nil {
		t.Fatal("ceiling accepted 501")
	}
	if n, err := EnforceCount(500); err != nil || n != 500 {
		t.Fatal(n, err)
	}
}

func TestEmptyPagesStop(t *testing.T) {
	body := `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"entries":[{"content":{"cursorType":"Bottom","value":"c1"}}]}]}}}}}`
	next := `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"entries":[{"content":{"cursorType":"Bottom","value":"c2"}}]}]}}}}}`
	transport := &scripted{calls: []script{{status: 200, body: body}, {status: 200, body: next}}}
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(transport), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	tweets, err := api.Search("python", 10, "Latest", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tweets) != 0 || api.FetchStatus().Stop != "empty_page" || api.FetchStatus().NextCursor != "" {
		t.Fatalf("%#v %d", api.FetchStatus(), len(tweets))
	}
}

func TestUserTweetsAndRepliesUsesUserRepliesTimelineEndpoint(t *testing.T) {
	var requestedURL string
	doer := mockRoundTripper(func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		body := `{"data":{"user":{"result":{"__typename":"User","timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
			`{"entryId":"tweet-42","content":{"itemContent":{"tweet_results":{"result":{"rest_id":"42","core":{"user_results":{"result":{"rest_id":"9","core":{"screen_name":"ada","name":"Ada"}}}},"legacy":{"full_text":"reply ok","conversation_id_str":"40","in_reply_to_status_id_str":"40"}}}}}}` +
			`]}]}}}}}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
	})
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(clientFromRT(doer)), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	tweets, err := api.UserTweetsAndReplies("9", 5, "")
	if err != nil {
		t.Fatalf("UserTweetsAndReplies failed: %v", err)
	}
	if !strings.Contains(requestedURL, "/UserRepliesTimeline?") {
		t.Fatalf("expected /UserRepliesTimeline endpoint, got %s", requestedURL)
	}
	if len(tweets) != 1 || tweets[0].ID != "42" || tweets[0].InReplyToStatusID != "40" {
		t.Fatalf("unexpected parsed tweets: %#v", tweets)
	}
}

func TestClientTransactionCachesAcrossClientsAndRefreshesAfterTTL(t *testing.T) {
	resetTransactionCache()
	defer resetTransactionCache()

	rawKey := make([]byte, 48)
	for i := range rawKey {
		rawKey[i] = byte(i + 2)
	}
	keyB64 := base64.StdEncoding.EncodeToString(rawKey)
	row := "C12 24 36 48 60 72 84 96 108 120 132"
	d := "M0 0 0 00" + strings.Repeat(row, 8)
	var svgs strings.Builder
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&svgs, `<svg id="loading-x-anim-%d"><g><path d="M0 0"/><path d="%s"/></g></svg>`, i, d)
	}
	exploreHTML := `<html><head><meta name="twitter-site-verification" content="` + keyB64 + `">` +
		`<style id="loading-x-anim-css"></style>` +
		`<script>var e="https://abs.twimg.com/x-web/x-web/entry-client-test1.js";</script></head>` +
		`<body><div id="loading-x-anim-svgs">` + svgs.String() + `</div></body></html>`
	entryJS := `import{x}from"./assets/Dl5LCJnr.js";`
	dlJS := "function Qs(){return import(`./CvpApK-o.js`)}function Pve(){h.set(`x-client-transaction-id`,r)}"
	cvpJS := `parseInt(w[1], 16);parseInt(w[2], 16);parseInt(w[3], 16);parseInt(w[4], 16);`

	bootstrapHits := 0
	bootstrap := clientFromRT(func(req *http.Request) (*http.Response, error) {
		bootstrapHits++
		var body string
		switch req.URL.String() {
		case "https://x.com/explore":
			body = exploreHTML
		case "https://abs.twimg.com/x-web/x-web/entry-client-test1.js":
			body = entryJS
		case "https://abs.twimg.com/x-web/x-web/assets/Dl5LCJnr.js":
			body = dlJS
		case "https://abs.twimg.com/x-web/x-web/assets/CvpApK-o.js":
			body = cvpJS
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("missing")), Header: http.Header{}, Request: req}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
	})

	var txHeader string
	apiTransport := clientFromRT(func(req *http.Request) (*http.Response, error) {
		txHeader = req.Header.Get("X-Client-Transaction-Id")
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"ok":true}}`)), Header: http.Header{}, Request: req}, nil
	})

	clock := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }

	c1, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(apiTransport), WithBootstrap(bootstrap), WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.api("https://x.com/i/api/graphql/wx8Axy-IrFCQnwCuW2NuRA/UserRepliesTimeline", http.MethodGet, nil); err != nil {
		t.Fatal(err)
	}
	if txHeader == "" {
		t.Fatal("expected X-Client-Transaction-Id header on API call")
	}
	firstHits := bootstrapHits
	if firstHits != 4 {
		t.Fatalf("expected 4 bootstrap fetches on cold start, got %d", firstHits)
	}

	// Second Client within 45m TTL must reuse cached Generator with zero bootstrap HTTP calls.
	clock = clock.Add(10 * time.Minute)
	txHeader = ""
	c2, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(apiTransport), WithBootstrap(bootstrap), WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.api("https://x.com/i/api/graphql/abc/TweetDetail", http.MethodGet, nil); err != nil {
		t.Fatal(err)
	}
	if txHeader == "" {
		t.Fatal("expected cached X-Client-Transaction-Id header on second client")
	}
	if bootstrapHits != firstHits {
		t.Fatalf("expected 0 extra bootstrap fetches within TTL, got %d -> %d", firstHits, bootstrapHits)
	}

	// After TTL expires, next Client refreshes cleanly.
	clock = clock.Add(46 * time.Minute)
	_, err = New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(apiTransport), WithBootstrap(bootstrap), WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	if bootstrapHits != firstHits*2 {
		t.Fatalf("expected refresh after TTL expiry (%d total hits), got %d", firstHits*2, bootstrapHits)
	}
}

func TestConcurrentClientsCoalesceSingleflightTransactionInit(t *testing.T) {
	resetTransactionCache()
	defer resetTransactionCache()

	rawKey := make([]byte, 48)
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	rawKey[5] = 4
	keyB64 := base64.StdEncoding.EncodeToString(rawKey)
	row := "C12 24 36 48 60 72 84 96 108 120 132"
	d := "M0 0 0 00" + strings.Repeat(row, 8)
	var svgs strings.Builder
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&svgs, `<svg id="loading-x-anim-%d"><g><path d="M0 0"/><path d="%s"/></g></svg>`, i, d)
	}
	page := `<html><head><meta name="twitter-site-verification" content="` + keyB64 + `"></head>` +
		`<body>` + svgs.String() + `<script>"ondemand.s":"abcdef1234567890"</script></body></html>`
	ondemand := `parseInt(w[1], 16);parseInt(w[2], 16);parseInt(w[3], 16);parseInt(w[4], 16);`

	var exploreFetches atomic.Int32
	bootstrap := clientFromRT(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == "https://x.com/explore" {
			exploreFetches.Add(1)
			time.Sleep(25 * time.Millisecond)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(page)), Header: http.Header{}, Request: req}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(ondemand)), Header: http.Header{}, Request: req}, nil
	})
	noopAPI := clientFromRT(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: req}, nil
	})

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	clients := make([]*Client, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			c, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(noopAPI), WithBootstrap(bootstrap))
			if err != nil {
				t.Errorf("worker %d New failed: %v", idx, err)
				return
			}
			clients[idx] = c
		}(i)
	}
	close(start)
	wg.Wait()

	if got := exploreFetches.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced /explore bootstrap fetch across %d concurrent clients, got %d", workers, got)
	}
	for i, c := range clients {
		if c == nil || c.transaction == nil {
			t.Fatalf("worker %d missing initialized transaction generator", i)
		}
	}
}

func TestRetryQueryRecoversPastLaggingOpenAPIToScannedProBundleInOneCall(t *testing.T) {
	var triedPaths []string
	apiTransport := clientFromRT(func(req *http.Request) (*http.Response, error) {
		triedPaths = append(triedPaths, req.URL.Path)
		if strings.Contains(req.URL.Path, "/liveProID/") {
			body := `{"data":{"user":{"result":{"__typename":"User","timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[]}]}}}}}}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	})
	bootstrap := clientFromRT(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.String() {
		case "https://raw.githubusercontent.com/fa0311/twitter-openapi/refs/heads/main/src/config/placeholder.json":
			body = `{"UserRepliesTimeline":{"queryId":"laggingOpenAPIID"}}`
		case "https://x.com/explore":
			body = `<html></html>`
		case "https://pro.x.com/":
			body = `<script src="https://abs.twimg.com/gryphon-client/client-web/main.pro1a.js"></script>`
		case "https://abs.twimg.com/gryphon-client/client-web/main.pro1a.js":
			body = `{queryId:"liveProID",operationName:"UserRepliesTimeline"}`
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("missing")), Header: http.Header{}, Request: req}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
	})
	api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(apiTransport), WithBootstrap(bootstrap), WithoutTransaction(), WithSleep(func(time.Duration) {}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.UserTweetsAndReplies("9", 5, ""); err != nil {
		t.Fatalf("expected single-call recovery via pro.x.com scan, got error: %v (tried=%v)", err, triedPaths)
	}
	if len(triedPaths) != 3 || !strings.Contains(triedPaths[1], "/laggingOpenAPIID/") || !strings.Contains(triedPaths[2], "/liveProID/") {
		t.Fatalf("unexpected query retry sequence: %v", triedPaths)
	}
}

func clientFromRT(rt mockRoundTripper) Doer {
	return &http.Client{Transport: rt}
}
