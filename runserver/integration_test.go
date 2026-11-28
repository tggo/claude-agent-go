//go:build integration

package runserver

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tggo/claude-agent-go/runner"
	"github.com/tggo/claude-agent-go/transport"
)

// TestIntegrationRemoteToDockerSandbox: a program drives claude through
// transport.Remote; the runserver (here, on the host, listening on every
// interface) puts the run in a DockerSandbox behind the gateway. Asserts the
// run answers, and that the agent cannot reach the server's port from inside.
func TestIntegrationRemoteToDockerSandbox(t *testing.T) {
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
	route := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		route.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.DockerSandbox{
		Sandbox: transport.Sandbox{Name: "cagtest-remote", Image: image, Workspace: transport.Workspace{HostPath: ws},
			Network: transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts}},
		Engine: e, Routes: []transport.GatewayRoute{route}, GatewayImage: transport.DefaultGatewayImage,
	}
	t.Cleanup(func() { _ = sb.Down(context.Background()) })

	h, err := Handler(Config{Secret: secret, Transport: sb})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "0.0.0.0:0") // the worst case: reachable on every host interface
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	port := l.Addr().(*net.TCPAddr).Port
	rem := transport.Remote{URL: fmt.Sprintf("http://127.0.0.1:%d", port), Secret: secret}

	r := runner.New(runner.WithTransport(rem), runner.WithModel("haiku"), runner.WithMaxTurns(1),
		runner.WithTimeout(3*time.Minute), runner.WithToolLockdown())
	res, err := r.RunJSON(ctx, runner.Input{WorkDir: ws, Prompt: "Reply with exactly this word and nothing else: PONG"})
	if err != nil {
		t.Fatalf("remote run: %v", err)
	}
	if !strings.Contains(res.ResultText, "PONG") {
		t.Fatalf("result %q", res.ResultText)
	}

	// From inside the same sandbox, the control port is out of reach: not via
	// the host alias, not via the gateway (as a proxy or directly).
	sh := sb
	sh.Sandbox.Binary = "sh"
	sh.Sandbox.Image = "curlimages/curl:8.11.1"
	var out bytes.Buffer
	script := fmt.Sprintf(`
for u in http://host.docker.internal:%[1]d/healthz http://gateway:%[1]d/healthz http://172.17.0.1:%[1]d/healthz; do
  curl -s -m 5 -o /dev/null -w '%%{http_code}' "$u" | grep -q 204 && echo "REACHED $u"
  curl -s -m 5 --noproxy '*' -o /dev/null -w '%%{http_code}' "$u" | grep -q 204 && echo "REACHED-DIRECT $u"
done
echo probe-done`, port)
	p, err := transport.Start(ctx, sh, []string{"-c", script}, transport.CommandOpts{}, transport.Stdio{Stdin: strings.NewReader(""), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Wait()
	if !strings.Contains(out.String(), "probe-done") || strings.Contains(out.String(), "REACHED") {
		t.Fatalf("control port reachable from the sandbox:\n%s", out.String())
	}
}

// TestIntegrationRunserverImage runs runserver/Dockerfile's image with the
// documented lock-down flags and drives real claude in it through Remote.
func TestIntegrationRunserverImage(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	base := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	const image = "claude-agent-go/runserver:2.1.332"
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("image %s not built", image)
	}
	name := "cagtest-runserver"
	_ = exec.Command("docker", "rm", "-f", name).Run()
	args := []string{"run", "-d", "--name", name, "-p", "127.0.0.1::8090",
		"--read-only", "--tmpfs", "/tmp", "--tmpfs", "/home/agent:uid=1000,gid=1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "1024",
		"-e", "RUNSERVER_SECRET", "-e", "ANTHROPIC_API_KEY"}
	env := append(os.Environ(), "RUNSERVER_SECRET="+secret, "ANTHROPIC_API_KEY="+key)
	if base != "" {
		args = append(args, "-e", "ANTHROPIC_BASE_URL")
		env = append(env, "ANTHROPIC_BASE_URL="+base)
	}
	cmd := exec.Command("docker", append(args, image)...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker run: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	out, err := exec.Command("docker", "port", name, "8090").Output()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	rem := transport.Remote{URL: "http://" + addr, Secret: secret}
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(rem.URL + "/healthz")
		if err == nil && resp.StatusCode == http.StatusNoContent {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
			t.Fatalf("runserver not up: %v\n%s", err, logs)
		}
		time.Sleep(300 * time.Millisecond)
	}
	r := runner.New(runner.WithTransport(rem), runner.WithModel("haiku"), runner.WithMaxTurns(1),
		runner.WithTimeout(3*time.Minute), runner.WithToolLockdown())
	res, err := r.RunJSON(context.Background(), runner.Input{WorkDir: "/tmp", Prompt: "Reply with exactly this word and nothing else: PONG"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(res.ResultText, "PONG") {
		t.Fatalf("result %q", res.ResultText)
	}
}
