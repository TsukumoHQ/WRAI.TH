package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultHost and DefaultPort are where `serve` listens when nothing overrides
// them: loopback only, port 8090.
const (
	DefaultHost = "127.0.0.1"
	DefaultPort = "8090"
)

// ListenAddr resolves the address `agent-relay serve` binds (task 6bf68a70:
// two relays on one host without Docker port mapping).
//
// Host: RELAY_BIND, else 127.0.0.1. RELAY_BIND may also carry a port
// ("0.0.0.0:9000", "[::1]:9000"); its host part is the host, never the whole
// string, so host and port always compose into one well-formed address.
//
// Port, first one set wins: flagPort (serve --port), RELAY_PORT, PORT (the
// older name, kept), the port inside RELAY_BIND, 8090.
//
// getenv is os.Getenv in production; tests pass a map lookup.
func ListenAddr(flagPort string, getenv func(string) string) (host, port string, err error) {
	host = strings.TrimSpace(getenv("RELAY_BIND"))
	bindPort := ""
	if h, p, splitErr := net.SplitHostPort(host); splitErr == nil {
		host, bindPort = h, p
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		host = DefaultHost
	}
	for _, c := range []struct{ src, val string }{
		{"--port", flagPort},
		{"RELAY_PORT", getenv("RELAY_PORT")},
		{"PORT", getenv("PORT")},
		{"RELAY_BIND", bindPort},
	} {
		v := strings.TrimSpace(c.val)
		if v == "" {
			continue
		}
		if n, convErr := strconv.Atoi(v); convErr != nil || n < 1 || n > 65535 {
			return "", "", fmt.Errorf("%s %q is not a port (1-65535)", c.src, v)
		}
		return host, v, nil
	}
	return host, DefaultPort, nil
}

// ServePort is the port a relay started with this environment listens on
// (no --port flag known). Used by `status` and `update` to find the local
// relay; a malformed value falls back to the default.
func ServePort(getenv func(string) string) string {
	if _, port, err := ListenAddr("", getenv); err == nil {
		return port
	}
	return DefaultPort
}
