package provider

import (
	"context"
	"sync"
	"time"

	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
)

// NameX is the built-in authenticated X GraphQL provider identifier.
const NameX = "x"

type xProvider struct {
	openFn func() (*client.Client, error)
	mu     sync.Mutex
	callMu sync.Mutex
	api    *client.Client
}

// NewXProvider constructs the built-in X GraphQL account-pool provider.
// The underlying client is opened lazily when an operation executes so chains
// that prefer another public source avoid unnecessary cookie or script bootstrap.
func NewXProvider(bctx BuildContext) (Provider, error) {
	return &xProvider{openFn: bctx.OpenX}, nil
}

func (p *xProvider) Name() string { return NameX }

func (p *xProvider) Supports(op Operation) bool {
	_, ok := allOperations[op]
	return ok
}

func (p *xProvider) client() (*client.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.api != nil {
		return p.api, nil
	}
	if p.openFn == nil {
		return nil, errs.Auth("X account pool is not configured")
	}
	api, err := p.openFn()
	if err != nil {
		return nil, err
	}
	p.api = api
	return api, nil
}

func (p *xProvider) User(_ context.Context, screenName string) (model.UserProfile, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return model.UserProfile{}, err
	}
	return api.User(screenName)
}

func (p *xProvider) Posts(_ context.Context, req PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	api.SetWindow(req.Since, req.Until)
	id, err := api.ResolveUserID(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	var tweets []model.Tweet
	if req.WithReplies {
		tweets, err = api.UserTweetsAndReplies(id, req.Count, req.Cursor)
	} else {
		tweets, err = api.UserTweets(id, req.Count, req.Cursor)
	}
	return tweets, api.FetchStatus(), err
}

func (p *xProvider) Search(_ context.Context, req SearchRequest) ([]model.Tweet, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	api.SetWindow(time.Time{}, time.Time{})
	tweets, err := api.Search(req.Query, req.Count, req.Product, req.Cursor)
	return tweets, api.FetchStatus(), err
}

func (p *xProvider) TweetDetail(_ context.Context, req TweetRequest) ([]model.Tweet, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	api.SetWindow(req.Since, req.Until)
	tweets, err := api.TweetDetail(req.ID, req.Count, req.Ranking, req.Cursor)
	return tweets, api.FetchStatus(), err
}

func (p *xProvider) Article(_ context.Context, id string) (model.Tweet, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return model.Tweet{}, err
	}
	return api.Article(id)
}

func (p *xProvider) Followers(_ context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	id, err := api.ResolveUserID(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	users, err := api.Followers(id, req.Count, req.Cursor)
	return users, api.FetchStatus(), err
}

func (p *xProvider) Following(_ context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	id, err := api.ResolveUserID(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	users, err := api.Following(id, req.Count, req.Cursor)
	return users, api.FetchStatus(), err
}

func (p *xProvider) Likes(_ context.Context, req LikesRequest) ([]model.Tweet, model.FetchStatus, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()
	api, err := p.client()
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	api.SetWindow(req.Since, req.Until)
	id, err := api.ResolveUserID(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	tweets, err := api.Likes(id, req.Count, req.Cursor)
	return tweets, api.FetchStatus(), err
}
