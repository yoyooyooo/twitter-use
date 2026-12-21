// Package provider routes public X (Twitter) read operations across an ordered
// chain of interchangeable data sources (for example, the authenticated X
// account pool and public unauthenticated APIs such as FxTwitter).
//
// Identity-bound reads (whoami, home, bookmarks, own profile/posts/likes) and
// all write operations never enter this package.
package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
)

// ProvidersEnv overrides the configured public read provider chain with a
// comma-separated list (for example, "x,fxtwitter" or "fxtwitter,x").
const ProvidersEnv = "TWITTER_PUBLIC_PROVIDERS"

// Operation identifies one public read capability.
type Operation string

const (
	OpSearch    Operation = "search"
	OpUser      Operation = "user"
	OpPosts     Operation = "posts"
	OpTweet     Operation = "tweet"
	OpArticle   Operation = "article"
	OpFollowers Operation = "followers"
	OpFollowing Operation = "following"
	OpLikes     Operation = "likes"
)

var allOperations = map[Operation]struct{}{
	OpSearch:    {},
	OpUser:      {},
	OpPosts:     {},
	OpTweet:     {},
	OpArticle:   {},
	OpFollowers: {},
	OpFollowing: {},
	OpLikes:     {},
}

// ParseOperation normalizes and validates an operation name.
func ParseOperation(raw string) (Operation, bool) {
	op := Operation(strings.ToLower(strings.TrimSpace(raw)))
	_, ok := allOperations[op]
	return op, ok
}

// PostsRequest describes a public user timeline read.
type PostsRequest struct {
	ScreenName  string
	WithReplies bool
	Count       int
	Cursor      string
	Since       time.Time
	Until       time.Time
}

// SearchRequest describes a public post search query.
type SearchRequest struct {
	Query   string
	Product string
	Count   int
	Cursor  string
}

// TweetRequest describes a public post detail and reply-tree read.
type TweetRequest struct {
	ID      string
	Count   int
	Ranking string
	Cursor  string
	Since   time.Time
	Until   time.Time
}

// RelationRequest describes a public followers or following list read.
type RelationRequest struct {
	ScreenName string
	Count      int
	Cursor     string
}

// LikesRequest describes a public user likes read.
type LikesRequest struct {
	ScreenName string
	Count      int
	Cursor     string
	Since      time.Time
	Until      time.Time
}

// Provider is one interchangeable public read data source.
type Provider interface {
	// Name returns the stable lowercase identifier used in config chains and
	// pagination cursor prefixes (for example, "x" or "fxtwitter").
	Name() string

	// Supports reports whether this source implements op. The router skips
	// unsupported sources without network I/O.
	Supports(op Operation) bool

	User(ctx context.Context, screenName string) (model.UserProfile, error)
	Posts(ctx context.Context, req PostsRequest) ([]model.Tweet, model.FetchStatus, error)
	Search(ctx context.Context, req SearchRequest) ([]model.Tweet, model.FetchStatus, error)
	TweetDetail(ctx context.Context, req TweetRequest) ([]model.Tweet, model.FetchStatus, error)
	Article(ctx context.Context, id string) (model.Tweet, error)
	Followers(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error)
	Following(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error)
	Likes(ctx context.Context, req LikesRequest) ([]model.Tweet, model.FetchStatus, error)
}

// fatalError wraps configuration or local validation failures that must abort
// immediately rather than falling over to secondary providers.
type fatalError struct {
	err error
}

func (f *fatalError) Error() string { return f.err.Error() }
func (f *fatalError) Unwrap() error { return f.err }

// Fatal marks err as non-retriable across providers (for example, a malformed
// accounts.json file or an invalid TWITTER_PROXY setting).
func Fatal(err error) error {
	if err == nil {
		return nil
	}
	return &fatalError{err: err}
}

// IsFatal reports whether err was marked Fatal.
func IsFatal(err error) bool {
	var target *fatalError
	return errors.As(err, &target)
}

func unwrapTypedError(err error) error {
	var target *fatalError
	if errors.As(err, &target) && target.err != nil {
		return target.err
	}
	return err
}

// Unsupported returns a typed error when a provider does not implement op.
func Unsupported(providerName string, op Operation) error {
	return errs.API(0, fmt.Sprintf("provider %q does not support %s", providerName, op))
}

func shouldFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if IsFatal(err) {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch errs.Code(unwrapTypedError(err)) {
	case "invalid_input", "not_found":
		return false
	default:
		return true
	}
}
