package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDefaultPublicConfig(t *testing.T) {
	cfg := Default()
	if !slices.Equal(cfg.Public.Providers, []string{"x", "fxtwitter"}) {
		t.Fatalf("default providers = %v", cfg.Public.Providers)
	}
}

func TestLoadPublicProvidersOperationsAndEndpoints(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yamlText := `
public:
  providers:
    - FxTwitter
    - X
  operations:
    Posts: [fxtwitter]
    SEARCH: ["x"]
  endpoints:
    FxTwitter: " https://fx.example.internal "
`
	if err := os.WriteFile(path, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Load(path)
	if !slices.Equal(cfg.Public.Providers, []string{"fxtwitter", "x"}) {
		t.Fatalf("providers = %v", cfg.Public.Providers)
	}
	if !slices.Equal(cfg.Public.Operations["posts"], []string{"fxtwitter"}) {
		t.Fatalf("operations.posts = %v", cfg.Public.Operations["posts"])
	}
	if !slices.Equal(cfg.Public.Operations["search"], []string{"x"}) {
		t.Fatalf("operations.search = %v", cfg.Public.Operations["search"])
	}
	if got := cfg.Public.Endpoints["fxtwitter"]; got != "https://fx.example.internal" {
		t.Fatalf("endpoints.fxtwitter = %q", got)
	}
}

func TestLoadPreservesExplicitEmptyProvidersForValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("public:\n  providers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Load(path)
	if len(cfg.Public.Providers) != 0 {
		t.Fatalf("expected empty providers slice when explicitly configured empty, got %v", cfg.Public.Providers)
	}
}
