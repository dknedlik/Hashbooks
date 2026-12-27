// Package mcp implements a pure-stdlib JSON-RPC 2.0 MCP HTTP server on top of
// HashBooks's shared service and catalog layers.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"hashbooks/internal/catalog"
	"hashbooks/internal/service"
)

const (
	protocolVersion = "2025-03-26"
	serverName      = "hashbooks"
	serverVersion   = "0.1.0"
	maxRequestBody  = 1 << 20
	maxBatchSize    = 32
	cspHeader       = "default-src 'none'; script-src 'none'; frame-ancestors 'none'"

	codeParseError        = -32700
	codeInvalidRequest    = -32600
	codeMethodNotFound    = -32601
	codeInvalidParams     = -32602
	codeInternalError     = -32603
	codeUnauthorized      = -32001
	codeInsufficientScope = -32003
)

var nullID = json.RawMessage("null")

// Server handles authenticated MCP JSON-RPC 2.0 requests over HTTP POST.
type Server struct {
	svc     *service.Service
	cat     *catalog.Catalog
	baseURL atomic.Pointer[string]
}

// New constructs an MCP Server backed by svc and an optional catalog client
// (used by add_book when materializing remote Open Library entries).
func New(svc *service.Service, cat *catalog.Catalog) *Server {
	return &Server{svc: svc, cat: cat}
}

// SetBaseURL configures the canonical public base URL (http or https origin
// without userinfo, query, or fragment) used by create_share_link to format
// returned share URLs. Passing an empty or invalid URL clears it.
func (s *Server) SetBaseURL(raw string) {
	norm := normalizeBaseURL(raw)
	s.baseURL.Store(&norm)
}

func (s *Server) getBaseURL() string {
	if p := s.baseURL.Load(); p != nil {
		return *p
	}
	return ""
}

func normalizeBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u.String()
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content           []textContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError"`
}

// ServeHTTP enforces CSP, no-store caching, POST-only, Bearer token auth,
// body size limits, and dispatches JSON-RPC 2.0 MCP calls.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", cspHeader)
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawToken, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeUnauthorized(w)
		return
	}
	if _, _, err := s.svc.AuthenticateToken(rawToken, 0); err != nil {
		writeUnauthorized(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	trimmed := bytes.TrimSpace(body)
	var top json.RawMessage
	if err := decodeTopJSON(trimmed, &top); err != nil {
		writeJSON(w, rpcResponse{JSONRPC: "2.0", ID: nullID, Error: &rpcError{codeParseError, "parse error"}})
		return
	}
	if top[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(top, &items); err != nil || len(items) == 0 || len(items) > maxBatchSize {
			writeJSON(w, rpcResponse{JSONRPC: "2.0", ID: nullID, Error: &rpcError{codeInvalidRequest, "invalid request"}})
			return
		}
		resps := make([]rpcResponse, 0, len(items))
		for _, item := range items {
			if resp := s.handleOne(r.Context(), rawToken, item); resp != nil {
				resps = append(resps, *resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, resps)
		return
	}
	resp := s.handleOne(r.Context(), rawToken, top)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, *resp)
}

func (s *Server) handleOne(ctx context.Context, rawToken string, raw json.RawMessage) *rpcResponse {
	var req rpcRequest
	if err := decodeSingleJSON(raw, &req, false); err != nil {
		return &rpcResponse{JSONRPC: "2.0", ID: nullID, Error: &rpcError{codeInvalidRequest, "invalid request"}}
	}
	isNote := len(req.ID) == 0
	if (!isNote && !validID(req.ID)) || req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if isNote || !validID(id) {
			id = nullID
		}
		return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{codeInvalidRequest, "invalid request"}}
	}
	if isNote {
		return nil
	}
	res, rpcErr := s.dispatch(ctx, rawToken, req)
	return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rpcErr}
}

func decodeTopJSON(raw []byte, dst *json.RawMessage) error {
	if len(raw) == 0 {
		return errors.New("empty JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON")
	}
	return nil
}

func (s *Server) dispatch(ctx context.Context, rawToken string, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": serverName, "version": serverVersion},
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": toolSchemas}, nil
	case "tools/call":
		return s.callTool(ctx, rawToken, req.Params)
	default:
		return nil, &rpcError{codeMethodNotFound, "method not found"}
	}
}

func (s *Server) callTool(ctx context.Context, rawToken string, raw json.RawMessage) (any, *rpcError) {
	// Revalidate token status and live owner before every tools/call invocation
	// so revocations or account erasures take effect mid-batch.
	tok, user, err := s.svc.AuthenticateToken(rawToken, 0)
	if err != nil {
		return nil, &rpcError{codeUnauthorized, "unauthorized"}
	}
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := decodeSingleJSON(raw, &p, true); err != nil || p.Name == "" {
		return nil, &rpcError{codeInvalidParams, "invalid params"}
	}
	spec, ok := toolByName(p.Name)
	if !ok {
		return nil, &rpcError{codeInvalidParams, "unknown tool: " + p.Name}
	}
	if tok.Scopes&spec.scope != spec.scope {
		return nil, &rpcError{codeInsufficientScope, "insufficient token scope"}
	}
	args := bytes.TrimSpace(p.Arguments)
	if len(args) == 0 || bytes.Equal(args, nullID) {
		args = []byte("{}")
	}
	out, err := spec.handle(s, ctx, user, args)
	if err != nil {
		var re *rpcError
		if errors.As(err, &re) {
			return nil, re
		}
		return toolResult{Content: []textContent{{"text", err.Error()}}, IsError: true}, nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, &rpcError{codeInternalError, "failed to encode tool result"}
	}
	return toolResult{Content: []textContent{{"text", string(encoded)}}, StructuredContent: out}, nil
}

func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func decodeSingleJSON(raw []byte, dst any, disallowUnknown bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if disallowUnknown {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON")
	}
	return nil
}

func validID(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return false
	}
	if bytes.Equal(t, nullID) {
		return true
	}
	switch t[0] {
	case '"':
		var s string
		return json.Unmarshal(t, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(t, &n) == nil
	}
	return false
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="hashbooks"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func writeJSON(w http.ResponseWriter, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
