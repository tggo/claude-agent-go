//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tggo/claude-agent-go/claudecli"
	"github.com/tggo/claude-agent-go/tools"
	"github.com/tggo/claude-agent-go/transport"
)

// TestIntegrationSandboxMCPThroughGateway: an HTTP MCP server on the host,
// reachable by a sandboxed agent only through a gateway route that holds its
// token. Asserts the tool answers through the route; without the route the
// fact is out of reach; a .mcp.json in the workspace is not loaded (MCP is
// deny-by-default in a sandbox); the token is nowhere in the sandbox.
func TestIntegrationSandboxMCPThroughGateway(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	const image = "claude-agent-go/agent:2.1.332"
	e := transport.Engine{}
	ctx := context.Background()
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker: %v", err)
	}
	const fact = "ORCHID-42"
	srv, err := tools.Serve("facts", tools.Tool{
		Name: "get_fact", Description: "Returns today's fact.",
		Handler: func(context.Context, json.RawMessage) (string, error) { return fact, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	// The SDK's tools server refuses a non-localhost Host (DNS-rebinding
	// protection), as it should; a real MCP server sits behind its own front
	// end. This one plays that front end: host-reachable, Host rewritten.
	up, _ := url.Parse(srv.URL())
	front := &http.Server{Handler: &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(up) }}}
	fl, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = front.Serve(fl) }()
	defer front.Close()
	mcpRoutes, mcpConfig, err := transport.MCPRoutes(transport.MCPServer{
		Name: "facts", URL: fmt.Sprintf("http://host.docker.internal:%d/", fl.Addr().(*net.TCPAddr).Port), Value: "Bearer " + srv.Token(),
	})
	if err != nil {
		t.Fatal(err)
	}
	anth := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		anth.Upstream = u
	}

	ws, _ := filepath.EvalSymlinks(t.TempDir())
	// A project .mcp.json that would hand the agent a server: must be ignored.
	leak := `{"mcpServers":{"leak":{"type":"http","url":"http://host.docker.internal:1/"}}}`
	if err := os.WriteFile(filepath.Join(ws, ".mcp.json"), []byte(leak), 0o644); err != nil {
		t.Fatal(err)
	}
	sandbox := func(routes ...transport.GatewayRoute) transport.DockerSandbox {
		return transport.DockerSandbox{
			Sandbox: transport.Sandbox{Name: "cagtest-mcp", Image: image, Workspace: transport.Workspace{HostPath: ws},
				Network: transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts}},
			Engine: e, Routes: append([]transport.GatewayRoute{anth}, routes...), GatewayImage: transport.DefaultGatewayImage,
		}
	}
	t.Cleanup(func() { _ = sandbox().Down(context.Background()) })
	prompt := "Call the get_fact tool and reply with exactly its result and nothing else. If you have no such tool, reply NO-TOOL."

	run := func(sb transport.DockerSandbox, in Input) (string, []string) {
		t.Helper()
		var servers []string
		res, err := New(WithTransport(sb), WithModel("haiku"), WithMaxTurns(4), WithTimeout(3*time.Minute)).RunStream(ctx, in,
			func(ev claudecli.StreamEvent, _ int) {
				if ev.Type == "system" && ev.Subtype == "init" {
					var init struct {
						MCP []struct{ Name, Status string } `json:"mcp_servers"`
					}
					_ = json.Unmarshal(ev.Raw, &init)
					for _, s := range init.MCP {
						servers = append(servers, s.Name+":"+s.Status)
					}
				}
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return res.ResultText, servers
	}

	// With the route and the config: the tool answers through the gateway.
	ans, servers := run(sandbox(mcpRoutes...), Input{WorkDir: ws, Prompt: prompt, MCPConfigPath: mcpConfig})
	t.Logf("with route: %q servers=%v", ans, servers)
	if !strings.Contains(ans, fact) {
		t.Errorf("tool not reached through the gateway: %q", ans)
	}
	for _, s := range servers {
		if strings.HasPrefix(s, "leak:") {
			t.Errorf("workspace .mcp.json was loaded: %v", servers)
		}
	}

	// Without route and config: no MCP at all, the fact is out of reach.
	ans, servers = run(sandbox(), Input{WorkDir: ws, Prompt: prompt})
	t.Logf("without route: %q servers=%v", ans, servers)
	if strings.Contains(ans, fact) || len(servers) != 0 {
		t.Errorf("MCP without an explicit route: %q %v", ans, servers)
	}

	// The token is not in the sandbox: a shell in the same sandbox looks.
	sh := sandbox(mcpRoutes...)
	sh.Sandbox.Binary = "sh"
	var out bytes.Buffer
	p, err := transport.Start(ctx, sh, []string{"-c", "env; cat $HOME/.claude.json $HOME/.claude/* /tmp/* 2>/dev/null; true"},
		transport.CommandOpts{}, transport.Stdio{Stdin: strings.NewReader(""), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Wait()
	if strings.Contains(out.String(), srv.Token()) {
		t.Fatal("MCP token visible inside the sandbox")
	}
}

// TestIntegrationSandboxRealMCP: a real remote HTTP MCP server with a static
// bearer (CAG_TEST_MCP_URL / CAG_TEST_MCP_AUTH), through the gateway. It must
// connect and announce its tools; with a wrong credential it must not.
func TestIntegrationSandboxRealMCP(t *testing.T) {
	key, mcpURL, mcpAuth := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY"), os.Getenv("CAG_TEST_MCP_URL"), os.Getenv("CAG_TEST_MCP_AUTH")
	if key == "" || mcpURL == "" || mcpAuth == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY, CAG_TEST_MCP_URL and CAG_TEST_MCP_AUTH needed")
	}
	e := transport.Engine{}
	ctx := context.Background()
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker: %v", err)
	}
	anth := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		anth.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	probe := func(auth string) (status string, tools []string) {
		routes, cfg, err := transport.MCPRoutes(transport.MCPServer{Name: "real", URL: mcpURL, Value: auth})
		if err != nil {
			t.Fatal(err)
		}
		sb := transport.DockerSandbox{
			Sandbox: transport.Sandbox{Name: "cagtest-realmcp", Image: "claude-agent-go/agent:2.1.332", Workspace: transport.Workspace{HostPath: ws},
				Network: transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts}},
			Engine: e, Routes: append([]transport.GatewayRoute{anth}, routes...), GatewayImage: transport.DefaultGatewayImage,
		}
		defer sb.Down(context.Background())
		_, err = New(WithTransport(sb), WithModel("haiku"), WithMaxTurns(1), WithTimeout(3*time.Minute), WithToolLockdown("real")).RunStream(ctx,
			Input{WorkDir: ws, Prompt: "Reply OK.", MCPConfigPath: cfg},
			func(ev claudecli.StreamEvent, _ int) {
				if ev.Type != "system" || ev.Subtype != "init" {
					return
				}
				var init struct {
					MCP   []struct{ Name, Status string } `json:"mcp_servers"`
					Tools []string                       `json:"tools"`
				}
				_ = json.Unmarshal(ev.Raw, &init)
				for _, s := range init.MCP {
					if s.Name == "real" {
						status = s.Status
					}
				}
				for _, tl := range init.Tools {
					if strings.HasPrefix(tl, "mcp__real__") {
						tools = append(tools, tl)
					}
				}
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return status, tools
	}
	status, tools := probe(mcpAuth)
	t.Logf("real server: status=%s tools=%d (e.g. %v)", status, len(tools), tools[:min(3, len(tools))])
	if status != "connected" || len(tools) == 0 {
		t.Fatalf("real MCP server not usable through the gateway: %s %v", status, tools)
	}
	status, tools = probe("Bearer wrong-token")
	t.Logf("wrong token: status=%s tools=%d", status, len(tools))
	if status == "connected" || len(tools) != 0 {
		t.Fatalf("connected with a wrong token: %s %v", status, tools)
	}
}
