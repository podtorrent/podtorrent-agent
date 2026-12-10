package agent

import (
	"fmt"
	"github.com/podtorrent/podtorrent-agent/internal/protocol"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A file that cannot fit even with every idle LoRA gone must be refused
// without deleting any of them.
func TestMakeRoomRefusesWithoutEvicting(t *testing.T) {
	var deletes atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer engine.Close()
	a := New(Config{EngineURL: engine.URL})
	now := time.Now()
	sha := func(i int) string { return fmt.Sprintf("%064d", i) }
	a.loras.held[sha(1)] = &loraEntry{size: 1000, used: now, refs: 1} // in use
	a.loras.held[sha(2)] = &loraEntry{size: 1000, used: now.Add(-time.Hour)}
	a.loras.held[sha(3)] = &loraEntry{size: 1000, used: now.Add(-time.Minute)}

	if err := a.makeRoom(1800, 2500); err == nil { // 1000 in use + 1800 > 2500
		t.Fatal("a file that cannot fit was accepted")
	}
	if err := a.makeRoom(3000, 2500); err == nil { // bigger than the whole cache
		t.Fatal("a file bigger than the cache was accepted")
	}
	if n := deletes.Load(); n != 0 || len(a.loras.held) != 3 {
		t.Fatalf("refused, but %d deletes happened and %d LoRAs remain", n, len(a.loras.held))
	}
	if a.loras.reserved != 0 {
		t.Fatalf("a refusal reserved %d bytes", a.loras.reserved)
	}

	// A file that fits after evicting the least recently used one is accepted.
	if err := a.makeRoom(400, 2500); err != nil {
		t.Fatal(err)
	}
	if deletes.Load() != 1 || a.loras.held[sha(2)] != nil || a.loras.held[sha(3)] == nil || a.loras.reserved != 400 {
		t.Fatalf("expected only the oldest idle LoRA evicted: deletes=%d held=%d reserved=%d", deletes.Load(), len(a.loras.held), a.loras.reserved)
	}
}

// A library file is never evicted, never dropped by the network, and does not
// count against the cache.
func TestLibraryLoraIsPinned(t *testing.T) {
	var deletes atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer engine.Close()
	a := New(Config{EngineURL: engine.URL})
	now := time.Now()
	lib, up := fmt.Sprintf("%064d", 1), fmt.Sprintf("%064d", 2)
	a.loras.held[lib] = &loraEntry{size: 2000, used: now.Add(-time.Hour), pinned: true}
	a.loras.held[up] = &loraEntry{size: 1000, used: now}

	// The 2000 pinned bytes do not count: 1000 held + 2000 new needs one eviction, and the
	// oldest file (the pinned one) is not the victim.
	if err := a.makeRoom(2000, 2500); err != nil {
		t.Fatal(err)
	}
	if a.loras.held[lib] == nil || a.loras.held[up] != nil {
		t.Fatalf("expected the upload evicted and the library file kept")
	}

	a.manifest.Models = []protocol.Model{{ID: "m", Modality: "image", Lora: &protocol.Lora{Base: "b", Slots: 1, MaxBytes: 1, CacheBytes: 1}}}
	a.loraDrop(lib)
	if a.loras.held[lib] == nil || a.loras.held[lib].drop || deletes.Load() != 1 {
		t.Fatalf("a lora_drop touched a library file: deletes=%d", deletes.Load())
	}
}
