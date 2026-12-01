package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mcpFixture runs a real HTTP server that answers the routes the tools use.
func mcpFixture(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var requests []string
	seen := &requests
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		*seen = append(*seen, request.Method+" "+request.URL.RequestURI())
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == "/healthz":
			fmt.Fprint(writer, `{"status":"ok"}`)
		case request.URL.Path == "/api/projects" && request.Method == http.MethodGet:
			fmt.Fprint(writer, `{"items":[{"id":3,"name":"P","key":"P","statuses":["To Do"],"labels":[],"version":1,"created_at":"2026-01-01T00:00:00Z","archived":false}],"next_cursor":3}`)
		case request.URL.Path == "/api/projects/3/tickets" && request.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(request.Body).Decode(&body)
			if body["title"] != "Created through MCP" {
				writer.WriteHeader(400)
				fmt.Fprint(writer, `{"error":"missing title"}`)
				return
			}
			fmt.Fprint(writer, `{"id":9,"project_id":3,"title":"Created through MCP","description":"","status":"To Do","version":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","archived":false,"assignee":"","parent_id":null,"labels":[],"owner_mode":"scoped","owner_session":"mcp/test-session"}`)
		case request.URL.Path == "/api/projects/3/tickets/9" && request.Method == http.MethodGet:
			if request.Header.Get("X-Docket-Session") != "mcp/test-session" {
				t.Errorf("tools must present the configured session, got %q", request.Header.Get("X-Docket-Session"))
			}
			fmt.Fprint(writer, `{"id":9,"project_id":3,"title":"Scoped","version":2,"owner_mode":"scoped","owner_session":"mcp/test-session"}`)
		case request.URL.Path == "/api/projects/3/tickets/9/attachments" && request.Method == http.MethodPost:
			fmt.Fprintf(writer, `{"id":1,"filename":%q,"content_type":"image/png","bytes":%d}`, request.URL.Query().Get("filename"), request.ContentLength)
		default:
			writer.WriteHeader(404)
			fmt.Fprint(writer, `{"error":"not found"}`)
		}
	}))
	t.Cleanup(server.Close)
	return server, seen
}

func mcpSession(t *testing.T, server string) mcp {
	t.Helper()
	return mcp{config: mcpConfig{server: server, actor: "test", session: "mcp/test-session", timeout: 5 * time.Second}, project: 3}
}

func TestMCPHandshakeAndTools(t *testing.T) {
	server, _ := mcpFixture(t)
	session := mcpSession(t, server.URL)

	response, respond := session.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if !respond {
		t.Fatal("initialize must be answered")
	}
	var initialized struct {
		Result struct {
			ProtocolVersion string                `json:"protocolVersion"`
			Capabilities    map[string]any        `json:"capabilities"`
			ServerInfo      struct{ Name string } `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &initialized); err != nil {
		t.Fatal(err)
	}
	if initialized.Result.ProtocolVersion == "" || initialized.Result.ServerInfo.Name != "docket" {
		t.Fatalf("unexpected initialize result: %s", response)
	}
	if _, respond := session.handle([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); respond {
		t.Fatal("notifications must not be answered")
	}

	listed, _ := session.handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	var tools struct {
		Result struct{ Tools []mcpTool } `json:"result"`
	}
	if err := json.Unmarshal(listed, &tools); err != nil {
		t.Fatal(err)
	}
	if len(tools.Result.Tools) < 10 {
		t.Fatalf("unexpected tool count: %d", len(tools.Result.Tools))
	}
	for _, tool := range tools.Result.Tools {
		if tool.Name == "" || tool.Description == "" || len(tool.InputSchema) == 0 {
			t.Fatalf("tool lacks metadata: %+v", tool)
		}
	}

	if _, respond := session.handle([]byte(`{"jsonrpc":"2.0","id":3,"method":"unknown/method"}`)); !respond {
		t.Fatal("unknown methods must be answered with an error")
	}
	if _, respond := session.handle([]byte(`not json`)); !respond {
		t.Fatal("parse failures must be answered")
	}
}

func TestMCPToolsUseTheAPI(t *testing.T) {
	server, requests := mcpFixture(t)
	session := mcpSession(t, server.URL)

	call := func(name string, arguments map[string]any) (string, bool) {
		t.Helper()
		params, err := json.Marshal(map[string]any{"name": name, "arguments": arguments})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": json.RawMessage(params)})
		if err != nil {
			t.Fatal(err)
		}
		response, _ := session.handle(body)
		var result struct {
			Result struct {
				Content []struct{ Text string } `json:"content"`
				IsError bool                    `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response, &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Result.Content) != 1 {
			t.Fatalf("expected one content block: %s", response)
		}
		return result.Result.Content[0].Text, result.Result.IsError
	}

	if text, failed := call("doctor", nil); failed || !strings.Contains(text, `"status":"ok"`) {
		t.Fatalf("doctor: %s %t", text, failed)
	}
	created, failed := call("ticket_create", map[string]any{"title": "Created through MCP"})
	if failed || !strings.Contains(created, `"owner_session":"mcp/test-session"`) {
		t.Fatalf("ticket_create: %s %t", created, failed)
	}
	if _, failed := call("ticket_create", map[string]any{}); !failed {
		t.Fatal("a missing title must fail the tool call, not the server")
	}
	if _, failed := call("ticket_update", map[string]any{"ticket_id": 9}); !failed {
		t.Fatal("an update without a version must fail")
	}
	if text, failed := call("ticket_get", map[string]any{"ticket_id": 9}); failed || !strings.Contains(text, `"version":2`) {
		t.Fatalf("ticket_get: %s %t", text, failed)
	}

	imagePath := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(imagePath, []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uploaded, failed := call("attachment_add", map[string]any{"ticket_id": 9, "path": imagePath})
	if failed || !strings.Contains(uploaded, `"filename":"shot.png"`) || !strings.Contains(uploaded, `"bytes":8`) {
		t.Fatalf("attachment_add: %s %t", uploaded, failed)
	}
	if _, failed := call("attachment_add", map[string]any{"ticket_id": 9, "path": filepath.Join(t.TempDir(), "missing.png")}); !failed {
		t.Fatal("a missing attachment must fail")
	}
	if len(*requests) == 0 {
		t.Fatal("tools must reach the API")
	}
}

func TestMCPServeReadsLinesAndStopsAtEOF(t *testing.T) {
	server, _ := mcpFixture(t)
	session := mcpSession(t, server.URL)
	input := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n")
	var output bytes.Buffer
	if err := session.serve(input, &output); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected one response per request, got %d: %q", len(lines), output.String())
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatalf("response is not one JSON object: %q", line)
		}
	}
	if !strings.Contains(lines[1], `"id":2`) {
		t.Fatalf("ping must echo its id: %s", lines[1])
	}
}

func TestMCPProjectResolutionFailsClosed(t *testing.T) {
	session := mcp{config: mcpConfig{server: "http://127.0.0.1:1", timeout: 5 * time.Second}}
	if _, err := session.projectFor(map[string]any{}, "ticket_list"); err == nil {
		t.Fatal("without a project, a flag, or a folder binding the tool must fail")
	}
	if project, err := session.projectFor(map[string]any{"project_id": float64(3)}, "ticket_list"); err != nil || project != 3 {
		t.Fatalf("explicit project: %d %v", project, err)
	}
	if _, err := session.projectFor(map[string]any{"project_id": float64(1.5)}, "ticket_list"); err == nil {
		t.Fatal("fractional ids must be rejected")
	}
}
