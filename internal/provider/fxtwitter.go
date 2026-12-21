package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/jsonx"
	"github.com/yoyooyooo/twitter-use/internal/model"
	"github.com/yoyooyooo/twitter-use/internal/parser"
	"github.com/yoyooyooo/twitter-use/internal/timeutil"
)

// NameFxTwitter is the built-in public FxEmbed / FxTwitter API v2 provider identifier.
const NameFxTwitter = "fxtwitter"

// FxTwitterEndpointEnv overrides the base URL for the FxTwitter API v2 provider
// (for example, to point at a self-hosted FxEmbed worker).
const FxTwitterEndpointEnv = "TWITTER_FXTWITTER_URL"

// DefaultFxTwitterBaseURL is the public FxTwitter API v2 origin.
const DefaultFxTwitterBaseURL = "https://api.fxtwitter.com"

const (
	fxDefaultUserAgent    = "twitter-use/0.1.10"
	fxTransientRetryDelay = 175 * time.Millisecond
	fxServer5xxRetryDelay = 250 * time.Millisecond
	fxPageDelay           = 60 * time.Millisecond
	fxEmptyPageLimit      = 2
)

type fxTwitterProvider struct {
	baseURL    string
	userAgent  string
	customHTTP bool
	sleep      func(time.Duration)
	customWait bool

	mu   sync.Mutex
	http client.Doer
}

// NewFxTwitterProvider constructs the unauthenticated FxTwitter API v2 provider.
func NewFxTwitterProvider(bctx BuildContext) (Provider, error) {
	rawBase := strings.TrimSpace(os.Getenv(FxTwitterEndpointEnv))
	if rawBase == "" {
		rawBase = strings.TrimSpace(bctx.Config.Public.Endpoints[NameFxTwitter])
	}
	if rawBase == "" {
		rawBase = DefaultFxTwitterBaseURL
	}
	baseURL, err := parseEndpointURL(rawBase)
	if err != nil {
		return nil, Fatal(err)
	}
	ua := strings.TrimSpace(bctx.UserAgent)
	if ua == "" {
		ua = fxDefaultUserAgent
	}
	return &fxTwitterProvider{
		baseURL:    baseURL,
		userAgent:  ua,
		http:       bctx.HTTP,
		customHTTP: bctx.HTTP != nil,
		sleep:      bctx.Sleep,
		customWait: bctx.Sleep != nil,
	}, nil
}

func parseEndpointURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errs.Input("invalid fxtwitter endpoint URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "http":
	default:
		return "", errs.Input("fxtwitter endpoint URL must use https or http")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (p *fxTwitterProvider) Name() string { return NameFxTwitter }

func (p *fxTwitterProvider) Supports(op Operation) bool {
	switch op {
	case OpUser, OpPosts, OpTweet, OpArticle, OpFollowers, OpFollowing:
		return true
	default:
		return false
	}
}

func (p *fxTwitterProvider) Search(_ context.Context, _ SearchRequest) ([]model.Tweet, model.FetchStatus, error) {
	return nil, model.FetchStatus{}, Unsupported(NameFxTwitter, OpSearch)
}

func (p *fxTwitterProvider) Likes(_ context.Context, _ LikesRequest) ([]model.Tweet, model.FetchStatus, error) {
	return nil, model.FetchStatus{}, Unsupported(NameFxTwitter, OpLikes)
}

func (p *fxTwitterProvider) User(ctx context.Context, screenName string) (model.UserProfile, error) {
	seg, err := profileSegment(screenName)
	if err != nil {
		return model.UserProfile{}, err
	}
	_, data, err := p.getJSON(ctx, "/2/profile/"+seg, nil)
	if err != nil && !isEncodedIDSegment(seg) && (errs.Code(err) == "not_found" || errs.Code(err) == "api_error") {
		// Probe the v1 profile route once on cold handle cache misses before failing.
		if _, v1Data, v1Err := p.getJSON(ctx, "/"+seg, nil); v1Err == nil {
			data = v1Data
			err = nil
		}
	}
	if err != nil {
		return model.UserProfile{}, err
	}
	userMap, _ := data["user"].(map[string]any)
	profile := parseFxUser(userMap)
	if profile == nil {
		return model.UserProfile{}, errs.NotFound("User @" + strings.TrimPrefix(strings.TrimSpace(screenName), "@") + " not found")
	}
	return *profile, nil
}

func (p *fxTwitterProvider) Article(ctx context.Context, id string) (model.Tweet, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.Tweet{}, errs.Input("tweet id is empty")
	}
	_, data, err := p.getJSON(ctx, "/2/status/"+url.PathEscape(id), nil)
	if err != nil {
		return model.Tweet{}, err
	}
	statusMap, _ := data["status"].(map[string]any)
	if statusMap == nil {
		return model.Tweet{}, errs.NotFound("Article not found: tweet_id=" + id)
	}
	tweet := parseFxStatus(statusMap, 0)
	if tweet == nil || (tweet.ArticleTitle == nil && tweet.ArticleText == nil) {
		return model.Tweet{}, errs.NotFound("Tweet " + id + " has no article content")
	}
	return *tweet, nil
}

func (p *fxTwitterProvider) Posts(ctx context.Context, req PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
	count, err := client.EnforceCount(req.Count)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	if count <= 0 {
		return nil, model.FetchStatus{Requested: 0, Returned: 0, Stop: "complete"}, nil
	}
	seg, err := profileSegment(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}

	var tweets []model.Tweet
	seen := map[string]struct{}{}
	cursor := req.Cursor
	continuation := ""
	stop := ""
	emptyPages := 0
	attempts := 0
	maxAttempts := int(math.Ceil(float64(count)/20)) + 2
	if !req.WithReplies {
		maxAttempts += 4
	}
	resolvedIDFallback := false

	for len(tweets) < count && attempts < maxAttempts {
		attempts++
		q := url.Values{}
		q.Set("count", strconv.Itoa(clampInt(count-len(tweets)+5, 20, 100)))
		// Always request FxTwitter's alternate with_replies upstream timeline
		// (which uses UserRepliesTimeline rather than the guest UserTweets bucket
		// that frequently returns HTTP 500) and filter replies locally when
		// req.WithReplies is false.
		q.Set("with_replies", "true")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		statusCode, data, callErr := p.getJSON(ctx, "/2/profile/"+seg+"/statuses", q)
		if callErr != nil && len(tweets) == 0 && !resolvedIDFallback && !isEncodedIDSegment(seg) &&
			(errs.Code(callErr) == "not_found" || errs.Code(callErr) == "api_error") {
			resolvedIDFallback = true
			if prof, uErr := p.User(ctx, req.ScreenName); uErr == nil && prof.ID != "" {
				if idSeg, sErr := profileSegment(prof.ID); sErr == nil {
					seg = idSeg
					statusCode, data, callErr = p.getJSON(ctx, "/2/profile/"+seg+"/statuses", q)
				}
			}
		}
		if callErr != nil {
			if errs.Code(callErr) == "rate_limited" && len(tweets) > 0 {
				stop = "rate_limited"
				continuation = cursor
				break
			}
			if len(tweets) > 0 && stop == "" {
				stop = errs.Code(callErr)
				continuation = cursor
			}
			return tweets, model.FetchStatus{Requested: count, Returned: len(tweets), Stop: stop, NextCursor: continuation}, callErr
		}
		if statusCode == 204 || len(data) == 0 {
			continuation = ""
			if len(tweets) >= count {
				stop = "complete"
			} else {
				stop = "source_exhausted"
			}
			break
		}

		rawResults, _ := data["results"].([]any)
		page := make([]model.Tweet, 0, len(rawResults))
		replyTargets := make([]string, 0, len(rawResults))
		for _, rawItem := range rawResults {
			obj, _ := rawItem.(map[string]any)
			if t := parseFxStatus(obj, 0); t != nil {
				page = append(page, *t)
				rtScreen := ""
				if rt, ok := obj["replying_to"].(map[string]any); ok && rt != nil {
					rtScreen = strings.TrimSpace(jsonx.String(rt["screen_name"]))
				}
				replyTargets = append(replyTargets, rtScreen)
			}
		}
		next := extractBottomCursor(data)

		added := 0
		skippedWindow := 0
		halt := false
		for idx, tweet := range page {
			if tweet.ID == "" {
				continue
			}
			if _, ok := seen[tweet.ID]; ok {
				continue
			}
			if !req.WithReplies && tweet.InReplyToStatusID != "" && !tweet.IsRetweet {
				// Preserve author self-threads (replying to own handle); skip replies to others.
				rtScreen := replyTargets[idx]
				if rtScreen == "" || !strings.EqualFold(rtScreen, tweet.Author.ScreenName) {
					seen[tweet.ID] = struct{}{}
					skippedWindow++
					continue
				}
			}
			keep, bound := timeutil.Admit(tweet.CreatedAt, req.Since, req.Until)
			if bound == "since_reached" {
				// Guard against an older pinned post sitting ahead of newer posts on page 1.
				if hasNewerPostAhead(page[idx+1:], req.Since) {
					skippedWindow++
					continue
				}
				stop = bound
				continuation = ""
				halt = true
				break
			}
			if !keep {
				skippedWindow++
				continue
			}
			seen[tweet.ID] = struct{}{}
			tweets = append(tweets, tweet)
			added++
		}
		if halt {
			break
		}
		if next == "" {
			continuation = ""
			if len(tweets) >= count {
				stop = "complete"
			} else {
				stop = "source_exhausted"
			}
			break
		}
		if next == cursor {
			continuation = ""
			stop = "cursor_stalled"
			break
		}
		continuation = next
		cursor = next
		if added == 0 && skippedWindow == 0 {
			emptyPages++
			if emptyPages >= fxEmptyPageLimit {
				continuation = ""
				stop = "empty_page"
				break
			}
		} else if added > 0 {
			emptyPages = 0
		}
		if len(tweets) < count && !p.waitPage(ctx) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return tweets, model.FetchStatus{}, errs.Network(ctxErr.Error())
			}
		}
	}

	stop = resolveStop(stop, len(tweets), count, continuation)
	if len(tweets) > count {
		tweets = tweets[:count]
	}
	return tweets, model.FetchStatus{
		Requested:  count,
		Returned:   len(tweets),
		Stop:       stop,
		NextCursor: continuation,
	}, nil
}

func (p *fxTwitterProvider) TweetDetail(ctx context.Context, req TweetRequest) ([]model.Tweet, model.FetchStatus, error) {
	ranking := req.Ranking
	if ranking == "" {
		ranking = "Relevance"
	}
	if ranking != "Relevance" && ranking != "Recency" {
		return nil, model.FetchStatus{}, errs.Input(fmt.Sprintf("ranking must be Relevance or Recency, got %s", ranking))
	}
	count, err := client.EnforceCount(req.Count)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	if count <= 0 {
		return nil, model.FetchStatus{Requested: 0, Returned: 0, Stop: "complete"}, nil
	}

	var tweets []model.Tweet
	seen := map[string]struct{}{}
	cursor := req.Cursor
	continuation := ""
	stop := ""
	emptyPages := 0
	attempts := 0
	maxAttempts := int(math.Ceil(float64(count)/20)) + 2

	for len(tweets) < count && attempts < maxAttempts {
		attempts++
		q := url.Values{}
		if ranking == "Recency" {
			q.Set("ranking_mode", "recency")
		} else {
			q.Set("ranking_mode", "likes")
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		statusCode, data, callErr := p.getJSON(ctx, "/2/conversation/"+url.PathEscape(req.ID), q)
		if callErr != nil {
			if errs.Code(callErr) == "rate_limited" && len(tweets) > 0 {
				stop = "rate_limited"
				continuation = cursor
				break
			}
			if len(tweets) > 0 && stop == "" {
				stop = errs.Code(callErr)
				continuation = cursor
			}
			return tweets, model.FetchStatus{Requested: count, Returned: len(tweets), Stop: stop, NextCursor: continuation}, callErr
		}
		if statusCode == 204 || len(data) == 0 {
			continuation = ""
			stop = "source_exhausted"
			break
		}

		var page []model.Tweet
		if attempts == 1 && req.Cursor == "" {
			var focal *model.Tweet
			if statusMap, ok := data["status"].(map[string]any); ok {
				focal = parseFxStatus(statusMap, 0)
			}
			threadItems := parseFxStatusList(data["thread"])
			replyItems := parseFxStatusList(data["replies"])
			if focal == nil && len(threadItems) == 0 && len(replyItems) == 0 {
				return nil, model.FetchStatus{}, errs.NotFound(fmt.Sprintf("No post %q", req.ID))
			}
			// Place focal first and immediate ancestors next so tight --max ceilings
			// never drop focal or break the parent chain needed by model.SplitThread.
			if focal != nil {
				page = append(page, *focal)
			}
			for i := len(threadItems) - 1; i >= 0; i-- {
				page = append(page, threadItems[i])
			}
			page = append(page, replyItems...)
		} else {
			page = parseFxStatusList(data["replies"])
			if len(page) == 0 {
				page = parseFxStatusList(data["results"])
			}
		}

		next := extractBottomCursor(data)
		added := 0
		skippedWindow := 0
		for _, tweet := range page {
			if tweet.ID == "" {
				continue
			}
			if _, ok := seen[tweet.ID]; ok {
				continue
			}
			if tweet.ID != req.ID {
				keep, _ := timeutil.Admit(tweet.CreatedAt, req.Since, req.Until)
				if !keep {
					skippedWindow++
					continue
				}
			}
			seen[tweet.ID] = struct{}{}
			tweets = append(tweets, tweet)
			added++
		}

		if next == "" {
			continuation = ""
			if len(tweets) >= count {
				stop = "complete"
			} else {
				stop = "source_exhausted"
			}
			break
		}
		if next == cursor {
			continuation = ""
			stop = "cursor_stalled"
			break
		}
		continuation = next
		cursor = next
		if added == 0 && skippedWindow == 0 {
			emptyPages++
			if emptyPages >= fxEmptyPageLimit {
				continuation = ""
				stop = "empty_page"
				break
			}
		} else if added > 0 {
			emptyPages = 0
		}
		if len(tweets) < count && !p.waitPage(ctx) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return tweets, model.FetchStatus{}, errs.Network(ctxErr.Error())
			}
		}
	}

	stop = resolveStop(stop, len(tweets), count, continuation)
	if len(tweets) > count {
		tweets = tweets[:count]
	}
	return tweets, model.FetchStatus{
		Requested:  count,
		Returned:   len(tweets),
		Stop:       stop,
		NextCursor: continuation,
	}, nil
}

func (p *fxTwitterProvider) Followers(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	return p.relations(ctx, "followers", req)
}

func (p *fxTwitterProvider) Following(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	return p.relations(ctx, "following", req)
}

func (p *fxTwitterProvider) relations(ctx context.Context, edge string, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	count, err := client.EnforceCount(req.Count)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	if count <= 0 {
		return nil, model.FetchStatus{Requested: 0, Returned: 0, Stop: "complete"}, nil
	}
	seg, err := profileSegment(req.ScreenName)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}

	var users []model.UserProfile
	seen := map[string]struct{}{}
	cursor := req.Cursor
	continuation := ""
	stop := ""
	emptyPages := 0
	attempts := 0
	maxAttempts := int(math.Ceil(float64(count)/20)) + 2
	resolvedIDFallback := false

	for len(users) < count && attempts < maxAttempts {
		attempts++
		q := url.Values{}
		q.Set("count", strconv.Itoa(clampInt(count-len(users)+5, 20, 100)))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		statusCode, data, callErr := p.getJSON(ctx, "/2/profile/"+seg+"/"+edge, q)
		if callErr != nil && len(users) == 0 && !resolvedIDFallback && !isEncodedIDSegment(seg) &&
			(errs.Code(callErr) == "not_found" || errs.Code(callErr) == "api_error") {
			resolvedIDFallback = true
			if prof, uErr := p.User(ctx, req.ScreenName); uErr == nil && prof.ID != "" {
				if idSeg, sErr := profileSegment(prof.ID); sErr == nil {
					seg = idSeg
					statusCode, data, callErr = p.getJSON(ctx, "/2/profile/"+seg+"/"+edge, q)
				}
			}
		}
		if callErr != nil {
			if errs.Code(callErr) == "rate_limited" && len(users) > 0 {
				stop = "rate_limited"
				continuation = cursor
				break
			}
			if len(users) > 0 && stop == "" {
				stop = errs.Code(callErr)
				continuation = cursor
			}
			return users, model.FetchStatus{Requested: count, Returned: len(users), Stop: stop, NextCursor: continuation}, callErr
		}
		if statusCode == 204 || len(data) == 0 {
			continuation = ""
			stop = "source_exhausted"
			break
		}

		rawList, _ := data["results"].([]any)
		next := extractBottomCursor(data)
		added := 0
		for _, raw := range rawList {
			uMap, _ := raw.(map[string]any)
			u := parseFxUser(uMap)
			if u == nil || u.ID == "" {
				continue
			}
			if _, ok := seen[u.ID]; ok {
				continue
			}
			seen[u.ID] = struct{}{}
			users = append(users, *u)
			added++
		}

		if next == "" {
			continuation = ""
			if len(users) >= count {
				stop = "complete"
			} else {
				stop = "source_exhausted"
			}
			break
		}
		if next == cursor {
			continuation = ""
			stop = "cursor_stalled"
			break
		}
		continuation = next
		cursor = next
		if added == 0 {
			emptyPages++
			if emptyPages >= fxEmptyPageLimit {
				continuation = ""
				stop = "empty_page"
				break
			}
		} else {
			emptyPages = 0
		}
		if len(users) < count && !p.waitPage(ctx) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return users, model.FetchStatus{}, errs.Network(ctxErr.Error())
			}
		}
	}

	stop = resolveStop(stop, len(users), count, continuation)
	if len(users) > count {
		users = users[:count]
	}
	return users, model.FetchStatus{
		Requested:  count,
		Returned:   len(users),
		Stop:       stop,
		NextCursor: continuation,
	}, nil
}

func (p *fxTwitterProvider) doer() (client.Doer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.http != nil {
		return p.http, nil
	}
	transport, err := client.NewTransport()
	if err != nil {
		return nil, Fatal(err)
	}
	p.http = transport
	return transport, nil
}

func (p *fxTwitterProvider) resetTransport() {
	if p.customHTTP {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if transport, err := client.NewTransport(); err == nil {
		p.http = transport
	}
}

func (p *fxTwitterProvider) getJSON(ctx context.Context, path string, query url.Values) (int, map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fullURL := p.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	transportRetries := 0
	serverRetries := 0
	for {
		doer, err := p.doer()
		if err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return 0, nil, errs.Network(err.Error())
		}
		req.Header = http.Header{
			"Accept":     {"application/json"},
			"User-Agent": {p.userAgent},
		}
		resp, err := doer.Do(req)
		if err != nil {
			if transportRetries < 1 && client.IsTransientTransportError(err, ctx) {
				if !p.waitDuration(ctx, fxTransientRetryDelay) {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return 0, nil, errs.Network(ctxErr.Error())
					}
					return 0, nil, errs.Network(err.Error())
				}
				p.resetTransport()
				transportRetries++
				continue
			}
			return 0, nil, errs.Network(err.Error())
		}
		body, err := client.ReadBody(resp)
		if err != nil {
			if transportRetries < 1 && client.IsTransientTransportError(err, ctx) {
				if !p.waitDuration(ctx, fxTransientRetryDelay) {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return 0, nil, errs.Network(ctxErr.Error())
					}
					return 0, nil, errs.Network(err.Error())
				}
				p.resetTransport()
				transportRetries++
				continue
			}
			return 0, nil, errs.Network(err.Error())
		}

		status := resp.StatusCode
		trimmed := bytes.TrimSpace(body)
		if status == 204 || (status < 400 && len(trimmed) == 0) {
			return status, map[string]any{}, nil
		}

		var parsed map[string]any
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			if status >= 400 {
				return status, nil, fxError(status, clipText(string(trimmed), 240))
			}
			return status, nil, fxError(status, "FxTwitter returned non-JSON body")
		}

		code := status
		if envCode := jsonx.Int(parsed["code"], 0); envCode >= 400 && code < 400 {
			code = envCode
		}
		if code >= 400 {
			if (code == 500 || code == 502 || code == 504) && serverRetries < 1 {
				if p.waitDuration(ctx, fxServer5xxRetryDelay) {
					serverRetries++
					continue
				}
			}
			msg := strings.TrimSpace(jsonx.String(parsed["message"]))
			if msg == "" {
				msg = strings.TrimSpace(jsonx.String(parsed["error"]))
			}
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", code)
			}
			return code, nil, fxError(code, msg)
		}
		return status, parsed, nil
	}
}

func fxError(status int, msg string) error {
	switch status {
	case 404:
		return errs.NotFound(msg)
	case 429:
		return errs.New("rate_limited", fmt.Sprintf("FxTwitter API error (HTTP 429): %s", msg))
	case 401, 403:
		return errs.New("not_authenticated", fmt.Sprintf("FxTwitter API error (HTTP %d): %s", status, msg))
	default:
		return errs.New("api_error", fmt.Sprintf("FxTwitter API error (HTTP %d): %s", status, msg))
	}
}

func (p *fxTwitterProvider) waitPage(ctx context.Context) bool {
	return p.waitDuration(ctx, fxPageDelay)
}

func (p *fxTwitterProvider) waitDuration(ctx context.Context, d time.Duration) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if p.customWait {
		p.sleep(d)
		return ctx == nil || ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	if ctx == nil {
		<-timer.C
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func profileSegment(raw string) (string, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if clean == "" || strings.ContainsAny(clean, "/ \t\r\n?#") {
		return "", errs.Input("invalid screen name")
	}
	if isNumericID(clean) {
		clean = "id:" + clean
	}
	return url.PathEscape(clean), nil
}

func isEncodedIDSegment(seg string) bool {
	lower := strings.ToLower(seg)
	return strings.HasPrefix(lower, "id:") || strings.HasPrefix(lower, "id%3a")
}

func isNumericID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func parseFxUser(u map[string]any) *model.UserProfile {
	if u == nil {
		return nil
	}
	id := jsonx.String(u["id"])
	screen := jsonx.String(u["screen_name"])
	if id == "" && screen == "" {
		return nil
	}
	website := ""
	switch w := u["website"].(type) {
	case string:
		website = strings.TrimSpace(w)
	case map[string]any:
		website = strings.TrimSpace(jsonx.String(w["url"]))
	}
	createdAt := strings.TrimSpace(jsonx.String(u["joined"]))
	if createdAt == "" {
		createdAt = strings.TrimSpace(jsonx.String(u["created_at"]))
	}
	return &model.UserProfile{
		ID:              id,
		Name:            jsonx.String(u["name"]),
		ScreenName:      screen,
		Bio:             jsonx.String(u["description"]),
		Location:        jsonx.String(u["location"]),
		URL:             website,
		FollowersCount:  jsonx.Int(u["followers"], 0),
		FollowingCount:  jsonx.Int(u["following"], 0),
		TweetsCount:     jsonx.Int(u["statuses"], 0),
		LikesCount:      jsonx.Int(u["likes"], 0),
		Verified:        extractFxVerified(u),
		ProfileImageURL: jsonx.String(u["avatar_url"]),
		CreatedAt:       createdAt,
	}
}

func extractFxVerified(u map[string]any) bool {
	if u == nil {
		return false
	}
	switch v := u["verification"].(type) {
	case bool:
		if v {
			return true
		}
	case map[string]any:
		if jsonx.Bool(v["verified"]) {
			return true
		}
	}
	return jsonx.Bool(u["verified"])
}

func parseFxStatusList(raw any) []model.Tweet {
	list, _ := raw.([]any)
	if len(list) == 0 {
		return nil
	}
	out := make([]model.Tweet, 0, len(list))
	for _, item := range list {
		obj, _ := item.(map[string]any)
		if t := parseFxStatus(obj, 0); t != nil {
			out = append(out, *t)
		}
	}
	return out
}

func parseFxStatus(s map[string]any, depth int) *model.Tweet {
	if s == nil || depth > 2 {
		return nil
	}
	id := strings.TrimSpace(jsonx.String(s["id"]))
	if id == "" {
		return nil
	}
	authorMap, _ := s["author"].(map[string]any)
	authorName := strings.TrimSpace(jsonx.String(authorMap["name"]))
	if authorName == "" {
		authorName = "Unknown"
	}
	authorScreen := strings.TrimSpace(jsonx.String(authorMap["screen_name"]))
	if authorScreen == "" {
		authorScreen = "unknown"
	}
	author := model.Author{
		ID:              jsonx.String(authorMap["id"]),
		Name:            authorName,
		ScreenName:      authorScreen,
		ProfileImageURL: jsonx.String(authorMap["avatar_url"]),
		Verified:        extractFxVerified(authorMap),
	}

	isRetweet := false
	retweetedBy := ""
	if rb, ok := s["reposted_by"].(map[string]any); ok && rb != nil {
		isRetweet = true
		retweetedBy = strings.TrimSpace(jsonx.String(rb["screen_name"]))
		if retweetedBy == "" {
			retweetedBy = "unknown"
		}
	}

	inReplyToStatusID := ""
	if rt, ok := s["replying_to"].(map[string]any); ok && rt != nil {
		inReplyToStatusID = strings.TrimSpace(jsonx.String(rt["status"]))
	} else if rts := strings.TrimSpace(jsonx.String(s["replying_to_status"])); rts != "" {
		inReplyToStatusID = rts
	}

	var quoted *model.Tweet
	quotedStatusID := ""
	if qMap, ok := s["quote"].(map[string]any); ok && qMap != nil {
		quoted = parseFxStatus(qMap, depth+1)
		if quoted != nil {
			quotedStatusID = quoted.ID
		}
	}

	var articleTitle, articleText *string
	if artMap, ok := s["article"].(map[string]any); ok && artMap != nil {
		articleTitle, articleText = parser.ArticleContent(artMap)
	}

	return &model.Tweet{
		ID:        id,
		Text:      jsonx.String(s["text"]),
		Author:    author,
		CreatedAt: jsonx.String(s["created_at"]),
		Metrics: model.Metrics{
			Likes:     jsonx.Int(s["likes"], 0),
			Retweets:  jsonx.Int(s["reposts"], 0),
			Replies:   jsonx.Int(s["replies"], 0),
			Quotes:    jsonx.Int(s["quotes"], 0),
			Views:     jsonx.Int(s["views"], 0),
			Bookmarks: jsonx.Int(s["bookmarks"], 0),
		},
		Media:             parseFxMedia(s["media"]),
		URLs:              parseFxURLs(s["raw_text"]),
		IsRetweet:         isRetweet,
		RetweetedBy:       retweetedBy,
		Lang:              jsonx.String(s["lang"]),
		QuotedTweet:       quoted,
		QuotedStatusID:    quotedStatusID,
		InReplyToStatusID: inReplyToStatusID,
		ArticleTitle:      articleTitle,
		ArticleText:       articleText,
	}
}

func parseFxMedia(raw any) []model.TweetMedia {
	mObj, _ := raw.(map[string]any)
	if mObj == nil {
		return nil
	}
	items, _ := mObj["all"].([]any)
	if len(items) == 0 {
		photos, _ := mObj["photos"].([]any)
		videos, _ := mObj["videos"].([]any)
		items = append(append([]any(nil), photos...), videos...)
	}
	if len(items) == 0 {
		return nil
	}
	out := make([]model.TweetMedia, 0, len(items))
	for _, rawItem := range items {
		item, _ := rawItem.(map[string]any)
		if item == nil {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(jsonx.String(item["type"])))
		switch kind {
		case "gif":
			kind = "animated_gif"
		case "":
			kind = "photo"
		}
		mediaURL := strings.TrimSpace(jsonx.String(item["url"]))
		if mediaURL == "" {
			mediaURL = bestFxVideoVariant(item["formats"])
		}
		if mediaURL == "" {
			continue
		}
		var wp, hp *int
		if w := jsonx.Int(item["width"], 0); w > 0 {
			wCopy := w
			wp = &wCopy
		}
		if h := jsonx.Int(item["height"], 0); h > 0 {
			hCopy := h
			hp = &hCopy
		}
		out = append(out, model.TweetMedia{
			Type:   kind,
			URL:    mediaURL,
			Width:  wp,
			Height: hp,
		})
	}
	return out
}

func bestFxVideoVariant(raw any) string {
	formats, _ := raw.([]any)
	best := ""
	bestRate := -1
	for _, fRaw := range formats {
		f, _ := fRaw.(map[string]any)
		if f == nil {
			continue
		}
		container := strings.ToLower(jsonx.String(f["container"]))
		u := strings.TrimSpace(jsonx.String(f["url"]))
		if u == "" || (container != "" && container != "mp4") {
			continue
		}
		rate := jsonx.Int(f["bitrate"], 0)
		if rate > bestRate {
			bestRate = rate
			best = u
		}
	}
	return best
}

func parseFxURLs(raw any) []string {
	rt, _ := raw.(map[string]any)
	if rt == nil {
		return []string{}
	}
	facets, _ := rt["facets"].([]any)
	out := []string{}
	seen := map[string]bool{}
	for _, fRaw := range facets {
		f, _ := fRaw.(map[string]any)
		if f == nil || strings.ToLower(jsonx.String(f["type"])) != "url" {
			continue
		}
		expanded := strings.TrimSpace(jsonx.String(f["replacement"]))
		if expanded == "" {
			expanded = strings.TrimSpace(jsonx.String(f["original"]))
		}
		if expanded != "" && !seen[expanded] {
			seen[expanded] = true
			out = append(out, expanded)
		}
	}
	return out
}

func extractBottomCursor(data map[string]any) string {
	if data == nil {
		return ""
	}
	switch cur := data["cursor"].(type) {
	case map[string]any:
		return strings.TrimSpace(jsonx.String(cur["bottom"]))
	case string:
		return strings.TrimSpace(cur)
	default:
		return ""
	}
}

func hasNewerPostAhead(rest []model.Tweet, since time.Time) bool {
	if since.IsZero() {
		return false
	}
	for _, candidate := range rest {
		_, bound := timeutil.Admit(candidate.CreatedAt, since, time.Time{})
		if bound != "since_reached" {
			return true
		}
	}
	return false
}

func resolveStop(stop string, got, count int, continuation string) string {
	if stop != "" {
		return stop
	}
	switch {
	case got >= count && continuation != "":
		return "max_count"
	case continuation != "":
		return "attempt_limit"
	case got >= count:
		return "complete"
	default:
		return "source_exhausted"
	}
}

func clampInt(val, low, high int) int {
	if val < low {
		return low
	}
	if val > high {
		return high
	}
	return val
}

func clipText(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
