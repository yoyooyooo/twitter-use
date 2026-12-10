package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/model"
)

func runMCPSession(t *testing.T, args []string, lines ...string) []map[string]any {
	t.Helper()
	var out, errBuf bytes.Buffer
	root := newRoot()
	root.SetIn(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs(append([]string{"mcp"}, args...))
	if err := root.Execute(); err != nil {
		t.Fatalf("mcp execute error: %v (stderr=%s)", err, errBuf.String())
	}
	rawLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	replies := make([]map[string]any, 0, len(rawLines))
	for _, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			t.Fatalf("stdout contained non-JSON line %q: %v", line, err)
		}
		replies = append(replies, parsed)
	}
	return replies
}

func TestMCPToolSurfaceAndSkill(t *testing.T) {
	replies := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"skill","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"twitter://skill"}}`,
	)
	if len(replies) != 4 {
		t.Fatalf("expected 4 replies, got %d", len(replies))
	}

	listRes, _ := replies[1]["result"].(map[string]any)
	rawTools, _ := listRes["tools"].([]any)
	var names []string
	for _, item := range rawTools {
		tool, _ := item.(map[string]any)
		name, _ := tool["name"].(string)
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{
		"article", "bookmark", "bookmark_folders", "bookmarks", "follow", "followers", "following",
		"home", "like", "likes", "posts", "retweet", "search", "skill", "tweet", "unbookmark", "unfollow",
		"unlike", "unretweet", "user", "whoami",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("mcp tools = %v, want %v", names, want)
	}
	for _, forbidden := range []string{"post", "reply", "quote", "delete", "list"} {
		if slices.Contains(names, forbidden) {
			t.Fatalf("forbidden MCP tool exposed: %s", forbidden)
		}
	}

	skillRes, _ := replies[2]["result"].(map[string]any)
	content, _ := skillRes["content"].([]any)
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	if !strings.Contains(text, "You do not pass `--as primary`") {
		t.Fatalf("unexpected skill output: %s", text)
	}

	initRes, _ := replies[0]["result"].(map[string]any)
	serverInfo, _ := initRes["serverInfo"].(map[string]any)
	if gotVer, _ := serverInfo["version"].(string); gotVer != "0.1.7" {
		t.Fatalf("serverInfo.version = %q, want 0.1.7", gotVer)
	}

	var tweetTool map[string]any
	for _, item := range rawTools {
		tool, _ := item.(map[string]any)
		if tool["name"] == "tweet" {
			tweetTool = tool
			break
		}
	}
	if tweetTool == nil {
		t.Fatal("tweet tool missing")
	}
	schema, _ := tweetTool["inputSchema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["compact"]; !ok {
		t.Fatalf("tweet tool inputSchema missing compact property: %#v", props)
	}
}

func TestMCPValidationErrorsStayOffNetworkAndStdoutIsClean(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TWITTER_AUTH_TOKEN", "")
	t.Setenv("TWITTER_CT0", "")
	t.Setenv("TWITTER_ACCOUNTS_FILE", "")
	if err := os.MkdirAll(filepath.Join(home, ".twitter-use"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"version":1,"accounts":[{"alias":"main","primary":true,"auth_token":"alpha","ct0":"ct0a"}]}`)
	if err := os.WriteFile(filepath.Join(home, ".twitter-use", "accounts.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	replies := runMCPSession(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"golang","max":501}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami","arguments":{"as":"missing"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"posts","arguments":{"username":"ada"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tweet","arguments":{"id":"not-a-id","compact":true}}}`,
	)
	if len(replies) != 4 {
		t.Fatalf("expected 4 replies, got %d", len(replies))
	}
	for i, wantSubstr := range []string{
		"exceeds the fetch ceiling of 500",
		`No account "missing"`,
		"unknown argument(s): username",
		"tweet id must be numeric or a status URL",
	} {
		res, _ := replies[i]["result"].(map[string]any)
		if res["isError"] != true {
			t.Fatalf("reply %d expected isError=true, got %#v", i+1, res)
		}
		content, _ := res["content"].([]any)
		first, _ := content[0].(map[string]any)
		text, _ := first["text"].(string)
		var payload struct {
			OK    bool `json:"ok"`
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &payload); err != nil {
			t.Fatalf("reply %d returned non-JSON payload %q: %v", i+1, text, err)
		}
		if payload.OK || !strings.Contains(payload.Error.Message, wantSubstr) {
			t.Fatalf("reply %d error.message = %q, expected %q", i+1, payload.Error.Message, wantSubstr)
		}
	}
}

func TestMCPRejectsOutputFormatFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	root := newRoot()
	root.SetIn(strings.NewReader(""))
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs([]string{"mcp", "--json"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "speaks JSON-RPC") {
		t.Fatalf("expected JSON-RPC flag error, got %v", err)
	}
}

func TestThreadEmitsCompactEnvelopeEvenWithoutJSONFlag(t *testing.T) {
	t.Setenv("OUTPUT", "rich")
	api, err := client.New(client.Credentials{AuthToken: "alpha", CT0: "ct0a"}, nil, client.Rate{}, client.WithoutTransaction())
	if err != nil {
		t.Fatal(err)
	}
	tweets := []model.Tweet{
		{ID: "10", Text: "root post", Author: model.Author{ID: "1", ScreenName: "root", Name: "Root"}, ConversationID: "10"},
		{ID: "20", Text: "focal post", Author: model.Author{ID: "2", ScreenName: "ada", Name: "Ada"}, InReplyToStatusID: "10", ConversationID: "10", Metrics: model.Metrics{Likes: 7, Retweets: 2, Replies: 1}},
		{ID: "30", Text: "reply post", Author: model.Author{ID: "3", ScreenName: "bob", Name: "Bob"}, InReplyToStatusID: "20", ConversationID: "10"},
	}

	var out, errBuf bytes.Buffer
	a := &app{out: &out, err: &errBuf, compact: true}
	if err := a.thread(api, tweets, "20", "Relevance", false); err != nil {
		t.Fatalf("thread compact error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("expected compact JSON even under OUTPUT=rich, got %q: %v", out.String(), err)
	}
	if parsed["ok"] != true {
		t.Fatalf("unexpected envelope: %#v", parsed)
	}
	data, _ := parsed["data"].(map[string]any)
	focal, _ := data["focal"].(map[string]any)
	if focal["id"] != "20" || focal["author"] != "@ada" || focal["likes"] != float64(7) {
		t.Fatalf("unexpected compact focal: %#v", focal)
	}
	if _, hasFullAuthorObj := focal["metrics"]; hasFullAuthorObj {
		t.Fatalf("expected compact focal shape without full metrics object, got %#v", focal)
	}
	ancestors, _ := data["ancestors"].([]any)
	replies, _ := data["replies"].([]any)
	if len(ancestors) != 1 || len(replies) != 1 {
		t.Fatalf("expected 1 ancestor and 1 reply, got %d / %d", len(ancestors), len(replies))
	}
}
