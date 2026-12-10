package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestCheckLoraURL(t *testing.T) {
	hosts := []string{"api.example.net", "files.example.net"}
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{"https://api.example.net/loras/abc?sig=1", true},
		{"https://FILES.example.net:443/x", true}, // case does not matter
		{"https://api.example.net:8443/x", false}, // only the https port
		{"https://api.example.net:6379/", false},
		{"http://api.example.net/x", false}, // not https
		{"ftp://api.example.net/x", false},
		{"https://user:pw@api.example.net/x", false}, // credentials in the URL
		{"https://api.example.net.evil.test/x", false},
		{"https://evil.test/x", false},
		{"https://127.0.0.1/x", false}, // bare addresses, whatever the list says
		{"https://[::1]/x", false},
		{"https://169.254.169.254/latest/meta-data", false},
		{"https://localhost/x", false},
		{"https://a.localhost/x", false},
		{"//api.example.net/x", false},
		{"/x", false},
		{"", false},
	} {
		_, err := checkLoraURL(c.url, hosts)
		if (err == nil) != c.ok {
			t.Errorf("%q: err=%v, want ok=%v", c.url, err, c.ok)
		}
	}
	// A bare address is refused even when someone lists it.
	if _, err := checkLoraURL("https://10.0.0.5/x", []string{"10.0.0.5"}); err == nil {
		t.Error("a listed bare address was accepted")
	}
}

func TestLoraHosts(t *testing.T) {
	a := New(Config{NetworkURL: "wss://Network.Example.net:443/v0/node/connect"})
	got := a.loraHosts([]string{"Files.Example.net", " ", "network.example.net"})
	if strings.Join(got, ",") != "network.example.net,files.example.net" {
		t.Errorf("outbound mode: %v", got)
	}
	// Inbound mode has no network host of its own: only what welcome lists.
	b := New(Config{})
	if got := b.loraHosts(nil); len(got) != 0 {
		t.Errorf("inbound mode, no list: %v", got)
	}
}

func TestPublicDialerRefusesInternalAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "10.1.2.3:443", "192.168.0.9:443", "172.16.0.1:443",
		"169.254.169.254:80", "[::1]:443", "[fe80::1]:443", "0.0.0.0:443", "[::ffff:127.0.0.1]:443", "224.0.0.1:443", "100.64.0.1:443", "198.18.0.1:443", "192.0.0.1:443", "240.0.0.1:443",
		"[64:ff9b::808:808]:443", "[2002:7f00:1::]:443"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := publicDialer(ctx, "tcp", addr)
		cancel()
		if err == nil {
			_ = conn.Close()
			t.Errorf("dialed %s", addr)
		}
	}
}

type stall struct{ ctx context.Context }

func (s stall) Read([]byte) (int, error) { <-s.ctx.Done(); return 0, s.ctx.Err() }

func TestIdleReaderCancelsAStalledTransfer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newIdleReader(stall{ctx}, 30*time.Millisecond, cancel)
	defer r.stop()
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(r); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a stalled read ended without an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a stalled transfer was not cancelled")
	}
}

func TestLoraStore(t *testing.T) {
	s := newLoraStore()
	now := time.Now()
	for i := 0; i < maxStatusLoras+10; i++ {
		s.held[fmt.Sprintf("%064d", i)] = &loraEntry{size: 1, used: now.Add(time.Duration(i) * time.Second)}
	}
	newest := fmt.Sprintf("%064d", maxStatusLoras+9)
	s.held[newest].drop = true // hidden once a drop is pending
	got := s.list()
	if len(got) != maxStatusLoras {
		t.Fatalf("status lists %d LoRAs, want the cap of %d", len(got), maxStatusLoras)
	}
	if got[0] == newest {
		t.Error("a LoRA with a drop pending is listed")
	}
	if got[0] != fmt.Sprintf("%064d", maxStatusLoras+8) {
		t.Errorf("not most recently used first: %s", got[0])
	}

	a, b := fmt.Sprintf("%064d", 1), fmt.Sprintf("%064d", 2)
	if missing, ok := s.take([]string{a, strings.Repeat("f", 64)}); ok || missing != strings.Repeat("f", 64) {
		t.Errorf("take of an unknown LoRA: %q %v", missing, ok)
	}
	if s.held[a].refs != 0 {
		t.Error("a failed take left a reference")
	}
	if _, ok := s.take([]string{a, b}); !ok || s.held[a].refs != 1 || s.held[b].refs != 1 {
		t.Error("take did not hold both")
	}
	s.held[a].drop = true
	if _, ok := s.take([]string{a}); ok {
		t.Error("a LoRA with a drop pending was taken")
	}
}

func TestLoraCount(t *testing.T) {
	for body, want := range map[string]int{
		`{"model":"m"}`: 0,
		`{"loras":[]}`:  0,
		`{"loras":[{"sha256":"a"},{"sha256":"b"}]}`: 2,
		`not json`: 0,
	} {
		if got := loraCount([]byte(body)); got != want {
			t.Errorf("%s: %d, want %d", body, got, want)
		}
	}
}
