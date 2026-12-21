package config

import (
	"log"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultPublicProviders is the built-in public read provider chain when neither
// TWITTER_PUBLIC_PROVIDERS nor config.yaml overrides it.
var DefaultPublicProviders = []string{"x", "fxtwitter"}

// Config is the normalized runtime configuration.
type Config struct {
	Fetch struct {
		Count int `yaml:"count"`
	} `yaml:"fetch"`
	Filter struct {
		Mode            string             `yaml:"mode"`
		TopN            int                `yaml:"topN"`
		MinScore        float64            `yaml:"minScore"`
		Lang            []string           `yaml:"lang"`
		ExcludeRetweets bool               `yaml:"excludeRetweets"`
		Weights         map[string]float64 `yaml:"weights"`
	} `yaml:"filter"`
	RateLimit struct {
		RequestDelay   float64 `yaml:"requestDelay"`
		MaxRetries     int     `yaml:"maxRetries"`
		RetryBaseDelay float64 `yaml:"retryBaseDelay"`
	} `yaml:"rateLimit"`
	Public struct {
		Providers  []string            `yaml:"providers"`
		Operations map[string][]string `yaml:"operations"`
		Endpoints  map[string]string   `yaml:"endpoints"`
	} `yaml:"public"`
}

// Default returns the built-in configuration. maxCount is intentionally absent.
func Default() Config {
	cfg := Config{}
	cfg.Fetch.Count = 50
	cfg.Filter.Mode = "topN"
	cfg.Filter.TopN = 20
	cfg.Filter.MinScore = 50
	cfg.Filter.Weights = map[string]float64{
		"likes": 1, "retweets": 3, "replies": 2, "bookmarks": 5, "views_log": 0.5,
	}
	cfg.RateLimit.RequestDelay = 2.5
	cfg.RateLimit.MaxRetries = 3
	cfg.RateLimit.RetryBaseDelay = 5
	cfg.Public.Providers = append([]string(nil), DefaultPublicProviders...)
	cfg.Public.Operations = map[string][]string{}
	cfg.Public.Endpoints = map[string]string{}
	return cfg
}

// Load reads YAML from an explicit path, ./config.yaml, or the defaults.
func Load(path string) Config {
	cfg := Default()
	resolved := path
	if resolved == "" {
		if _, err := os.Stat("config.yaml"); err == nil {
			resolved = "config.yaml"
		}
	}
	if resolved == "" {
		return cfg
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		log.Printf("Failed to read config file %s: %s", resolved, err)
		return cfg
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		log.Printf("Failed to parse YAML config %s: %s", resolved, err)
		return cfg
	}
	if parsed == nil {
		return cfg
	}
	_, hasExplicitProviders := asMap(parsed["public"])["providers"]
	delete(asMap(parsed["rateLimit"]), "maxCount")
	normalized, err := yaml.Marshal(parsed)
	if err != nil {
		return cfg
	}
	if hasExplicitProviders {
		cfg.Public.Providers = nil
	}
	if err := yaml.Unmarshal(normalized, &cfg); err != nil {
		log.Printf("Failed to apply config %s: %s", resolved, err)
		return Default()
	}
	return normalize(cfg, hasExplicitProviders)
}

func normalize(cfg Config, preserveEmptyProviders bool) Config {
	base := Default()
	if cfg.Fetch.Count < 1 {
		cfg.Fetch.Count = base.Fetch.Count
	}
	switch cfg.Filter.Mode {
	case "topN", "score", "all":
	default:
		cfg.Filter.Mode = "topN"
	}
	if cfg.Filter.TopN < 1 {
		cfg.Filter.TopN = base.Filter.TopN
	}
	if cfg.Filter.MinScore == 0 {
		cfg.Filter.MinScore = base.Filter.MinScore
	}
	if cfg.Filter.Weights == nil {
		cfg.Filter.Weights = map[string]float64{}
	}
	for key, value := range base.Filter.Weights {
		if _, ok := cfg.Filter.Weights[key]; !ok {
			cfg.Filter.Weights[key] = value
		}
	}
	if cfg.RateLimit.RetryBaseDelay < 1 {
		cfg.RateLimit.RetryBaseDelay = base.RateLimit.RetryBaseDelay
	}
	if cfg.RateLimit.RequestDelay < 0 {
		cfg.RateLimit.RequestDelay = 0
	}
	if cfg.RateLimit.MaxRetries < 0 {
		cfg.RateLimit.MaxRetries = 0
	}
	if !preserveEmptyProviders && len(cfg.Public.Providers) == 0 {
		cfg.Public.Providers = append([]string(nil), base.Public.Providers...)
	} else {
		cfg.Public.Providers = cleanTokens(cfg.Public.Providers)
	}
	ops := map[string][]string{}
	for op, list := range cfg.Public.Operations {
		key := strings.ToLower(strings.TrimSpace(op))
		if key == "" {
			continue
		}
		ops[key] = cleanTokens(list)
	}
	cfg.Public.Operations = ops
	endpoints := map[string]string{}
	for name, rawURL := range cfg.Public.Endpoints {
		key := strings.ToLower(strings.TrimSpace(name))
		val := strings.TrimSpace(rawURL)
		if key != "" && val != "" {
			endpoints[key] = val
		}
	}
	cfg.Public.Endpoints = endpoints
	return cfg
}

func cleanTokens(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			if token := strings.ToLower(strings.TrimSpace(part)); token != "" {
				out = append(out, token)
			}
		}
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// PathNextTo is unused by callers; kept so tests can point at a fixture directory.
func PathNextTo(dir, name string) string { return filepath.Join(dir, name) }
