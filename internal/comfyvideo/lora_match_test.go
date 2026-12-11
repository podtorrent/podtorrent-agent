package comfyvideo

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

func tensorsFile(tensors map[string][]int64) []byte {
	hdr, off := map[string]any{}, int64(0)
	for name, shape := range tensors {
		n := int64(4)
		for _, d := range shape {
			n *= d
		}
		hdr[name] = map[string]any{"dtype": "F32", "shape": shape, "data_offsets": []int64{off, off + n}}
		off += n
	}
	h, _ := json.Marshal(hdr)
	return append(append(binary.LittleEndian.AppendUint64(nil, uint64(len(h))), h...), make([]byte, off)...)
}

func matchAdapter(t *testing.T, m *protocol.LoraMatch) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	a, err := New(Config{ComfyURL: "http://127.0.0.1:1", Workflows: map[string]json.RawMessage{"default": json.RawMessage(loraWorkflow)},
		Model: "m", Sizes: []string{"512x512"}, Modality: "image", LoraDir: dir, LoraSlots: 2, MaxLoraBytes: 1 << 20, LoraMatch: m})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir
}

func TestLoraMatchRefusesUploadAndRequest(t *testing.T) {
	m := &protocol.LoraMatch{KeyContainsAny: []string{"transformer_blocks"}, KeyContainsNone: []string{"double_blocks"}}
	a, dir := matchAdapter(t, m)

	// Each key style trainers use is accepted.
	for name, key := range map[string]string{
		"diffusers": "transformer.transformer_blocks.0.attn1.to_q.lora_A.weight",
		"comfyui":   "diffusion_model.transformer_blocks.0.attn1.to_q.lora_A.weight",
		"kohya":     "lora_unet_transformer_blocks_0_attn1_to_q.lora_down.weight",
	} {
		b := tensorsFile(map[string][]int64{key: {4, 8}})
		if rec := put(a, sum(b), b); rec.Code != http.StatusCreated {
			t.Fatalf("%s style: %d %s", name, rec.Code, rec.Body)
		}
	}

	// Another family is refused at upload, naming the file, and nothing is kept.
	bad := tensorsFile(map[string][]int64{"transformer.double_blocks.0.img_attn.qkv.lora_A.weight": {4, 8}})
	badSha := sum(bad)
	rec := put(a, badSha, bad)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), badSha) || !strings.Contains(rec.Body.String(), "does not fit") {
		t.Fatalf("upload of a misfit: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, loraFile(badSha))); err == nil {
		t.Fatal("a refused LoRA was kept")
	}

	// A misfit already in the folder (a library file) is refused at the request.
	if err := os.WriteFile(filepath.Join(dir, loraFile(badSha)), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader([]byte(
		`{"model":"m","prompt":"x","loras":[{"sha256":"`+badSha+`"}]}`)))
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), badSha) {
		t.Fatalf("request naming a misfit: %d %s", w.Code, w.Body)
	}
}

func TestLoraMatchAbsentAllowsEverything(t *testing.T) {
	a, _ := matchAdapter(t, nil)
	b := tensorsFile(map[string][]int64{"anything": {1, 1}})
	if rec := put(a, sum(b), b); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestLoraMatchConfigChecked(t *testing.T) {
	_, err := New(Config{ComfyURL: "http://x", Model: "m", Sizes: []string{"512x512"}, Modality: "image",
		Workflows: map[string]json.RawMessage{"default": json.RawMessage(`{"1":{"inputs":{"t":"{{prompt}}"}}}`)},
		LoraMatch: &protocol.LoraMatch{Dims: []int64{0}}})
	if err == nil {
		t.Fatal("a bad match was accepted")
	}
}
