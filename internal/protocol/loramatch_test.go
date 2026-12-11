package protocol

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

// header builds the 8-byte length and JSON header of a safetensors file with
// the given tensors.
func header(tensors map[string][]int64) []byte {
	hdr := map[string]any{"__metadata__": map[string]string{"format": "pt"}}
	for name, shape := range tensors {
		hdr[name] = map[string]any{"dtype": "F16", "shape": shape, "data_offsets": []int64{0, 0}}
	}
	h, _ := json.Marshal(hdr)
	return append(binary.LittleEndian.AppendUint64(nil, uint64(len(h))), h...)
}

func TestLoraMatchFit(t *testing.T) {
	// The same layer in the three key styles trainers use.
	diffusers := header(map[string][]int64{
		"transformer.transformer_blocks.0.attn1.to_q.lora_A.weight": {16, 2048},
		"transformer.transformer_blocks.0.attn1.to_q.lora_B.weight": {2048, 16}})
	comfy := header(map[string][]int64{
		"diffusion_model.transformer_blocks.0.attn1.to_q.lora_A.weight": {16, 2048},
		"diffusion_model.transformer_blocks.0.attn1.to_q.lora_B.weight": {2048, 16}})
	kohya := header(map[string][]int64{
		"lora_unet_transformer_blocks_0_attn1_to_q.lora_down.weight": {16, 2048},
		"lora_unet_transformer_blocks_0_attn1_to_q.lora_up.weight":   {2048, 16},
		"lora_unet_transformer_blocks_0_attn1_to_q.alpha":            {}})
	flux := header(map[string][]int64{
		"transformer.double_blocks.0.img_attn.qkv.lora_A.weight": {16, 3072},
		"transformer.double_blocks.0.img_attn.qkv.lora_B.weight": {9216, 16}})
	m := &LoraMatch{KeyContainsAny: []string{"transformer_blocks"}, KeyContainsNone: []string{"double_blocks", "single_blocks"}, Dims: []int64{2048, 4096}}
	for name, h := range map[string][]byte{"diffusers": diffusers, "comfyui": comfy, "kohya": kohya} {
		if err := m.Fit(h); err != nil {
			t.Errorf("%s style should fit: %v", name, err)
		}
	}
	err := m.Fit(flux)
	if err == nil || !strings.Contains(err.Error(), "transformer_blocks") {
		t.Fatalf("flux layers against an LTX-style match: %v", err)
	}
	for _, c := range []struct {
		name string
		m    *LoraMatch
		h    []byte
		want string // empty: fits
	}{
		{"nil", nil, flux, ""},
		{"empty", &LoraMatch{}, flux, ""},
		{"none hit", &LoraMatch{KeyContainsNone: []string{"double_blocks"}}, flux, `contains "double_blocks"`},
		{"none clear", &LoraMatch{KeyContainsNone: []string{"single_blocks"}}, flux, ""},
		{"dims miss", &LoraMatch{Dims: []int64{4096}}, flux, "no tensor has a dimension in [4096]"},
		{"dims hit on a side", &LoraMatch{Dims: []int64{9216}}, flux, ""},
		{"dims ignore 1-d and scalars", &LoraMatch{Dims: []int64{2048}}, header(map[string][]int64{"a.alpha": {2048}, "b": {}}), "no tensor has a dimension"},
		{"unreadable header passes", &LoraMatch{KeyContainsAny: []string{"x"}}, []byte("not safetensors at all"), ""},
		{"truncated header passes", &LoraMatch{KeyContainsAny: []string{"x"}}, flux[:20], ""},
	} {
		err := c.m.Fit(c.h)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

func TestLoraMatchCheck(t *testing.T) {
	long := strings.Repeat("x", 65)
	many := make([]string, 33)
	for i := range many {
		many[i] = "a"
	}
	for name, m := range map[string]*LoraMatch{
		"empty string": {KeyContainsAny: []string{""}},
		"long string":  {KeyContainsNone: []string{long}},
		"too many":     {KeyContainsAny: many},
		"zero dim":     {Dims: []int64{0}},
	} {
		if m.Check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := &LoraMatch{KeyContainsAny: []string{"a"}, KeyContainsNone: []string{"b"}, Dims: []int64{2048}}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	l := &Lora{Base: "b", Slots: 1, MaxBytes: 1, CacheBytes: 1, Match: &LoraMatch{Dims: []int64{-1}}}
	if l.Check() == nil {
		t.Fatal("lora.Check ignores a bad match")
	}
	// An older node's or network's JSON ignores the field; ours reads it.
	var back Lora
	if err := json.Unmarshal([]byte(`{"base":"b","slots":1,"max_bytes":1,"cache_bytes":1,"match":{"key_contains_any":["x"]}}`), &back); err != nil || back.Match == nil || back.Match.KeyContainsAny[0] != "x" {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}
