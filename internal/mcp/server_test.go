package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func testServer() *Server {
	ro := true
	return &Server{
		Name:         "twitter-use",
		Version:      "0.1.5",
		Instructions: "test guide",
		Tools: []Tool{
			{
				Name:        "echo",
				Description: "Echo input",
				InputSchema: map[string]any{"type": "object"},
				Annotations: &ToolAnnotations{ReadOnlyHint: &ro},
				Handler: func(_ context.Context, args map[string]any) Result {
					v, _ := args["msg"].(string)
					if v == "boom" {
						return Result{Text: `{"ok":false}`, IsError: true}
					}
					return Result{Text: "got:" + v}
				},
			},
		},
		Resources: []Resource{
			{
				URI:      "twitter://skill",
				Name:     "skill",
				MIMEType: "text/markdown",
				Read: func(_ context.Context) (string, error) {
					return "# Guide", nil
				},
			},
		},
	}
}

func TestServeLineDelimitedLifecycle(t *testing.T) {
	srv := testServer()
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{"msg":"hi&bye"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"echo","arguments":{"msg":"boom"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"missing","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"twitter://skill"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"protocolVersion":"2025-03-26"`) || !strings.Contains(lines[0], `"instructions":"test guide"`) {
		t.Fatalf("init = %s", lines[0])
	}
	if !strings.Contains(lines[3], `"got:hi&bye"`) {
		t.Fatalf("escaped HTML or wrong echo: %s", lines[3])
	}
	if !strings.Contains(lines[4], `"isError":true`) {
		t.Fatalf("expected isError on boom: %s", lines[4])
	}
	if !strings.Contains(lines[5], `"code":-32602`) {
		t.Fatalf("expected -32602 on unknown tool: %s", lines[5])
	}
	if !strings.Contains(lines[6], `"# Guide"`) {
		t.Fatalf("resource read = %s", lines[6])
	}
}

func TestServeContentLengthFraming(t *testing.T) {
	srv := testServer()
	body := `{"jsonrpc":"2.0","id":"abc","method":"initialize","params":{"protocolVersion":"2024-11-05"}}`
	wire := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(wire), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "Content-Length: ") {
		t.Fatalf("expected Content-Length framing, got %q", got)
	}
	parts := strings.SplitN(got, "\r\n\r\n", 2)
	if len(parts) != 2 {
		t.Fatalf("malformed framed output: %q", got)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(parts[1]), &resp); err != nil {
		t.Fatal(err)
	}
	res, _ := resp["result"].(map[string]any)
	if res["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion = %v", res["protocolVersion"])
	}
}
