package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/yoyooyooo/twitter-use/internal/config"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
)

type stubProvider struct {
	name      string
	supported map[Operation]bool
	calls     int
	lastCur   string

	userFn  func(string) (model.UserProfile, error)
	postsFn func(PostsRequest) ([]model.Tweet, model.FetchStatus, error)
}

func (s *stubProvider) Name() string { return s.name }
func (s *stubProvider) Supports(op Operation) bool {
	if s.supported == nil {
		return true
	}
	return s.supported[op]
}
func (s *stubProvider) User(_ context.Context, screen string) (model.UserProfile, error) {
	s.calls++
	if s.userFn != nil {
		return s.userFn(screen)
	}
	return model.UserProfile{ID: "1", ScreenName: screen}, nil
}
func (s *stubProvider) Posts(_ context.Context, req PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
	s.calls++
	s.lastCur = req.Cursor
	if s.postsFn != nil {
		return s.postsFn(req)
	}
	return []model.Tweet{{ID: "10", Text: "from " + s.name}}, model.FetchStatus{
		Requested:  req.Count,
		Returned:   1,
		Stop:       "max_count",
		NextCursor: "cur_" + s.name,
	}, nil
}
func (s *stubProvider) Search(_ context.Context, _ SearchRequest) ([]model.Tweet, model.FetchStatus, error) {
	s.calls++
	return nil, model.FetchStatus{}, Unsupported(s.name, OpSearch)
}
func (s *stubProvider) TweetDetail(_ context.Context, _ TweetRequest) ([]model.Tweet, model.FetchStatus, error) {
	s.calls++
	return nil, model.FetchStatus{}, Unsupported(s.name, OpTweet)
}
func (s *stubProvider) Article(_ context.Context, _ string) (model.Tweet, error) {
	s.calls++
	return model.Tweet{}, Unsupported(s.name, OpArticle)
}
func (s *stubProvider) Followers(_ context.Context, _ RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	s.calls++
	return nil, model.FetchStatus{}, Unsupported(s.name, OpFollowers)
}
func (s *stubProvider) Following(_ context.Context, _ RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	s.calls++
	return nil, model.FetchStatus{}, Unsupported(s.name, OpFollowing)
}
func (s *stubProvider) Likes(_ context.Context, _ LikesRequest) ([]model.Tweet, model.FetchStatus, error) {
	s.calls++
	return nil, model.FetchStatus{}, Unsupported(s.name, OpLikes)
}

func TestRouterMultiSourceFailoverAndCapabilitySkip(t *testing.T) {
	t.Setenv(ProvidersEnv, "")
	reg := NewRegistry()
	pX := &stubProvider{
		name:      "x",
		supported: map[Operation]bool{OpPosts: true, OpSearch: true},
		postsFn: func(PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
			return nil, model.FetchStatus{}, errs.API(429, "pool exhausted")
		},
	}
	pFx := &stubProvider{
		name:      "fxtwitter",
		supported: map[Operation]bool{OpPosts: true, OpSearch: false},
		postsFn: func(PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
			return nil, model.FetchStatus{}, errs.New("api_error", "upstream 503")
		},
	}
	pArchive := &stubProvider{
		name:      "archive",
		supported: map[Operation]bool{OpPosts: true, OpSearch: false},
	}
	reg.Register("x", func(BuildContext) (Provider, error) { return pX, nil })
	reg.Register("fxtwitter", func(BuildContext) (Provider, error) { return pFx, nil })
	reg.Register("archive", func(BuildContext) (Provider, error) { return pArchive, nil })

	cfg := config.Default()
	cfg.Public.Providers = []string{"x", "fxtwitter", "archive"}
	router, err := NewRouter(reg, BuildContext{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	tweets, status, err := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 5})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tweets) != 1 || tweets[0].Text != "from archive" {
		t.Fatalf("unexpected tweets: %+v", tweets)
	}
	if status.Provider != "archive" || status.NextCursor != "archive:cur_archive" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if pX.calls != 1 || pFx.calls != 1 || pArchive.calls != 1 {
		t.Fatalf("calls = x:%d fx:%d archive:%d", pX.calls, pFx.calls, pArchive.calls)
	}

	// Continuation with archive:cur_archive pins strictly to archive without touching x or fxtwitter.
	_, status2, err := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 5, Cursor: status.NextCursor})
	if err != nil {
		t.Fatalf("page 2 error: %v", err)
	}
	if pX.calls != 1 || pFx.calls != 1 || pArchive.calls != 2 || pArchive.lastCur != "cur_archive" {
		t.Fatalf("cursor affinity broken: x:%d fx:%d archive:%d lastCur=%q status2=%+v", pX.calls, pFx.calls, pArchive.calls, pArchive.lastCur, status2)
	}
}

func TestRouterDoesNotFailoverOnNotFoundInvalidInputFatalOrPartialItems(t *testing.T) {
	t.Setenv(ProvidersEnv, "")
	for _, tc := range []struct {
		name               string
		partial            []model.Tweet
		err                error
		wantSecondaryCalls int
	}{
		{"not_found", nil, errs.NotFound("User @nobody not found"), 0},
		{"invalid_input", nil, errs.Input("bad screen name"), 0},
		{"fatal_config", nil, Fatal(errs.Auth("invalid proxy URL in TWITTER_PROXY")), 0},
		{"partial_items_on_429", []model.Tweet{{ID: "1"}}, errs.API(429, "mid-stream limit"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			primary := &stubProvider{
				name: "x",
				postsFn: func(PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
					return tc.partial, model.FetchStatus{Returned: len(tc.partial), Stop: "rate_limited", NextCursor: "raw_x_cur"}, tc.err
				},
			}
			secondary := &stubProvider{name: "fxtwitter"}
			reg.Register("x", func(BuildContext) (Provider, error) { return primary, nil })
			reg.Register("fxtwitter", func(BuildContext) (Provider, error) { return secondary, nil })

			router, err := NewRouter(reg, BuildContext{Config: config.Default()})
			if err != nil {
				t.Fatal(err)
			}
			items, st, gotErr := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 5})
			if gotErr == nil {
				t.Fatalf("expected error, got nil")
			}
			if secondary.calls != tc.wantSecondaryCalls {
				t.Fatalf("secondary calls = %d, want %d", secondary.calls, tc.wantSecondaryCalls)
			}
			if len(tc.partial) > 0 && (len(items) != 1 || st.NextCursor != "raw_x_cur" || st.Provider != "x") {
				t.Fatalf("partial items lost or cursor mangled: items=%+v st=%+v", items, st)
			}
		})
	}
}

func TestRouterLazyBuildSkipsUnusedXBootstrapAndRejectsUnknownProviders(t *testing.T) {
	t.Setenv(ProvidersEnv, "fxtwitter,x")
	reg := NewRegistry()
	xBuilt := false
	reg.Register("x", func(BuildContext) (Provider, error) {
		xBuilt = true
		return &stubProvider{name: "x"}, nil
	})
	reg.Register("fxtwitter", func(BuildContext) (Provider, error) {
		return &stubProvider{name: "fxtwitter"}, nil
	})

	router, err := NewRouter(reg, BuildContext{Config: config.Default()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 2}); err != nil {
		t.Fatal(err)
	}
	if xBuilt {
		t.Fatal("expected x provider not to be constructed when fxtwitter succeeds first")
	}

	t.Setenv(ProvidersEnv, "fxtwitter,unknown_src")
	if _, err := NewRouter(reg, BuildContext{Config: config.Default()}); err == nil || !strings.Contains(err.Error(), "unknown public provider") {
		t.Fatalf("expected unknown provider validation error, got %v", err)
	}
}

func TestRouterRejectsUnknownCursorPrefixAndDisabledXUnprefixedCursor(t *testing.T) {
	t.Setenv(ProvidersEnv, "fxtwitter")
	reg := DefaultRegistry()
	router, err := NewRouter(reg, BuildContext{Config: config.Default()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 2, Cursor: "typo:abc"}); errs.Code(err) != "invalid_input" {
		t.Fatalf("expected invalid_input for unknown cursor prefix, got %v", err)
	}
	if _, _, err := router.Posts(context.Background(), PostsRequest{ScreenName: "ada", Count: 2, Cursor: "raw_x_cursor"}); errs.Code(err) != "invalid_input" {
		t.Fatalf("expected invalid_input for unprefixed x cursor when x is disabled, got %v", err)
	}
}
