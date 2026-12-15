package main

import "testing"

func TestServerSocket(t *testing.T) {
	for _, tc := range []struct{ spec, host, port string }{
		{"tcp:5038", "127.0.0.1", "5038"},
		{"tcp:localhost:5037", "localhost", "5037"},
		{"tcp:[::1]:5037", "::1", "5037"},
	} {
		h, p, err := serverSocket(tc.spec)
		if err != nil || h != tc.host || p != tc.port {
			t.Errorf("%s: %s %s %v", tc.spec, h, p, err)
		}
	}
	for _, spec := range []string{"5037", "tcp:", "tcp:host", "tcp::5037", "tcp:host:0", "localfilesystem:/tmp/adb"} {
		if _, _, err := serverSocket(spec); err == nil {
			t.Errorf("%s: accepted", spec)
		}
	}
}
