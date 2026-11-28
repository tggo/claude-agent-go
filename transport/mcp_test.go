package transport

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPRoutes(t *testing.T) {
	routes, js, err := MCPRoutes(
		MCPServer{Name: "iamhero", URL: "https://iamhero.dev/mcp", Value: "Bearer tok-1"},
		MCPServer{Name: "kb", URL: "http://kb:8080/", Header: "X-Key", Value: "tok-2"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0] != (GatewayRoute{Name: "mcp-iamhero", Upstream: "https://iamhero.dev/mcp", Header: "Authorization", Value: "Bearer tok-1"}) ||
		routes[1].Header != "X-Key" {
		t.Fatalf("routes %+v", routes)
	}
	if strings.Contains(js, "tok-") {
		t.Fatal("credential in the agent's MCP config")
	}
	var cfg struct {
		MCPServers map[string]struct{ Type, URL string } `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(js), &cfg); err != nil {
		t.Fatal(err)
	}
	if s := cfg.MCPServers["iamhero"]; s.Type != "http" || s.URL != "http://gateway:3128/r/mcp-iamhero/" {
		t.Fatalf("config %s", js)
	}
	for _, bad := range [][]MCPServer{
		{{Name: "a b", URL: "u", Value: "v"}},
		{{Name: "a", Value: "v"}},
		{{Name: "a", URL: "u"}},
		{{Name: "a", URL: "u", Value: "v"}, {Name: "a", URL: "u", Value: "v"}},
		{},
	} {
		if _, _, err := MCPRoutes(bad...); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestStrictMCP(t *testing.T) {
	if got := strictMCP("claude", []string{"-p"}); strings.Join(got, " ") != "-p --strict-mcp-config" {
		t.Fatal(got)
	}
	if got := strictMCP("/usr/local/bin/claude", []string{"--strict-mcp-config"}); len(got) != 1 {
		t.Fatal(got)
	}
	if got := strictMCP("sh", []string{"-c", "x"}); len(got) != 2 {
		t.Fatal(got)
	}
}
