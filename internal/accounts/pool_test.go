package accounts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigDirIsOurs(t *testing.T) {
	if filepath.Base(ConfigDir()) != ".twitter-use" {
		t.Fatal(ConfigDir())
	}
	if filepath.Base(DefaultAccountsFile()) != "accounts.json" || filepath.Base(DefaultStateFile()) != "account_pool.json" {
		t.Fatal(DefaultAccountsFile(), DefaultStateFile())
	}
	if strings.Contains(ConfigDir(), "twitter-cli") {
		t.Fatal(ConfigDir())
	}
}

func TestParseAndStickyPool(t *testing.T) {
	list, err := ParseAccounts("# comment\n\nalpha ct0a\nbeta ct0b\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Label == list[1].Label || len(list[0].Label) != 12 {
		t.Fatalf("labels = %#v", list)
	}
	if _, err := ParseAccounts("alpha ct0a\nalpha ct0b\n"); err == nil {
		t.Fatal("duplicate token was accepted")
	}
	dir := t.TempDir()
	pool, err := New(list, filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := pool.Acquire("TweetDetail")
	if err != nil || first == nil || first.Label != list[0].Label {
		t.Fatalf("first = %#v %v", first, err)
	}
	again, err := pool.Acquire("TweetDetail")
	if err != nil || again.Label != first.Label {
		t.Fatalf("sticky = %#v", again)
	}
	if err := pool.Cool(*first, "TweetDetail", 1e12); err != nil {
		t.Fatal(err)
	}
	next, err := pool.Acquire("TweetDetail")
	if err != nil || next.Label != list[1].Label {
		t.Fatalf("rotated = %#v", next)
	}
	raw, err := os.ReadFile(pool.State)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "alpha") || strings.Contains(string(raw), "ct0") {
		t.Fatalf("state stored a credential: %s", raw)
	}
}

func TestExplicitMissingFileDoesNotFallBack(t *testing.T) {
	t.Setenv(FileEnv, filepath.Join(t.TempDir(), "missing.txt"))
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("missing explicit pool file fell through")
	}
}

func TestPoolPathOverridesDoNotNeedHomeDirectory(t *testing.T) {
	dir := t.TempDir()
	// A file in place of HOME makes accidental default-path access fail.
	home := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(home, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	accountPath := filepath.Join(dir, "private", "accounts.txt")
	statePath := filepath.Join(dir, "state", "account_pool.json")
	if err := os.MkdirAll(filepath.Dir(accountPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(accountPath, []byte("alpha ct0a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(FileEnv, accountPath)
	t.Setenv(StateEnv, statePath)
	pool, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	account, err := pool.Acquire("TweetDetail")
	if err != nil || account == nil || account.Label != Label("alpha") {
		t.Fatalf("acquire = %v, %v", account, err)
	}
	if pool.State != statePath {
		t.Fatalf("state path = %q, want %q", pool.State, statePath)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatal(err)
	}
}

func TestJSONRosterRolesAndSelector(t *testing.T) {
	text := `{
	  "version": 1,
	  "accounts": [
	    {"alias": "main", "primary": true, "auth_token": "alpha", "ct0": "ct0a"},
	    {"alias": "spare", "auth_token": "beta", "ct0": "ct0b"},
	    {"auth_token": "gamma", "ct0": "ct0c", "pool": false}
	  ]
	}`
	list, err := ParseConfig(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || !list[0].Primary || list[0].Pool || !list[1].Pool || list[1].Primary || list[2].Pool {
		t.Fatalf("roles = %#v", list)
	}
	roster := &Roster{Accounts: list, State: filepath.Join(t.TempDir(), "state.json")}
	if roster.Primary() == nil || roster.Primary().Alias != "main" {
		t.Fatal(roster.Primary())
	}
	pool, err := roster.Pool()
	if err != nil || len(pool.Accounts) != 1 || pool.Accounts[0].Alias != "spare" {
		t.Fatalf("pool = %#v %v", pool, err)
	}
	got, err := roster.Resolve("spare")
	if err != nil || got.Label != list[1].Label {
		t.Fatalf("alias = %#v %v", got, err)
	}
	got, err = roster.Resolve(list[2].Label)
	if err != nil || got.AuthToken != "gamma" {
		t.Fatalf("label = %#v %v", got, err)
	}
	if _, err := roster.Resolve("missing"); err == nil {
		t.Fatal("missing selector was accepted")
	}
	if _, err := ParseConfig(`{"version":1,"accounts":[{"primary":true,"auth_token":"a","ct0":"c"},{"primary":true,"auth_token":"b","ct0":"d"}]}`); err == nil {
		t.Fatal("two primaries were accepted")
	}
	if _, err := ParseConfig(`{"version":1,"accounts":[{"alias":"same","auth_token":"a","ct0":"c"},{"alias":"same","auth_token":"b","ct0":"d"}]}`); err == nil {
		t.Fatal("duplicate alias was accepted")
	}
	ambiguous := &Roster{Accounts: []Account{
		{Alias: list[1].Label, Label: "aaaaaaaaaaaa", AuthToken: "a", CT0: "c", Pool: true},
		{Label: list[1].Label, AuthToken: "b", CT0: "d", Pool: true},
	}}
	if _, err := ambiguous.Resolve(list[1].Label); err == nil {
		t.Fatal("ambiguous selector was accepted")
	}
	if _, err := (&Roster{Accounts: list}).Pool(); err != nil {
		t.Fatal(err)
	}
	onlyPrimary := &Roster{Accounts: []Account{list[0]}}
	if _, err := onlyPrimary.Pool(); err == nil {
		t.Fatal("primary-only file produced a pool")
	}
}

func TestOperationKey(t *testing.T) {
	got := OperationKey("https://x.com/i/api/graphql/abc/TweetDetail?variables=1")
	if got != "TweetDetail" {
		t.Fatal(got)
	}
}

func TestAcquireAtHonorsClockAndExcludeSet(t *testing.T) {
	list, err := ParseAccounts("alpha ct0a\nbeta ct0b\ngamma ct0c\n")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := New(list, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := pool.Cool(list[0], "SearchTimeline", GateCooldownUntil(base)); err != nil {
		t.Fatal(err)
	}
	pick, err := pool.AcquireAt("SearchTimeline", base.Add(time.Minute), map[string]bool{list[1].Label: true})
	if err != nil || pick == nil || pick.Label != list[2].Label {
		t.Fatalf("expected gamma after cooling alpha at custom clock and excluding beta, got %#v (%v)", pick, err)
	}
}
