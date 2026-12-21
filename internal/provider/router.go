package provider

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/yoyooyooo/twitter-use/internal/config"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
)

// Router dispatches public read operations across an ordered chain of registered
// providers with capability filtering, cursor affinity, and automatic failover.
type Router struct {
	reg          *Registry
	bctx         BuildContext
	defaultChain []string
	opChains     map[Operation][]string
	envOverride  []string

	mu        sync.Mutex
	instances map[string]Provider
}

// NewRouter validates provider chains from TWITTER_PUBLIC_PROVIDERS and
// bctx.Config.Public against reg, returning a ready-to-use Router.
func NewRouter(reg *Registry, bctx BuildContext) (*Router, error) {
	if reg == nil {
		reg = DefaultRegistry()
	}
	r := &Router{
		reg:       reg,
		bctx:      bctx,
		opChains:  map[Operation][]string{},
		instances: map[string]Provider{},
	}

	if len(bctx.PinnedChain) > 0 {
		chain, err := validateChainSlice(reg, bctx.PinnedChain)
		if err != nil {
			return nil, err
		}
		r.defaultChain = chain
		return r, nil
	}

	if rawEnv, set := os.LookupEnv(ProvidersEnv); set && strings.TrimSpace(rawEnv) != "" {
		chain, err := parseChain(reg, rawEnv)
		if err != nil {
			return nil, err
		}
		r.envOverride = chain
	}

	cfgProviders := bctx.Config.Public.Providers
	if len(cfgProviders) == 0 && len(r.envOverride) == 0 {
		return nil, errs.Input("public.providers cannot be empty")
	}
	if len(cfgProviders) > 0 {
		chain, err := validateChainSlice(reg, cfgProviders)
		if err != nil {
			return nil, err
		}
		r.defaultChain = chain
	} else {
		r.defaultChain = append([]string(nil), config.DefaultPublicProviders...)
	}

	for rawOp, rawList := range bctx.Config.Public.Operations {
		op, ok := ParseOperation(rawOp)
		if !ok {
			return nil, errs.Input(fmt.Sprintf("unknown public operation %q in config", rawOp))
		}
		if len(rawList) == 0 {
			return nil, errs.Input(fmt.Sprintf("public.operations.%s cannot be empty", op))
		}
		chain, err := validateChainSlice(reg, rawList)
		if err != nil {
			return nil, err
		}
		r.opChains[op] = chain
	}
	return r, nil
}

func parseChain(reg *Registry, raw string) ([]string, error) {
	var parts []string
	for _, token := range strings.Split(raw, ",") {
		if clean := strings.ToLower(strings.TrimSpace(token)); clean != "" {
			parts = append(parts, clean)
		}
	}
	if len(parts) == 0 {
		return nil, errs.Input(ProvidersEnv + " cannot be empty")
	}
	return validateChainSlice(reg, parts)
}

func validateChainSlice(reg *Registry, list []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, item := range list {
		name := strings.ToLower(strings.TrimSpace(item))
		if name == "" {
			continue
		}
		if !reg.Has(name) {
			return nil, errs.Input(fmt.Sprintf("unknown public provider %q (available: %s)", name, strings.Join(reg.Names(), ", ")))
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, errs.Input("public provider list cannot be empty")
	}
	return out, nil
}

// ChainFor returns the configured provider order for op (before cursor pinning).
func (r *Router) ChainFor(op Operation) []string {
	if len(r.envOverride) > 0 {
		return append([]string(nil), r.envOverride...)
	}
	if custom, ok := r.opChains[op]; ok && len(custom) > 0 {
		return append([]string(nil), custom...)
	}
	return append([]string(nil), r.defaultChain...)
}

func (r *Router) instance(name string) (Provider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.instances[name]; ok {
		return p, nil
	}
	p, err := r.reg.Build(name, r.bctx)
	if err != nil {
		return nil, err
	}
	r.instances[name] = p
	return p, nil
}

// resolveTargets determines the active candidate providers for op and decodes
// any provider-namespaced pagination cursor. When a non-empty cursor is passed,
// execution pins to the originating provider so opaque cursors never cross
// incompatible backends.
func (r *Router) resolveChain(op Operation, rawCursor string) ([]string, string, error) {
	chain := r.ChainFor(op)
	if rawCursor != "" {
		if prefix, inner, ok := strings.Cut(rawCursor, ":"); ok {
			cand := strings.ToLower(strings.TrimSpace(prefix))
			if r.reg.Has(cand) {
				if !slices.Contains(chain, cand) {
					return nil, "", errs.Input(fmt.Sprintf("cursor belongs to provider %q, which is not enabled for %s", cand, op))
				}
				if inner == "" {
					return nil, "", errs.Input("pagination cursor value after provider prefix is empty")
				}
				p, err := r.instance(cand)
				if err != nil {
					return nil, "", unwrapTypedError(err)
				}
				if !p.Supports(op) {
					return nil, "", errs.Input(fmt.Sprintf("provider %q does not support %s", cand, op))
				}
				return []string{cand}, inner, nil
			}
		}
		// Unprefixed cursors originate from the "x" provider whenever "x" is enabled.
		if slices.Contains(chain, NameX) {
			return []string{NameX}, rawCursor, nil
		}
		// If "x" is not in the chain (e.g. single custom provider), pin to the first capable provider.
		for _, name := range chain {
			p, err := r.instance(name)
			if err != nil {
				return nil, "", unwrapTypedError(err)
			}
			if p.Supports(op) {
				return []string{name}, rawCursor, nil
			}
		}
		return nil, "", errs.API(0, fmt.Sprintf("operation %q is not supported by configured public providers (%s)", op, strings.Join(chain, ", ")))
	}
	return chain, "", nil
}

func encodeCursor(providerName, cursor string) string {
	if cursor == "" || providerName == "" || providerName == NameX {
		return cursor
	}
	prefix := providerName + ":"
	if strings.HasPrefix(cursor, prefix) {
		return cursor
	}
	return prefix + cursor
}

func finalizeStatus(status model.FetchStatus, providerName string) model.FetchStatus {
	status.Provider = providerName
	status.NextCursor = encodeCursor(providerName, status.NextCursor)
	return status
}

// User fetches a public user profile across the configured provider chain.
func (r *Router) User(ctx context.Context, screenName string) (model.UserProfile, string, error) {
	items, st, err := runPaged(ctx, r, OpUser, "", func(p Provider, _ string) ([]model.UserProfile, model.FetchStatus, error) {
		u, callErr := p.User(ctx, screenName)
		if callErr != nil {
			return nil, model.FetchStatus{}, callErr
		}
		return []model.UserProfile{u}, model.FetchStatus{Requested: 1, Returned: 1, Stop: "complete"}, nil
	})
	if err != nil || len(items) == 0 {
		return model.UserProfile{}, "", err
	}
	return items[0], st.Provider, nil
}

// Article fetches a long-form X Article across the configured provider chain.
func (r *Router) Article(ctx context.Context, id string) (model.Tweet, string, error) {
	items, st, err := runPaged(ctx, r, OpArticle, "", func(p Provider, _ string) ([]model.Tweet, model.FetchStatus, error) {
		t, callErr := p.Article(ctx, id)
		if callErr != nil {
			return nil, model.FetchStatus{}, callErr
		}
		return []model.Tweet{t}, model.FetchStatus{Requested: 1, Returned: 1, Stop: "complete"}, nil
	})
	if err != nil || len(items) == 0 {
		return model.Tweet{}, "", err
	}
	return items[0], st.Provider, nil
}

// Posts fetches a public user's posts timeline across the configured provider chain.
func (r *Router) Posts(ctx context.Context, req PostsRequest) ([]model.Tweet, model.FetchStatus, error) {
	return runPaged(ctx, r, OpPosts, req.Cursor, func(p Provider, cur string) ([]model.Tweet, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.Posts(ctx, sub)
	})
}

// Search runs a public post search across the configured provider chain.
func (r *Router) Search(ctx context.Context, req SearchRequest) ([]model.Tweet, model.FetchStatus, error) {
	return runPaged(ctx, r, OpSearch, req.Cursor, func(p Provider, cur string) ([]model.Tweet, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.Search(ctx, sub)
	})
}

// TweetDetail fetches a post and its conversation thread across the configured provider chain.
func (r *Router) TweetDetail(ctx context.Context, req TweetRequest) ([]model.Tweet, model.FetchStatus, error) {
	return runPaged(ctx, r, OpTweet, req.Cursor, func(p Provider, cur string) ([]model.Tweet, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.TweetDetail(ctx, sub)
	})
}

// Likes fetches liked posts for a public screen name across the configured provider chain.
func (r *Router) Likes(ctx context.Context, req LikesRequest) ([]model.Tweet, model.FetchStatus, error) {
	return runPaged(ctx, r, OpLikes, req.Cursor, func(p Provider, cur string) ([]model.Tweet, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.Likes(ctx, sub)
	})
}

// Followers fetches public followers of an account across the configured provider chain.
func (r *Router) Followers(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	return runPaged(ctx, r, OpFollowers, req.Cursor, func(p Provider, cur string) ([]model.UserProfile, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.Followers(ctx, sub)
	})
}

// Following fetches public accounts followed by an account across the configured provider chain.
func (r *Router) Following(ctx context.Context, req RelationRequest) ([]model.UserProfile, model.FetchStatus, error) {
	return runPaged(ctx, r, OpFollowing, req.Cursor, func(p Provider, cur string) ([]model.UserProfile, model.FetchStatus, error) {
		sub := req
		sub.Cursor = cur
		return p.Following(ctx, sub)
	})
}

func runPaged[T any](
	ctx context.Context,
	r *Router,
	op Operation,
	rawCursor string,
	call func(Provider, string) ([]T, model.FetchStatus, error),
) ([]T, model.FetchStatus, error) {
	chain, decodedCursor, err := r.resolveChain(op, rawCursor)
	if err != nil {
		return nil, model.FetchStatus{}, err
	}
	var lastErr error
	var prevFailedProvider string
	attempted := 0
	for _, name := range chain {
		p, buildErr := r.instance(name)
		if buildErr != nil {
			return nil, model.FetchStatus{}, unwrapTypedError(buildErr)
		}
		if !p.Supports(op) {
			continue
		}
		if prevFailedProvider != "" && lastErr != nil {
			log.Printf("Public %s read via %s failed (%v); falling over to %s", op, prevFailedProvider, lastErr, p.Name())
		}
		attempted++
		items, status, callErr := call(p, decodedCursor)
		if callErr == nil {
			return items, finalizeStatus(status, p.Name()), nil
		}
		unwrapped := unwrapTypedError(callErr)
		// Never switch providers mid-stream after partial items were already collected.
		if len(items) > 0 {
			return items, finalizeStatus(status, p.Name()), unwrapped
		}
		lastErr = unwrapped
		prevFailedProvider = p.Name()
		if !shouldFailover(ctx, callErr) {
			return nil, finalizeStatus(status, p.Name()), lastErr
		}
	}
	if attempted == 0 {
		return nil, model.FetchStatus{}, errs.API(0, fmt.Sprintf("operation %q is not supported by configured public providers (%s)", op, strings.Join(chain, ", ")))
	}
	return nil, model.FetchStatus{}, lastErr
}
