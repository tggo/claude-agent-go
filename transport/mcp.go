package transport

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/tggo/claude-agent-go/mcp"
)

// MCPServer is one HTTP MCP server a sandboxed agent may use. Nothing is
// read from the local Claude Code config: name, URL and credential are given
// explicitly, and a sandbox has no MCP server that is not listed here.
type MCPServer struct {
	// Name is the server name the agent sees (tools are mcp__<Name>__*).
	Name string
	// URL is the server's endpoint, reached by the gateway (not the agent).
	URL string
	// Header carries the credential; default "Authorization".
	Header string
	// Value is the header's full value, e.g. "Bearer <token>". Required.
	Value string
}

var mcpName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// MCPRoutes turns servers into gateway routes, which hold the credentials,
// and the --mcp-config JSON for the agent, which points each server at its
// route and holds none. Pass the routes to DockerSandbox/AppleSandbox.Routes
// and the config as runner.Input.MCPConfigPath; add the names to
// runner.WithToolLockdown to let the agent use only those tools.
func MCPRoutes(servers ...MCPServer) ([]GatewayRoute, string, error) {
	var routes []GatewayRoute
	cfg := map[string]mcp.ServerConfig{}
	for _, s := range servers {
		if !mcpName.MatchString(s.Name) {
			return nil, "", fmt.Errorf("mcp: bad server name %q", s.Name)
		}
		if _, dup := cfg[s.Name]; dup {
			return nil, "", fmt.Errorf("mcp: duplicate server %q", s.Name)
		}
		if s.URL == "" || s.Value == "" {
			return nil, "", fmt.Errorf("mcp: server %q needs a URL and a credential value", s.Name)
		}
		h := s.Header
		if h == "" {
			h = "Authorization"
		}
		routes = append(routes, GatewayRoute{Name: "mcp-" + s.Name, Upstream: s.URL, Header: h, Value: s.Value})
		cfg[s.Name] = mcp.ServerConfig{Type: "http", URL: GatewayURL("mcp-"+s.Name) + "/"}
	}
	js, err := mcp.ConfigJSON(cfg)
	if err != nil {
		return nil, "", err
	}
	return routes, js, nil
}

// strictMCP makes MCP deny-by-default for a sandboxed claude: with
// --strict-mcp-config the CLI loads only servers given by --mcp-config, never
// a .mcp.json from the workspace. Other binaries are left alone.
func strictMCP(binary string, args []string) []string {
	if filepath.Base(binary) != "claude" || slices.Contains(args, "--strict-mcp-config") {
		return args
	}
	return append(append([]string(nil), args...), "--strict-mcp-config")
}
