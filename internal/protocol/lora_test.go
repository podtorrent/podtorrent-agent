package protocol_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

func TestValidSHA256(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	for s, want := range map[string]bool{
		good:                    true,
		good[:63]:               false,
		good + "0":              false,
		strings.ToUpper(good):   false, // lowercase only
		strings.Repeat("g", 64): false,
		"../" + good[:61]:       false,
		"":                      false,
	} {
		if got := protocol.ValidSHA256(s); got != want {
			t.Errorf("%q: %v, want %v", s, got, want)
		}
	}
}

func TestLoraCheck(t *testing.T) {
	ok := protocol.Lora{Base: "b", Slots: 2, MaxBytes: 100, CacheBytes: 100}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*protocol.Lora){
		"no base":         func(l *protocol.Lora) { l.Base = "" },
		"long base":       func(l *protocol.Lora) { l.Base = strings.Repeat("x", 65) },
		"no slots":        func(l *protocol.Lora) { l.Slots = 0 },
		"too many slots":  func(l *protocol.Lora) { l.Slots = protocol.MaxLoraSlots + 1 },
		"no max":          func(l *protocol.Lora) { l.MaxBytes = 0 },
		"cache below max": func(l *protocol.Lora) { l.CacheBytes = 99 },
	} {
		l := ok
		mutate(&l)
		if l.Check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestReceiptLorasCompareOnlyWhenBothSay(t *testing.T) {
	two, three := protocol.Int(2), protocol.Int(3)
	base := protocol.Receipt{ID: "r", Node: "n", Model: "m", Status: 200}
	with := func(l *int) protocol.Receipt { r := base; r.Loras = l; return r }
	if !with(two).SameCounts(with(two)) || !with(two).SameCounts(with(nil)) || !with(nil).SameCounts(with(two)) {
		t.Error("equal or one-sided loras counts should match")
	}
	if with(two).SameCounts(with(three)) {
		t.Error("different loras counts matched")
	}
}

func TestLoraLibraryCheck(t *testing.T) {
	sha := strings.Repeat("a", 64)
	scale := 0.8
	base := func() protocol.Lora {
		return protocol.Lora{Base: "b", Slots: 2, MaxBytes: 100, CacheBytes: 100,
			Library: []protocol.LibraryLora{{Name: "cinematic", SHA256: sha, Size: 10, Label: "Cinematic", DefaultScale: &scale}}}
	}
	ok := base()
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	over := 2.5
	for name, mutate := range map[string]func(*protocol.Lora){
		"no name":       func(l *protocol.Lora) { l.Library[0].Name = "" },
		"upper name":    func(l *protocol.Lora) { l.Library[0].Name = "Cine" },
		"space in name": func(l *protocol.Lora) { l.Library[0].Name = "a b" },
		"long name":     func(l *protocol.Lora) { l.Library[0].Name = strings.Repeat("x", 65) },
		"bad sha":       func(l *protocol.Lora) { l.Library[0].SHA256 = "ABC" },
		"no size":       func(l *protocol.Lora) { l.Library[0].Size = 0 },
		"long label":    func(l *protocol.Lora) { l.Library[0].Label = strings.Repeat("x", 65) },
		"scale over 2":  func(l *protocol.Lora) { l.Library[0].DefaultScale = &over },
		"duplicate name": func(l *protocol.Lora) {
			l.Library = append(l.Library, l.Library[0])
		},
		"too many": func(l *protocol.Lora) {
			l.Library = nil
			for i := 0; i <= protocol.MaxLibraryLoras; i++ {
				l.Library = append(l.Library, protocol.LibraryLora{Name: fmt.Sprintf("n%d", i), SHA256: sha, Size: 1})
			}
		},
	} {
		l := base()
		mutate(&l)
		if l.Check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
