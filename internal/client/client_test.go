package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func homeResponseBody(tweetID, text string) string {
	return `{"data":{"home":{"home_timeline_urt":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
		`{"entryId":"tweet-` + tweetID + `","content":{"itemContent":{"tweet_results":{"result":{"rest_id":"` + tweetID + `","core":{"user_results":{"result":{"rest_id":"9","core":{"screen_name":"ada","name":"Ada"}}}},"legacy":{"full_text":"` + text + `"}}}}}}` +
		`]}]}}}}`
}

func searchResponseBody(tweetID, text string) string {
	return `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
		`{"entryId":"tweet-` + tweetID + `","content":{"itemContent":{"tweet_results":{"result":{"rest_id":"` + tweetID + `","core":{"user_results":{"result":{"rest_id":"9","core":{"screen_name":"jackieyoyoo","name":"Jackie"}}}},"legacy":{"full_text":"` + text + `"}}}}}}` +
		`]}]}}}}}`
}

func TestReadOnlyGetRetriesOnceOnTransientEOFAndUnexpectedEOF(t *testing.T) {
	for _, transientErr := range []error{
		&url.Error{Op: "Get", URL: "https://x.com/i/api/graphql/abc/UserByScreenName", Err: io.EOF},
		io.ErrUnexpectedEOF,
		syscall.ECONNRESET,
		net.ErrClosed,
		errors.New("http2: server sent GOAWAY and closed the connection"),
	} {
		var calls int
		var sleeps []time.Duration
		doer := doerFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, transientErr
			}
			body := `{"data":{"user":{"result":{"__typename":"User","rest_id":"9","core":{"screen_name":"ada","name":"Ada"},"legacy":{"followers_count":10,"friends_count":5,"statuses_count":3}}}}}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
		})
		api, err := New(
			Credentials{AuthToken: "alpha", CT0: "ct0a"},
			nil,
			Rate{},
			WithHTTP(doer),
			WithoutTransaction(),
			WithSleep(func(d time.Duration) { sleeps = append(sleeps, d) }),
		)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := api.User("ada")
		if err != nil {
			t.Fatalf("User GET failed for %v: %v", transientErr, err)
		}
		if calls != 2 || profile.ScreenName != "ada" {
			t.Fatalf("calls=%d profile=%#v for %v", calls, profile, transientErr)
		}
		if len(sleeps) != 1 || sleeps[0] < 150*time.Millisecond || sleeps[0] > 200*time.Millisecond {
			t.Fatalf("expected single 150-200ms retry backoff, got %v", sleeps)
		}
	}
}

func TestReadOnlyGraphQLPostRetriesOnceOnEOFWithIntactJSONBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		call func(*Client) error
	}{
		{
			name: "HomeTimeline",
			want: "/HomeTimeline",
			call: func(c *Client) error {
				tweets, err := c.Home(1, false, "")
				if err != nil {
					return err
				}
				if len(tweets) != 1 || tweets[0].ID != "101" {
					return fmt.Errorf("unexpected tweets: %#v", tweets)
				}
				return nil
			},
		},
		{
			name: "HomeLatestTimeline",
			want: "/HomeLatestTimeline",
			call: func(c *Client) error {
				tweets, err := c.FollowingFeed(1, false, "")
				if err != nil {
					return err
				}
				if len(tweets) != 1 || tweets[0].ID != "101" {
					return fmt.Errorf("unexpected tweets: %#v", tweets)
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies [][]byte
			var contentTypes []string
			doer := doerFunc(func(req *http.Request) (*http.Response, error) {
				if !strings.Contains(req.URL.Path, tc.want) {
					t.Fatalf("unexpected path %s, want %s", req.URL.Path, tc.want)
				}
				raw, rerr := io.ReadAll(req.Body)
				if rerr != nil {
					t.Fatalf("read req.Body: %v", rerr)
				}
				_ = req.Body.Close()
				bodies = append(bodies, raw)
				contentTypes = append(contentTypes, req.Header.Get("Content-Type"))
				if len(bodies) == 1 {
					return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: io.EOF}
				}
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(homeResponseBody("101", "hello home"))),
					Header:     http.Header{},
					Request:    req,
				}, nil
			})
			api, err := New(
				Credentials{AuthToken: "alpha", CT0: "ct0a"},
				nil,
				Rate{},
				WithHTTP(doer),
				WithoutTransaction(),
				WithSleep(func(time.Duration) {}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.call(api); err != nil {
				t.Fatalf("%s failed after transient EOF: %v", tc.name, err)
			}
			if len(bodies) != 2 {
				t.Fatalf("expected 2 attempts, got %d", len(bodies))
			}
			if len(bodies[0]) == 0 || !bytes.Equal(bodies[0], bodies[1]) {
				t.Fatalf("attempt 2 body corrupted or empty: len1=%d len2=%d", len(bodies[0]), len(bodies[1]))
			}
			var payload map[string]any
			if err := json.Unmarshal(bodies[1], &payload); err != nil || payload["queryId"] == nil || payload["variables"] == nil {
				t.Fatalf("attempt 2 body is not intact GraphQL JSON: %s (%v)", string(bodies[1]), err)
			}
			if contentTypes[0] != "application/json" || contentTypes[1] != "application/json" {
				t.Fatalf("unexpected Content-Type headers across retries: %v", contentTypes)
			}
		})
	}
}

func TestWriteMutationPostsDoNotRetryOnEOF(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*Client) error
	}{
		{"Like/FavoriteTweet", func(c *Client) error { return c.Like("12345") }},
		{"Unlike/UnfavoriteTweet", func(c *Client) error { return c.Unlike("12345") }},
		{"Retweet/CreateRetweet", func(c *Client) error { return c.Retweet("12345") }},
		{"Bookmark/CreateBookmark", func(c *Client) error { return c.Bookmark("12345") }},
		{"Follow/friendships", func(c *Client) error { return c.Follow("98765") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			doer := doerFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: io.EOF}
			})
			api, err := New(
				Credentials{AuthToken: "alpha", CT0: "ct0a"},
				nil,
				Rate{},
				WithHTTP(doer),
				WithoutTransaction(),
				WithSleep(func(time.Duration) {}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.call(api); err == nil {
				t.Fatalf("%s expected EOF error, got nil", tc.name)
			}
			if calls != 1 {
				t.Fatalf("%s made %d HTTP calls on EOF, want strictly 1 (no write retry)", tc.name, calls)
			}
		})
	}
}

func TestTransportRetryBoundsNonTransientSecondEOFAndCanceledContext(t *testing.T) {
	t.Run("non-transient error stops after 1 attempt", func(t *testing.T) {
		calls := 0
		doer := doerFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New("x509: certificate signed by unknown authority")
		})
		api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(doer), WithoutTransaction(), WithSleep(func(time.Duration) {}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.Home(1, false, ""); err == nil || calls != 1 {
			t.Fatalf("expected 1 call and error, got calls=%d err=%v", calls, err)
		}
	})

	t.Run("second consecutive EOF stops after 2 attempts", func(t *testing.T) {
		calls := 0
		doer := doerFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return nil, io.EOF
		})
		api, err := New(Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, Rate{}, WithHTTP(doer), WithoutTransaction(), WithSleep(func(time.Duration) {}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.Home(1, false, ""); err == nil || calls != 2 {
			t.Fatalf("expected 2 total attempts on double EOF, got calls=%d err=%v", calls, err)
		}
	})

	t.Run("canceled context does not retry on EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		doer := doerFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			cancel()
			return nil, io.EOF
		})
		api, err := New(
			Credentials{AuthToken: "alpha", CT0: "ct0a"},
			nil,
			Rate{},
			WithContext(ctx),
			WithHTTP(doer),
			WithoutTransaction(),
			WithSleep(func(time.Duration) {}),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.Home(1, false, ""); err == nil || calls != 1 {
			t.Fatalf("expected 1 call with canceled context, got calls=%d err=%v", calls, err)
		}
	})

	t.Run("pre-canceled context does not retry on EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		doer := doerFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return nil, io.EOF
		})
		api, err := New(
			Credentials{AuthToken: "alpha", CT0: "ct0a"},
			nil,
			Rate{},
			WithContext(ctx),
			WithHTTP(doer),
			WithoutTransaction(),
			WithSleep(func(time.Duration) {}),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.Home(1, false, ""); err == nil || calls != 1 {
			t.Fatalf("expected 1 call with pre-canceled context, got calls=%d err=%v", calls, err)
		}
	})
}

func TestSearchPoolFailoverAcrossFourGatedAccountsToHealthyAccount(t *testing.T) {
	list, err := accounts.ParseAccounts("gated1 ct1\ngated2 ct2\ngated3 ct3\ngated4 ct4\nhealthy ct5\n")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	pool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 10, 15, 3, 0, 0, time.UTC)
	var seenCookies []string
	doer := doerFunc(func(req *http.Request) (*http.Response, error) {
		cookie := req.Header.Get("Cookie")
		seenCookies = append(seenCookies, cookie)
		if strings.Contains(cookie, "auth_token=healthy;") {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(searchResponseBody("777", "pool failover ok"))),
				Header:     http.Header{},
				Request:    req,
			}, nil
		}
		gateErr := `{"errors":[{"code":37,"message":"InvalidArgument: ProductDisabled: Closed gate stopped execution of the pipeline (TopTabSrpDenySuspendedUsers)"}]}`
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(gateErr)),
			Header:     http.Header{},
			Request:    req,
		}, nil
	})
	api, err := New(
		Credentials{AuthToken: list[0].AuthToken, CT0: list[0].CT0},
		pool,
		Rate{},
		WithHTTP(doer),
		WithNow(func() time.Time { return fixedNow }),
		WithoutTransaction(),
		WithSleep(func(time.Duration) {}),
	)
	if err != nil {
		t.Fatal(err)
	}
	tweets, err := api.Search("golang", 1, "Top", "")
	if err != nil {
		t.Fatalf("Search expected transparent failover to healthy pooled account, got error: %v", err)
	}
	if len(tweets) != 1 || tweets[0].ID != "777" || len(seenCookies) != 5 {
		t.Fatalf("unexpected search results=%#v attempts=%d", tweets, len(seenCookies))
	}

	// Verify all 4 gated accounts have 24h SearchTimeline cooldown recorded, leaving only healthy eligible for SearchTimeline.
	verifyPool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	excluded := map[string]bool{list[4].Label: true}
	stillUncooled, err := verifyPool.AcquireAt("SearchTimeline", fixedNow.Add(12*time.Hour), excluded)
	if err != nil || stillUncooled != nil {
		t.Fatalf("expected all 4 gated accounts to remain cooled on SearchTimeline at +12h, got %#v (%v)", stillUncooled, err)
	}
	nextPick, err := verifyPool.AcquireAt("SearchTimeline", fixedNow.Add(12*time.Hour), nil)
	if err != nil || nextPick == nil || nextPick.Label != list[4].Label {
		t.Fatalf("expected healthy account to be picked on subsequent SearchTimeline, got %#v (%v)", nextPick, err)
	}
}

func TestSearchExplicitSingleAccountDoesNotFailoverOnGateError(t *testing.T) {
	calls := 0
	doer := doerFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		gateErr := `{"errors":[{"code":37,"message":"InvalidArgument: ProductDisabled: Closed gate stopped execution of the pipeline (TopTabSrpDenySuspendedUsers)"}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(gateErr)), Header: http.Header{}, Request: req}, nil
	})
	// nil pool models explicit --as / as="gated_acct" selection.
	api, err := New(
		Credentials{AuthToken: "gated_acct", CT0: "ct0g"},
		nil,
		Rate{},
		WithHTTP(doer),
		WithoutTransaction(),
		WithSleep(func(time.Duration) {}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Search("golang", 1, "Top", "")
	if err == nil || !strings.Contains(err.Error(), "TopTabSrpDenySuspendedUsers") {
		t.Fatalf("expected search gate error on explicit account, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected strictly 1 attempt with nil pool (explicit as), got %d", calls)
	}
}

func TestSearchAllPooledAccountsGatedTriesEachAtMostOnceAndCoolsEveryAccount(t *testing.T) {
	list, err := accounts.ParseAccounts("gated1 ct1\ngated2 ct2\ngated3 ct3\n")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	pool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 10, 15, 3, 0, 0, time.UTC)
	triedCookies := map[string]int{}
	totalCalls := 0
	doer := doerFunc(func(req *http.Request) (*http.Response, error) {
		totalCalls++
		triedCookies[req.Header.Get("Cookie")]++
		gateErr := `{"errors":[{"code":37,"message":"InvalidArgument: ProductDisabled: Closed gate stopped execution of the pipeline (TopTabSrpDenySuspendedUsers)"}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(gateErr)), Header: http.Header{}, Request: req}, nil
	})
	api, err := New(
		Credentials{AuthToken: list[0].AuthToken, CT0: list[0].CT0},
		pool,
		Rate{},
		WithHTTP(doer),
		WithNow(func() time.Time { return fixedNow }),
		WithoutTransaction(),
		WithSleep(func(time.Duration) {}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Search("golang", 1, "Top", "")
	if err == nil || !strings.Contains(err.Error(), "TopTabSrpDenySuspendedUsers") {
		t.Fatalf("expected clean gate error after exhausting pool, got %v", err)
	}
	if totalCalls != 3 || len(triedCookies) != 3 {
		t.Fatalf("expected each of 3 pooled accounts tried once, got total=%d byCookie=%v", totalCalls, triedCookies)
	}
	for cookie, count := range triedCookies {
		if count != 1 {
			t.Fatalf("account %q tried %d times, want 1", cookie, count)
		}
	}

	// Every account (including the final 3rd account) must now be cooled on SearchTimeline.
	verifyPool, err := accounts.New(list, statePath)
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := verifyPool.AcquireAt("SearchTimeline", fixedNow.Add(time.Hour), nil)
	if err != nil || remaining != nil {
		t.Fatalf("expected all 3 accounts (including last tried) to be cooled on SearchTimeline, got %#v (%v)", remaining, err)
	}
}
