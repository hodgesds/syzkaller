// Copyright 2025 syzkaller project authors. All rights reserved.
// Use of this source code is governed by Apache 2 LICENSE that can be found in the LICENSE file.

// syz-mcp is an MCP (Model Context Protocol) server that exposes the syzkaller
// dashboard public JSON API as MCP tools over stdio JSON-RPC 2.0.
//
// Usage:
//
//	go run ./tools/syz-mcp/
//	echo '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | go run ./tools/syz-mcp/
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/syzkaller/dashboard/api"
	"github.com/google/syzkaller/pkg/tool"
)

func main() {
	var (
		flagURL       = flag.String("url", "https://syzkaller.appspot.com", "dashboard base URL")
		flagToken     = flag.String("token", "", "OAuth access token to bypass throttling")
		flagNamespace = flag.String("namespace", "upstream", "default namespace")
		flagProxy     = flag.String("proxy", "", "HTTP proxy URL (e.g. http://proxy:8080)")
	)
	defer tool.Init()()

	transport := &http.Transport{}
	if *flagProxy != "" {
		u, err := url.Parse(*flagProxy)
		if err != nil {
			tool.Failf("failed to parse proxy URL %q: %v", *flagProxy, err)
		}
		transport.Proxy = http.ProxyURL(u)
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}

	srv := &server{
		dashURL:   strings.TrimSuffix(*flagURL, "/"),
		token:     *flagToken,
		namespace: *flagNamespace,
		http:      &http.Client{Transport: transport},
		throttle:  time.NewTicker(time.Second),
	}
	defer srv.throttle.Stop()

	log.SetOutput(os.Stderr)
	scanner := bufio.NewScanner(os.Stdin)
	// Allow large JSON messages (16 MB).
	scanner.Buffer(make([]byte, 0, 16<<20), 16<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req jsonRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			log.Printf("failed to parse JSON-RPC request: %v", err)
			continue
		}
		resp := srv.handle(req)
		data, err := json.Marshal(resp)
		if err != nil {
			log.Printf("failed to marshal JSON-RPC response: %v", err)
			continue
		}
		fmt.Fprintf(os.Stdout, "%s\n", data)
	}
	if err := scanner.Err(); err != nil {
		log.Printf("stdin read error: %v", err)
	}
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type server struct {
	dashURL   string
	token     string
	namespace string
	http      *http.Client
	throttle  *time.Ticker
}

func (s *server) handle(req jsonRPCRequest) jsonRPCResponse {
	switch req.Method {
	case "initialize":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "syz-mcp",
					"version": "1.0.0",
				},
			},
		}
	case "notifications/initialized":
		// No response needed for notifications, but we still send one
		// if an ID is present (some clients expect it).
		if req.ID == nil {
			return jsonRPCResponse{}
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}
	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": s.toolDefinitions(),
			},
		}
	case "tools/call":
		return s.handleToolCall(req)
	default:
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &rpcError{
				Code:    -32601,
				Message: fmt.Sprintf("method not found: %s", req.Method),
			},
		}
	}
}

func (s *server) toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_bugs",
			"description": "List bugs from the syzkaller dashboard.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"namespace": map[string]any{
						"type":        "string",
						"description": "Dashboard namespace (default: upstream).",
					},
					"status": map[string]any{
						"type":        "string",
						"description": "Bug status filter: open, fixed, or invalid.",
						"enum":        []string{"open", "fixed", "invalid"},
					},
					"title_filter": map[string]any{
						"type":        "string",
						"description": "Optional substring to filter bug titles (case-insensitive).",
					},
				},
			},
		},
		{
			"name":        "get_bug",
			"description": "Get full bug details including crash list.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Bug extid or key id.",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			"name":        "get_crash_report",
			"description": "Fetch crash report text for a crash.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"link": map[string]any{
						"type":        "string",
						"description": "The crash-report-link from get_bug results.",
					},
				},
				"required": []string{"link"},
			},
		},
		{
			"name":        "get_reproducer",
			"description": "Fetch syz or C reproducer text.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"link": map[string]any{
						"type":        "string",
						"description": "The syz-reproducer or c-reproducer link from get_bug results.",
					},
				},
				"required": []string{"link"},
			},
		},
		{
			"name":        "get_kernel_config",
			"description": "Fetch kernel config.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"link": map[string]any{
						"type":        "string",
						"description": "The kernel-config link from get_bug results.",
					},
				},
				"required": []string{"link"},
			},
		},
	}
}

func (s *server) handleToolCall(req jsonRPCRequest) jsonRPCResponse {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &rpcError{
				Code:    -32602,
				Message: fmt.Sprintf("invalid params: %v", err),
			},
		}
	}
	result, err := s.dispatchTool(params.Name, params.Arguments)
	if err != nil {
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]string{
					{"type": "text", "text": fmt.Sprintf("error: %v", err)},
				},
				"isError": true,
			},
		}
	}
	return jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"content": []map[string]string{
				{"type": "text", "text": result},
			},
		},
	}
}

func (s *server) dispatchTool(name string, args map[string]any) (string, error) {
	switch name {
	case "list_bugs":
		return s.listBugs(args)
	case "get_bug":
		return s.getBug(args)
	case "get_crash_report":
		return s.getText(args)
	case "get_reproducer":
		return s.getText(args)
	case "get_kernel_config":
		return s.getText(args)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

func (s *server) listBugs(args map[string]any) (string, error) {
	ns := s.namespace
	if v, ok := args["namespace"].(string); ok && v != "" {
		ns = v
	}
	status := "open"
	if v, ok := args["status"].(string); ok && v != "" {
		status = v
	}
	suffix := ""
	switch status {
	case "fixed":
		suffix = "/fixed"
	case "invalid":
		suffix = "/invalid"
	case "open":
		// no suffix
	default:
		return "", fmt.Errorf("invalid status %q: must be open, fixed, or invalid", status)
	}
	path := "/" + ns + suffix
	var group api.BugGroup
	if err := s.fetchJSON(path, &group); err != nil {
		return "", fmt.Errorf("fetching bug list: %w", err)
	}
	bugs := group.Bugs
	if filter, ok := args["title_filter"].(string); ok && filter != "" {
		filter = strings.ToLower(filter)
		var filtered []api.BugSummary
		for _, b := range bugs {
			if strings.Contains(strings.ToLower(b.Title), filter) {
				filtered = append(filtered, b)
			}
		}
		bugs = filtered
	}
	data, err := json.MarshalIndent(bugs, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling bugs: %w", err)
	}
	return string(data), nil
}

func (s *server) getBug(args map[string]any) (string, error) {
	id, ok := args["id"].(string)
	if !ok || id == "" {
		return "", fmt.Errorf("id parameter is required")
	}
	// Try extid first, then fall back to id.
	var bug api.Bug
	err := s.fetchJSON(fmt.Sprintf("/bug?extid=%s", url.QueryEscape(id)), &bug)
	if err != nil {
		err2 := s.fetchJSON(fmt.Sprintf("/bug?id=%s", url.QueryEscape(id)), &bug)
		if err2 != nil {
			return "", fmt.Errorf("fetching bug %q: extid error: %v; id error: %v", id, err, err2)
		}
	}
	data, err := json.MarshalIndent(bug, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling bug: %w", err)
	}
	return string(data), nil
}

func (s *server) getText(args map[string]any) (string, error) {
	link, ok := args["link"].(string)
	if !ok || link == "" {
		return "", fmt.Errorf("link parameter is required")
	}
	data, err := s.fetchText(link)
	if err != nil {
		return "", fmt.Errorf("fetching text from %q: %w", link, err)
	}
	return string(data), nil
}

// fetchJSON performs a GET request to the dashboard API, appending ?json=1.
func (s *server) fetchJSON(path string, result any) error {
	data, err := s.fetchRaw(path, true)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}

// fetchText performs a GET request for raw text content (crash reports, reproducers, configs).
func (s *server) fetchText(path string) ([]byte, error) {
	return s.fetchRaw(path, false)
}

func (s *server) fetchRaw(path string, jsonAPI bool) ([]byte, error) {
	// All links in API are html escaped, unescape them.
	path = html.UnescapeString(path)
	rawURL := s.dashURL + path
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("url.Parse(%q): %w", rawURL, err)
	}
	if jsonAPI {
		vals := u.Query()
		vals.Set("json", "1")
		u.RawQuery = vals.Encode()
	}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("http.NewRequest: %w", err)
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	} else {
		<-s.throttle.C
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http GET %q: %w", u.String(), err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d for %q: %.1024s", resp.StatusCode, u.String(), string(body))
	}
	return body, nil
}
