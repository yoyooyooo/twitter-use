package provider

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/config"
	"github.com/yoyooyooo/twitter-use/internal/errs"
)

// BuildContext supplies shared runtime dependencies to provider factories.
type BuildContext struct {
	Config      config.Config
	PinnedChain []string
	HTTP        client.Doer
	Sleep       func(time.Duration)
	Now         func() time.Time
	UserAgent   string
	OpenX       func() (*client.Client, error)
}

// Factory constructs a Provider from BuildContext.
type Factory func(BuildContext) (Provider, error)

// Registry maps lowercase provider identifiers to their constructors.
type Registry struct {
	mu        sync.RWMutex
	factories map[string]Factory
}

// NewRegistry creates an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{factories: map[string]Factory{}}
}

// DefaultRegistry returns a registry preloaded with the built-in public read
// providers ("x" and "fxtwitter"). Additional sources can be registered onto it.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(NameX, NewXProvider)
	r.Register(NameFxTwitter, NewFxTwitterProvider)
	return r
}

// Register binds name to factory. Names are normalized to lowercase and must
// not contain ':' or ','.
func (r *Registry) Register(name string, factory Factory) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || strings.ContainsAny(key, ":,") || factory == nil {
		panic(fmt.Sprintf("invalid provider registration %q", name))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[key] = factory
}

// Has reports whether name is a registered provider.
func (r *Registry) Has(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.factories[key]
	return ok
}

// Names returns the sorted list of registered provider names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.factories))
	for k := range r.factories {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Build constructs the named provider.
func (r *Registry) Build(name string, bctx BuildContext) (Provider, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	factory, ok := r.factories[key]
	r.mu.RUnlock()
	if !ok {
		return nil, Fatal(errs.Input(fmt.Sprintf("unknown public provider %q (available: %s)", name, strings.Join(r.Names(), ", "))))
	}
	return factory(bctx)
}
