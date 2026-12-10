package graphql

import (
	"fmt"
	"testing"
	"time"
)

func resetStateForTest() {
	mu.Lock()
	cached = map[string]string{}
	scannedIDs = map[string]string{}
	dead = map[string]map[string]bool{}
	scanUntil = time.Time{}
	nowFunc = time.Now
	mu.Unlock()
}

func TestFallbackIncludesUserRepliesTimeline(t *testing.T) {
	resetStateForTest()
	defer resetStateForTest()

	id, err := Resolve("UserRepliesTimeline", true, nil)
	if err != nil || id == "" {
		t.Fatalf("Resolve(UserRepliesTimeline) = %q, %v", id, err)
	}
}

func TestInvalidateSkipsStaleOpenAPIAndFallsBackToProGryphonBundle(t *testing.T) {
	resetStateForTest()
	defer resetStateForTest()

	stale := FallbackQueryIDs["UserRepliesTimeline"]
	if _, err := Resolve("UserRepliesTimeline", true, nil); err != nil {
		t.Fatal(err)
	}
	// Prime UserTweets with its fallback ID before the first scan runs.
	if _, err := Resolve("UserTweets", true, nil); err != nil {
		t.Fatal(err)
	}
	Invalidate("UserRepliesTimeline")

	fetches := map[string]int{}
	fetch := func(rawURL string) (string, error) {
		fetches[rawURL]++
		switch rawURL {
		case openAPIURL:
			// Upstream placeholder still serves the dead ID that just 404'd.
			return fmt.Sprintf(`{"UserRepliesTimeline":{"queryId":%q}}`, stale), nil
		case "https://x.com/explore":
			// x-web shell has no legacy client-web script tags.
			return `<html><script>var e="https://abs.twimg.com/x-web/x-web/entry-client-abc.js"</script></html>`, nil
		case "https://pro.x.com/":
			return `<html><script src="https://abs.twimg.com/gryphon-client/client-web/main.1234a.js"></script>` +
				`<script src="https://abs.twimg.com/gryphon-client/client-web/main.1234a.js"></script></html>`, nil
		case "https://abs.twimg.com/gryphon-client/client-web/main.1234a.js":
			return `{queryId:"freshRepliesID123",operationName:"UserRepliesTimeline"},{queryId:"freshTweetsID456",operationName:"UserTweets"}`, nil
		default:
			return "", fmt.Errorf("unexpected url %s", rawURL)
		}
	}

	got, err := Resolve("UserRepliesTimeline", false, fetch)
	if err != nil {
		t.Fatalf("Resolve after Invalidate failed: %v", err)
	}
	if got != "freshRepliesID123" {
		t.Fatalf("got %q, want freshRepliesID123", got)
	}
	if fetches["https://abs.twimg.com/gryphon-client/client-web/main.1234a.js"] != 1 {
		t.Fatalf("expected deduplicated single bundle fetch, got %d", fetches["https://abs.twimg.com/gryphon-client/client-web/main.1234a.js"])
	}

	// A second invalidated operation recovers from scannedIDs without re-fetching bundles.
	Invalidate("UserTweets")
	gotTweets, err := Resolve("UserTweets", false, func(rawURL string) (string, error) {
		if rawURL == openAPIURL {
			return `{}`, nil
		}
		t.Fatalf("unexpected bundle rescan for %s", rawURL)
		return "", nil
	})
	if err != nil || gotTweets != "freshTweetsID456" {
		t.Fatalf("got %q (%v), want freshTweetsID456", gotTweets, err)
	}
}

func TestEmptyBundleScanDoesNotLockOutFutureRetryAfterCooldown(t *testing.T) {
	resetStateForTest()
	defer resetStateForTest()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mu.Lock()
	nowFunc = func() time.Time { return now }
	mu.Unlock()

	// First attempt: network glitch returns empty pages.
	_, _ = Resolve("BrandNewOp", false, func(string) (string, error) {
		return "<html></html>", nil
	})

	// Advance past the 1-minute failure cooldown; scan must retry and succeed.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()

	got, err := Resolve("BrandNewOp", false, func(rawURL string) (string, error) {
		switch rawURL {
		case openAPIURL:
			return `{}`, nil
		case "https://x.com/explore":
			return `<script src="https://abs.twimg.com/responsive-web/client-web/main.99a.js"></script>`, nil
		case "https://abs.twimg.com/responsive-web/client-web/main.99a.js":
			return `{queryId:"brandNewID789",operationName:"BrandNewOp"}`, nil
		default:
			return "", fmt.Errorf("unexpected %s", rawURL)
		}
	})
	if err != nil || got != "brandNewID789" {
		t.Fatalf("expected retry after cooldown to resolve brandNewID789, got %q (%v)", got, err)
	}
}

func TestSuccessiveInvalidationsRetainAllDeadIDsAndScanPastUnrelatedExploreBundle(t *testing.T) {
	resetStateForTest()
	defer resetStateForTest()

	// Step 1: Fallback ID ("wx8...") fails and is invalidated.
	fb := FallbackQueryIDs["UserRepliesTimeline"]
	if _, err := Resolve("UserRepliesTimeline", true, nil); err != nil {
		t.Fatal(err)
	}
	Invalidate("UserRepliesTimeline")

	// Step 2: twitter-openapi returns an older distinct dead ID ("olderDeadID").
	got1, err := Resolve("UserRepliesTimeline", false, func(rawURL string) (string, error) {
		if rawURL == openAPIURL {
			return `{"UserRepliesTimeline":{"queryId":"olderDeadID"}}`, nil
		}
		return "", fmt.Errorf("unexpected %s", rawURL)
	})
	if err != nil || got1 != "olderDeadID" {
		t.Fatalf("got %q (%v), want olderDeadID", got1, err)
	}

	// Step 3: "olderDeadID" also 404s; Invalidate must retain BOTH fb and "olderDeadID",
	// and scan must continue past an /explore bundle that lacks UserRepliesTimeline to pro.x.com.
	Invalidate("UserRepliesTimeline")
	got2, err := Resolve("UserRepliesTimeline", false, func(rawURL string) (string, error) {
		switch rawURL {
		case openAPIURL:
			return fmt.Sprintf(`{"UserRepliesTimeline":{"queryId":%q}}`, fb), nil
		case "https://x.com/explore":
			return `<script src="https://abs.twimg.com/responsive-web/client-web/partial.1a.js"></script>`, nil
		case "https://abs.twimg.com/responsive-web/client-web/partial.1a.js":
			return `{queryId:"unrelatedOpID",operationName:"Viewer"}`, nil
		case "https://pro.x.com/":
			return `<script src="https://abs.twimg.com/gryphon-client/client-web/main.2a.js"></script>`, nil
		case "https://abs.twimg.com/gryphon-client/client-web/main.2a.js":
			return `{queryId:"liveProRepliesID",operationName:"UserRepliesTimeline"}`, nil
		default:
			return "", fmt.Errorf("unexpected %s", rawURL)
		}
	})
	if err != nil || got2 != "liveProRepliesID" {
		t.Fatalf("got %q (%v), want liveProRepliesID", got2, err)
	}
}
