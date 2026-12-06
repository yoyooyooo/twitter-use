// Package mcp serves the Model Context Protocol over stdio using JSON-RPC 2.0.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const defaultProtocolVersion = "2025-03-26"

var supportedVersions = []string{
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

// ToolAnnotations describes behavioral hints for an MCP tool.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// Result is the payload returned by a tool invocation.
type Result struct {
	Text    string
	IsError bool
}

// Tool is one callable MCP tool.
type Tool struct {
	Name        string                                                `json:"name"`
	Description string                                                `json:"description"`
	InputSchema map[string]any                                        `json:"inputSchema"`
	Annotations *ToolAnnotations                                      `json:"annotations,omitempty"`
	Handler     func(ctx context.Context, args map[string]any) Result `json:"-"`
}

// Resource is one readable MCP resource.
type Resource struct {
	URI         string                                    `json:"uri"`
	Name        string                                    `json:"name"`
	Description string                                    `json:"description,omitempty"`
	MIMEType    string                                    `json:"mimeType,omitempty"`
	Read        func(ctx context.Context) (string, error) `json:"-"`
}

// Server handles MCP JSON-RPC messages over an input/output stream pair.
type Server struct {
	Name         string
	Version      string
	Instructions string
	Tools        []Tool
	Resources    []Resource
	mu           sync.Mutex
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Serve processes stdio JSON-RPC messages until EOF or context cancellation.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		payload, contentLength, err := readMessage(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(bytes.TrimSpace(payload)) == 0 {
			continue
		}
		reply, ok := s.dispatchPayload(ctx, payload)
		if !ok {
			continue
		}
		if err := writeMessage(out, reply, contentLength); err != nil {
			return err
		}
	}
}

func readMessage(r *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && len(line) == 0 {
			return nil, false, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err != nil {
				return nil, false, err
			}
			continue
		}
		if hasContentLengthPrefix(trimmed) {
			body, herr := readContentLengthBody(r, trimmed)
			return body, true, herr
		}
		return trimmed, false, nil
	}
}

func hasContentLengthPrefix(line []byte) bool {
	const prefix = "content-length:"
	return len(line) >= len(prefix) && strings.EqualFold(string(line[:len(prefix)]), prefix)
}

func readContentLengthBody(r *bufio.Reader, firstHeader []byte) ([]byte, error) {
	length, err := parseContentLength(firstHeader)
	if err != nil {
		return nil, err
	}
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			break
		}
		if hasContentLengthPrefix(trimmed) {
			length, err = parseContentLength(trimmed)
			if err != nil {
				return nil, err
			}
		}
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func parseContentLength(header []byte) (int, error) {
	parts := strings.SplitN(string(header), ":", 2)
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid Content-Length header")
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || n < 0 || n > 32<<20 {
		return 0, fmt.Errorf("invalid Content-Length value")
	}
	return n, nil
}

func writeMessage(w io.Writer, v any, contentLength bool) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	raw := bytes.TrimRight(buf.Bytes(), "\r\n")
	if contentLength {
		if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(raw)); err != nil {
			return err
		}
		_, err := w.Write(raw)
		return err
	}
	raw = append(raw, '\n')
	_, err := w.Write(raw)
	return err
}

func (s *Server) dispatchPayload(ctx context.Context, payload []byte) (any, bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return errorResponse(json.RawMessage("null"), -32700, "Parse error"), true
		}
		if len(batch) == 0 {
			return errorResponse(json.RawMessage("null"), -32600, "Invalid Request"), true
		}
		var replies []response
		for _, item := range batch {
			if resp, ok := s.dispatchOne(ctx, item); ok {
				replies = append(replies, resp)
			}
		}
		if len(replies) == 0 {
			return nil, false
		}
		return replies, true
	}
	resp, ok := s.dispatchOne(ctx, trimmed)
	if !ok {
		return nil, false
	}
	return resp, true
}

func (s *Server) dispatchOne(ctx context.Context, raw []byte) (response, bool) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return errorResponse(json.RawMessage("null"), -32700, "Parse error"), true
	}
	_, hasID := envelope["id"]
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		id := json.RawMessage("null")
		if hasID && len(envelope["id"]) > 0 {
			id = envelope["id"]
		}
		return errorResponse(id, -32600, "Invalid Request"), true
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		if !hasID {
			return response{}, false
		}
		return errorResponse(normalizeID(req.ID), -32600, "Invalid Request"), true
	}
	if !hasID {
		// JSON-RPC notifications (such as notifications/initialized) do not receive replies.
		return response{}, false
	}
	id := normalizeID(req.ID)
	result, rpcErr := s.handleMethod(ctx, req.Method, req.Params)
	if rpcErr != nil {
		return response{JSONRPC: "2.0", ID: id, Error: rpcErr}, true
	}
	return response{JSONRPC: "2.0", ID: id, Result: result}, true
}

func normalizeID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func errorResponse(id json.RawMessage, code int, msg string) response {
	return response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

func (s *Server) handleMethod(ctx context.Context, method string, rawParams json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(bytes.TrimSpace(rawParams)) > 0 {
			if err := json.Unmarshal(rawParams, &params); err != nil {
				return nil, &rpcError{Code: -32602, Message: "Invalid initialize params"}
			}
		}
		version := negotiateVersion(params.ProtocolVersion)
		caps := map[string]any{
			"tools": map[string]any{},
		}
		if len(s.Resources) > 0 {
			caps["resources"] = map[string]any{}
		}
		out := map[string]any{
			"protocolVersion": version,
			"capabilities":    caps,
			"serverInfo": map[string]any{
				"name":    s.Name,
				"version": s.Version,
			},
		}
		if s.Instructions != "" {
			out["instructions"] = s.Instructions
		}
		return out, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := s.Tools
		if tools == nil {
			tools = []Tool{}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		return s.callTool(ctx, rawParams)
	case "resources/list":
		resources := s.Resources
		if resources == nil {
			resources = []Resource{}
		}
		return map[string]any{"resources": resources}, nil
	case "resources/read":
		return s.readResource(ctx, rawParams)
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found: " + method}
	}
}

func negotiateVersion(requested string) string {
	if slices.Contains(supportedVersions, requested) {
		return requested
	}
	if requested != "" && requested < "2025-01-01" {
		return "2024-11-05"
	}
	return defaultProtocolVersion
}

func (s *Server) callTool(ctx context.Context, rawParams json.RawMessage) (any, *rpcError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return nil, &rpcError{Code: -32602, Message: "Invalid tools/call params"}
	}
	var target *Tool
	for i := range s.Tools {
		if s.Tools[i].Name == params.Name {
			target = &s.Tools[i]
			break
		}
	}
	if target == nil {
		return nil, &rpcError{Code: -32602, Message: "Unknown tool: " + params.Name}
	}
	args := map[string]any{}
	if trimmed := bytes.TrimSpace(params.Arguments); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil || args == nil {
			return nil, &rpcError{Code: -32602, Message: "Tool arguments must be a JSON object"}
		}
	}
	res := s.invokeSerialized(ctx, target, args)
	out := map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": res.Text},
		},
	}
	if res.IsError {
		out["isError"] = true
	}
	return out, nil
}

func (s *Server) invokeSerialized(ctx context.Context, tool *Tool, args map[string]any) (res Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			res = Result{Text: fmt.Sprintf(`{"ok":false,"schema_version":"1","error":{"code":"internal_error","message":"panic: %v"}}`, r), IsError: true}
		}
	}()
	return tool.Handler(ctx, args)
}

func (s *Server) readResource(ctx context.Context, rawParams json.RawMessage) (any, *rpcError) {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || strings.TrimSpace(params.URI) == "" {
		return nil, &rpcError{Code: -32602, Message: "Invalid resources/read params"}
	}
	for i := range s.Resources {
		r := &s.Resources[i]
		if r.URI == params.URI {
			text, err := r.Read(ctx)
			if err != nil {
				return nil, &rpcError{Code: -32603, Message: err.Error()}
			}
			mime := r.MIMEType
			if mime == "" {
				mime = "text/plain"
			}
			return map[string]any{
				"contents": []map[string]any{
					{"uri": r.URI, "mimeType": mime, "text": text},
				},
			}, nil
		}
	}
	return nil, &rpcError{Code: -32602, Message: "Unknown resource: " + params.URI}
}
