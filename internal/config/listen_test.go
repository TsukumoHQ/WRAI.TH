package config

import (
	"net"
	"testing"
)

// Task 6bf68a70: serve's listen address — --port flag, RELAY_PORT, PORT,
// RELAY_BIND — and the 8090 default.
func TestListenAddr(t *testing.T) {
	cases := []struct {
		name     string
		flag     string
		env      map[string]string
		wantAddr string
	}{
		{"default: neither set binds 127.0.0.1:8090", "", nil, "127.0.0.1:8090"},
		{"flag", "8091", nil, "127.0.0.1:8091"},
		{"RELAY_PORT", "", map[string]string{"RELAY_PORT": "8091"}, "127.0.0.1:8091"},
		{"PORT kept", "", map[string]string{"PORT": "8092"}, "127.0.0.1:8092"},
		{"flag wins over RELAY_PORT", "8093", map[string]string{"RELAY_PORT": "8094"}, "127.0.0.1:8093"},
		{"flag wins over PORT", "8093", map[string]string{"PORT": "8094"}, "127.0.0.1:8093"},
		{"RELAY_PORT wins over PORT", "", map[string]string{"RELAY_PORT": "8095", "PORT": "8096"}, "127.0.0.1:8095"},
		{"RELAY_BIND host + RELAY_PORT", "", map[string]string{"RELAY_BIND": "0.0.0.0", "RELAY_PORT": "9000"}, "0.0.0.0:9000"},
		{"RELAY_BIND host + flag", "9001", map[string]string{"RELAY_BIND": "192.168.1.5"}, "192.168.1.5:9001"},
		{"RELAY_BIND with port, nothing else", "", map[string]string{"RELAY_BIND": "0.0.0.0:9002"}, "0.0.0.0:9002"},
		{"RELAY_BIND with port + flag: one address", "9003", map[string]string{"RELAY_BIND": "0.0.0.0:9002"}, "0.0.0.0:9003"},
		{"RELAY_BIND with port + RELAY_PORT", "", map[string]string{"RELAY_BIND": "127.0.0.1:9002", "RELAY_PORT": "9004"}, "127.0.0.1:9004"},
		{"IPv6 bare host", "", map[string]string{"RELAY_BIND": "::1"}, "[::1]:8090"},
		{"IPv6 bracketed host", "", map[string]string{"RELAY_BIND": "[::1]"}, "[::1]:8090"},
		{"IPv6 host with port", "9005", map[string]string{"RELAY_BIND": "[::1]:9002"}, "[::1]:9005"},
		{"blank values ignored", " ", map[string]string{"RELAY_PORT": "", "RELAY_BIND": " "}, "127.0.0.1:8090"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host, port, err := ListenAddr(c.flag, func(k string) string { return c.env[k] })
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if got := net.JoinHostPort(host, port); got != c.wantAddr {
				t.Errorf("addr = %q, want %q", got, c.wantAddr)
			}
		})
	}
}

func TestListenAddrRejectsBadPort(t *testing.T) {
	for _, c := range []struct {
		flag string
		env  map[string]string
	}{
		{"abc", nil},
		{"0", nil},
		{"70000", nil},
		{"", map[string]string{"RELAY_PORT": "80x"}},
		{"", map[string]string{"PORT": "-1"}},
		{"", map[string]string{"RELAY_BIND": "0.0.0.0:http"}},
	} {
		if _, _, err := ListenAddr(c.flag, func(k string) string { return c.env[k] }); err == nil {
			t.Errorf("flag=%q env=%v: want error", c.flag, c.env)
		}
	}
	// A bad lower-precedence value does not matter once a higher one is set.
	if _, port, err := ListenAddr("8091", func(k string) string { return map[string]string{"PORT": "junk"}[k] }); err != nil || port != "8091" {
		t.Errorf("flag over junk PORT: port=%q err=%v", port, err)
	}
}

func TestServePort(t *testing.T) {
	if got := ServePort(func(string) string { return "" }); got != "8090" {
		t.Errorf("default = %q", got)
	}
	if got := ServePort(func(k string) string { return map[string]string{"RELAY_PORT": "8097"}[k] }); got != "8097" {
		t.Errorf("RELAY_PORT = %q", got)
	}
	if got := ServePort(func(k string) string { return map[string]string{"PORT": "junk"}[k] }); got != "8090" {
		t.Errorf("junk PORT = %q, want default", got)
	}
}
