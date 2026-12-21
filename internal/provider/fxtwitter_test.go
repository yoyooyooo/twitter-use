package provider

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/yoyooyooo/twitter-use/internal/config"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
	"github.com/yoyooyooo/twitter-use/internal/timeutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func jsonResp(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestFxTwitterUserAndNumericIDAndZeroAuthHeaders(t *testing.T) {
	t.Setenv(FxTwitterEndpointEnv, "")
	var seenPaths []string
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected auth headers sent to fxtwitter: %v", req.Header)
		}
		if !strings.HasPrefix(req.Header.Get("User-Agent"), "twitter-use/") {
			t.Fatalf("unexpected User-Agent: %q", req.Header.Get("User-Agent"))
		}
		seenPaths = append(seenPaths, req.URL.Path)
		return jsonResp(req, 200, `{
			"code": 200,
			"user": {
				"id": "4398626122",
				"name": "OpenAI",
				"screen_name": "OpenAI",
				"description": "AI research",
				"location": "San Francisco",
				"website": {"url": "https://openai.com", "display_url": "openai.com"},
				"followers": 4500000,
				"following": 12,
				"statuses": 900,
				"likes": 45,
				"verification": {"verified": true, "type": "organization"},
				"avatar_url": "https://pbs.twimg.com/avatar.jpg",
				"joined": "Sun Dec 06 22:51:08 +0000 2015"
			}
		}`), nil
	})

	p, err := NewFxTwitterProvider(BuildContext{
		Config: config.Default(),
		HTTP:   doer,
		Sleep:  func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	u1, err := p.User(context.Background(), "@OpenAI")
	if err != nil {
		t.Fatal(err)
	}
	if u1.ID != "4398626122" || u1.URL != "https://openai.com" || !u1.Verified || u1.FollowersCount != 4500000 {
		t.Fatalf("unexpected profile: %+v", u1)
	}
	if _, err := p.User(context.Background(), "4398626122"); err != nil {
		t.Fatal(err)
	}
	if len(seenPaths) != 2 || seenPaths[0] != "/2/profile/OpenAI" || seenPaths[1] != "/2/profile/id:4398626122" {
		t.Fatalf("unexpected profile paths: %v", seenPaths)
	}
}

func TestFxTwitterPostsPaginationPinnedSinceGuardMediaAnd204(t *testing.T) {
	t.Setenv(FxTwitterEndpointEnv, "https://fx.unit.test/")
	calls := 0
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host != "fx.unit.test" {
			t.Fatalf("host = %q, want fx.unit.test", req.URL.Host)
		}
		if calls == 1 {
			// Item 0 is an old 2024 pinned post sitting ahead of Dec 20, 2026 posts.
			return jsonResp(req, 200, `{
				"code": 200,
				"results": [
					{
						"id": "100",
						"text": "old pinned post",
						"created_at": "Mon Jan 01 00:00:00 +0000 2024",
						"author": {"id": "1", "name": "Ada", "screen_name": "ada"}
					},
					{
						"id": "300",
						"text": "fresh repost with media and url",
						"created_at": "Sun Dec 20 12:00:00 +0000 2026",
						"author": {"id": "2", "name": "Bob", "screen_name": "bob"},
						"reposted_by": {"id": "1", "screen_name": "ada"},
						"likes": 42, "reposts": 7, "replies": 3, "quotes": 1, "views": 1200, "bookmarks": 9,
						"lang": "en",
						"raw_text": {"facets": [{"type": "url", "original": "https://t.co/abc", "replacement": "https://example.com/doc"}]},
						"media": {"all": [
							{"type": "gif", "url": "https://video.twimg.com/clip.mp4", "width": 640, "height": 480}
						]},
						"quote": {"id": "250", "text": "quoted body", "created_at": "Sun Dec 20 10:00:00 +0000 2026", "author": {"id": "3", "name": "Cat", "screen_name": "cat"}}
					}
				],
				"cursor": {"bottom": "page2_tok"}
			}`), nil
		}
		if req.URL.Query().Get("cursor") != "page2_tok" || req.URL.Query().Get("with_replies") != "true" {
			t.Fatalf("unexpected page 2 query: %s", req.URL.RawQuery)
		}
		return jsonResp(req, 200, `{
			"code": 200,
			"results": [
				{
					"id": "290",
					"text": "older than since cutoff",
					"created_at": "Thu Dec 10 00:00:00 +0000 2026",
					"author": {"id": "1", "name": "Ada", "screen_name": "ada"}
				}
			],
			"cursor": {"bottom": "page3_tok"}
		}`), nil
	})

	p, err := NewFxTwitterProvider(BuildContext{
		Config: config.Default(),
		HTTP:   doer,
		Sleep:  func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	since, until, err := timeutil.ParseWindow("2026-12-19", "")
	if err != nil {
		t.Fatal(err)
	}
	tweets, st, err := p.Posts(context.Background(), PostsRequest{
		ScreenName:  "ada",
		WithReplies: true,
		Count:       5,
		Since:       since,
		Until:       until,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tweets) != 1 || tweets[0].ID != "300" {
		t.Fatalf("expected pinned old post skipped and fresh post kept, got %+v", tweets)
	}
	if st.Stop != "since_reached" || st.NextCursor != "" {
		t.Fatalf("unexpected pagination status: %+v", st)
	}
	got := tweets[0]
	if !got.IsRetweet || got.RetweetedBy != "ada" || got.QuotedStatusID != "250" || got.QuotedTweet == nil {
		t.Fatalf("retweet/quote mismatch: %+v", got)
	}
	if len(got.URLs) != 1 || got.URLs[0] != "https://example.com/doc" {
		t.Fatalf("urls = %v", got.URLs)
	}
	if len(got.Media) != 1 || got.Media[0].Type != "animated_gif" || *got.Media[0].Width != 640 {
		t.Fatalf("media = %+v", got.Media)
	}
}

func TestFxTwitterConversationPreservesFocalAndAncestorsAndArticleBlocks(t *testing.T) {
	t.Setenv(FxTwitterEndpointEnv, "")
	transientHit := false
	transient500Hit := false
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !transientHit {
			transientHit = true
			return nil, io.ErrUnexpectedEOF
		}
		if !transient500Hit {
			transient500Hit = true
			return jsonResp(req, 500, `{"code": 500, "message": "upstream slot failed"}`), nil
		}
		switch req.URL.Path {
		case "/2/conversation/20":
			if gotMode := req.URL.Query().Get("ranking_mode"); gotMode != "recency" && gotMode != "likes" {
				t.Fatalf("invalid ranking_mode %q sent to fxtwitter", gotMode)
			}
			return jsonResp(req, 200, `{
				"code": 200,
				"status": {"id": "20", "text": "focal reply", "created_at": "Sun Dec 20 12:05:00 +0000 2026", "replies": 4, "replying_to": {"screen_name": "ada", "status": "15"}, "author": {"id": "1", "name": "Ada", "screen_name": "ada"}},
				"thread": [
					{"id": "10", "text": "root", "created_at": "Sun Dec 20 12:00:00 +0000 2026", "author": {"id": "1", "name": "Ada", "screen_name": "ada"}},
					{"id": "15", "text": "parent", "created_at": "Sun Dec 20 12:02:00 +0000 2026", "replying_to": {"screen_name": "ada", "status": "10"}, "author": {"id": "1", "name": "Ada", "screen_name": "ada"}},
					{"id": "20", "text": "focal reply", "created_at": "Sun Dec 20 12:05:00 +0000 2026", "replies": 4, "replying_to": {"screen_name": "ada", "status": "15"}, "author": {"id": "1", "name": "Ada", "screen_name": "ada"}}
				],
				"replies": [
					{"id": "30", "text": "other reply", "created_at": "Sun Dec 20 12:10:00 +0000 2026", "replying_to": {"screen_name": "ada", "status": "20"}, "author": {"id": "2", "name": "Bob", "screen_name": "bob"}}
				],
				"cursor": {"bottom": "conv_next"}
			}`), nil
		case "/2/status/777":
			return jsonResp(req, 200, `{
				"code": 200,
				"status": {
					"id": "777",
					"text": "https://x.com/i/article/1",
					"created_at": "Sun Dec 20 12:00:00 +0000 2026",
					"author": {"id": "1", "name": "Ada", "screen_name": "ada"},
					"article": {
						"title": "Deep Systems Note",
						"content": {
							"blocks": [
								{"type": "header-two", "text": "Architecture", "entityRanges": []},
								{"type": "unstyled", "text": "Read the spec now.", "entityRanges": [{"key": 0, "offset": 9, "length": 4}]}
							],
							"entityMap": [{"key": "0", "value": {"type": "LINK", "data": {"url": "https://docs.fxembed.com"}}}]
						}
					}
				}
			}`), nil
		case "/2/status/778":
			return jsonResp(req, 200, `{"code": 200, "status": {"id": "778", "text": "plain post", "author": {"id": "1", "screen_name": "ada"}}}`), nil
		default:
			return jsonResp(req, 404, `{"code": 404, "message": "NOT_FOUND"}`), nil
		}
	})

	p, err := NewFxTwitterProvider(BuildContext{
		Config: config.Default(),
		HTTP:   doer,
		Sleep:  func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Even under tight Count=3, focal (20) + immediate parent (15) + root (10) stay connected.
	tweets, st, err := p.TweetDetail(context.Background(), TweetRequest{ID: "20", Count: 3, Ranking: "Recency"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Stop != "max_count" || st.NextCursor != "conv_next" {
		t.Fatalf("unexpected conv status: %+v", st)
	}
	focal, ancestors, _ := model.SplitThread(tweets, "20")
	if focal == nil || focal.ID != "20" || len(ancestors) != 2 || ancestors[0].ID != "10" || ancestors[1].ID != "15" {
		t.Fatalf("thread split broken: focal=%+v ancestors=%+v", focal, ancestors)
	}

	art, err := p.Article(context.Background(), "777")
	if err != nil {
		t.Fatal(err)
	}
	if art.ArticleTitle == nil || *art.ArticleTitle != "Deep Systems Note" || art.ArticleText == nil {
		t.Fatalf("missing article title/body: %+v", art)
	}
	if !strings.Contains(*art.ArticleText, "## Architecture") || !strings.Contains(*art.ArticleText, "[spec](https://docs.fxembed.com)") {
		t.Fatalf("unexpected rendered article markdown:\n%s", *art.ArticleText)
	}

	if _, err := p.Article(context.Background(), "778"); errs.Code(err) != "not_found" {
		t.Fatalf("expected not_found on plain non-article tweet, got %v", err)
	}
}

func TestFxTwitterPostsFiltersRepliesWhenWithRepliesFalseAndResolvesColdHandleViaV1Profile(t *testing.T) {
	t.Setenv(FxTwitterEndpointEnv, "")
	doer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/2/profile/coldhandle/statuses":
			return jsonResp(req, 404, `{"code":404,"results":[],"cursor":{"top":null,"bottom":null}}`), nil
		case "/2/profile/coldhandle":
			return jsonResp(req, 404, `{"code":404,"message":"NOT_FOUND"}`), nil
		case "/coldhandle":
			return jsonResp(req, 200, `{"code":200,"user":{"id":"9988","name":"Cold","screen_name":"coldhandle"}}`), nil
		case "/2/profile/id:9988/statuses", "/2/profile/id%3A9988/statuses":
			if req.URL.Query().Get("with_replies") != "true" {
				t.Fatalf("expected with_replies=true upstream query, got %s", req.URL.RawQuery)
			}
			return jsonResp(req, 200, `{
				"code": 200,
				"results": [
					{"id": "1", "text": "reply to someone", "created_at": "Sun Dec 20 13:00:00 +0000 2026", "replying_to": {"screen_name": "other", "status": "9"}, "author": {"id": "9988", "name": "Cold", "screen_name": "coldhandle"}},
					{"id": "2", "text": "standalone post", "created_at": "Sun Dec 20 12:00:00 +0000 2026", "author": {"id": "9988", "name": "Cold", "screen_name": "coldhandle"}},
					{"id": "25", "text": "self-thread continuation", "created_at": "Sun Dec 20 11:30:00 +0000 2026", "replying_to": {"screen_name": "ColdHandle", "status": "2"}, "author": {"id": "9988", "name": "Cold", "screen_name": "coldhandle"}},
					{"id": "3", "text": "reposted reply", "created_at": "Sun Dec 20 11:00:00 +0000 2026", "replying_to": {"screen_name": "other", "status": "8"}, "reposted_by": {"id": "9988", "screen_name": "coldhandle"}, "author": {"id": "77", "name": "Orig", "screen_name": "orig"}}
				],
				"cursor": {"bottom": ""}
			}`), nil
		default:
			return jsonResp(req, 404, `{"code":404,"message":"NOT_FOUND"}`), nil
		}
	})

	p, err := NewFxTwitterProvider(BuildContext{
		Config: config.Default(),
		HTTP:   doer,
		Sleep:  func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	tweets, st, err := p.Posts(context.Background(), PostsRequest{
		ScreenName:  "coldhandle",
		WithReplies: false,
		Count:       5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tweets) != 3 || tweets[0].ID != "2" || tweets[1].ID != "25" || tweets[2].ID != "3" || st.Stop != "source_exhausted" {
		t.Fatalf("expected reply filtered and standalone+repost kept: tweets=%+v st=%+v", tweets, st)
	}
}
