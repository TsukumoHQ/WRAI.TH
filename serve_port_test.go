package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Task 6bf68a70: `agent-relay serve` takes a listen port (--port, RELAY_PORT).

// runMainEnv makes the test binary act as agent-relay: when set, TestMain runs
// main() with these space-separated arguments instead of the tests. The
// serve tests below re-exec the test binary with it, so the real startServer
// (flag parsing, bind, DB init, /healthz) runs in a child process.
const runMainEnv = "AGENT_RELAY_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if args, ok := os.LookupEnv(runMainEnv); ok {
		os.Args = append([]string{"agent-relay"}, strings.Fields(args)...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	_ = l.Close()
	return port
}

// startServe runs `agent-relay <args>` as a child with a throwaway HOME and
// RELAY_DB plus env, and stops it (SIGINT) when the test ends. The returned
// channel closes when the child exits.
func startServe(t *testing.T, args string, env ...string) <-chan struct{} {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		runMainEnv+"="+args,
		"HOME="+dir,
		"RELAY_DB="+filepath.Join(dir, "relay.db"),
		"RELAY_PORT=", "PORT=", "RELAY_BIND=",
	)
	cmd.Env = append(cmd.Env, env...)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			t.Logf("serve output:\n%s", out.String())
		}
	})
	return done
}

// waitHealthz polls http://127.0.0.1:<port>/healthz until 200, the child
// exits, or timeout.
func waitHealthz(t *testing.T, port string, exited <-chan struct{}) {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%s/healthz", port)
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			t.Fatalf("serve exited before %s answered", url)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = resp.Status
		} else {
			last = err.Error()
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("no 200 from %s: %s", url, last)
}

func listening(port string) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func TestServePortFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a relay")
	}
	port := freePort(t)
	waitHealthz(t, port, startServe(t, "serve --port "+port))
}

func TestServeRelayPortEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a relay")
	}
	port := freePort(t)
	waitHealthz(t, port, startServe(t, "serve", "RELAY_PORT="+port))
}

func TestServeFlagWinsOverEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a relay")
	}
	flagPort, envPort := freePort(t), freePort(t)
	for envPort == flagPort {
		envPort = freePort(t)
	}
	exited := startServe(t, "serve --port="+flagPort, "RELAY_PORT="+envPort, "RELAY_BIND=127.0.0.1:"+envPort)
	waitHealthz(t, flagPort, exited)
	if listening(envPort) {
		t.Errorf("RELAY_PORT %s is listening too; the flag must win", envPort)
	}
}

func TestParseServeArgs(t *testing.T) {
	for _, c := range []struct {
		args     []string
		wantPort string
		wantHelp bool
		wantErr  bool
	}{
		{nil, "", false, false},
		{[]string{"--port", "8091"}, "8091", false, false},
		{[]string{"--port=8091"}, "8091", false, false},
		{[]string{"-port", "8091"}, "8091", false, false},
		{[]string{"--help"}, "", true, false},
		{[]string{"-h"}, "", true, false},
		{[]string{"--port"}, "", false, true},
		{[]string{"--port", "--help"}, "", false, true},
		{[]string{"--port="}, "", false, true},
		{[]string{"--prot", "8091"}, "", false, true},
		{[]string{"8091"}, "", false, true},
	} {
		o, err := parseServeArgs(c.args)
		if (err != nil) != c.wantErr {
			t.Errorf("%v: err = %v, wantErr %v", c.args, err, c.wantErr)
			continue
		}
		if err == nil && (o.port != c.wantPort || o.help != c.wantHelp) {
			t.Errorf("%v: got %+v", c.args, o)
		}
	}
}

func TestServeUsageDocumentsPort(t *testing.T) {
	for _, want := range []string{"--port <port>", "RELAY_PORT", "PORT", "RELAY_BIND", "default 8090"} {
		if !strings.Contains(serveUsage, want) {
			t.Errorf("serve --help lacks %q", want)
		}
	}
}
