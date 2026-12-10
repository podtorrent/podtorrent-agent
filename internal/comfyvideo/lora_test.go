package comfyvideo

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

const loraWorkflow = `{"1":{"inputs":{"text":"{{prompt}}","a":"{{lora1}}","as":"{{lora1_scale}}","b":"{{lora2}}","bs":"{{lora2_scale}}"}}}`

// safetensors builds a small valid safetensors file with one 4-byte tensor.
func safetensors(extra byte) []byte {
	hdr := []byte(`{"w":{"dtype":"F32","shape":[1],"data_offsets":[0,4]}}`)
	b := binary.LittleEndian.AppendUint64(nil, uint64(len(hdr)))
	b = append(b, hdr...)
	return append(b, 1, 2, 3, extra)
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func loraAdapter(t *testing.T, slots int, workflow string) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	a, err := New(Config{ComfyURL: "http://127.0.0.1:1", Workflows: map[string]json.RawMessage{"default": json.RawMessage(workflow)},
		Model: "m", Sizes: []string{"512x512"}, Modality: "image", LoraDir: dir, LoraSlots: slots, MaxLoraBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir
}

func put(a *Adapter, sha string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/v1/loras/"+sha, bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	return rec
}

func TestLoraConfigChecks(t *testing.T) {
	dir := t.TempDir()
	base := Config{ComfyURL: "http://x", Model: "m", Sizes: []string{"512x512"}, Modality: "image"}
	for _, c := range []struct {
		name, wf string
		slots    int
		dir      string
		want     string
	}{
		{"slots without dir", loraWorkflow, 2, "", "lora dir"},
		{"dir is not a folder", loraWorkflow, 2, filepath.Join(dir, "none"), "not a folder"},
		{"too many slots", loraWorkflow, 5, dir, "from 0 to 4"},
		{"workflow lacks a slot", `{"1":{"inputs":{"t":"{{prompt}}","a":"{{lora1}}","as":"{{lora1_scale}}"}}}`, 2, dir, "lora2"},
		{"workflow beyond slots", loraWorkflow, 1, dir, "beyond the 1 lora slots"},
		{"workflow uses loras while off", loraWorkflow, 0, "", "set -lora-slots"},
	} {
		cfg := base
		cfg.Workflows, cfg.LoraSlots, cfg.LoraDir = map[string]json.RawMessage{"default": json.RawMessage(c.wf)}, c.slots, c.dir
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error containing %q", c.name, err, c.want)
		}
	}
	// With LoRAs on, an operator cannot declare a param that clashes with the
	// placeholders; with them off those are ordinary names and keep working.
	param := []protocol.Param{{Name: "lora1", Type: "string", Default: json.RawMessage(`"x"`)}}
	cfg := base
	cfg.Workflows, cfg.LoraSlots, cfg.LoraDir, cfg.Params = map[string]json.RawMessage{"default": json.RawMessage(loraWorkflow)}, 2, dir, param
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("a param named lora1 with lora slots on: %v", err)
	}
	cfg = base
	cfg.Workflows = map[string]json.RawMessage{"default": json.RawMessage(`{"1":{"inputs":{"t":"{{prompt}}","l":"{{lora1}}"}}}`)}
	cfg.Params = param
	if _, err := New(cfg); err != nil {
		t.Errorf("an existing param named lora1 with lora slots off broke: %v", err)
	}
}

func TestLoraDirWithGlobCharacters(t *testing.T) {
	name := "loras [v2] *"
	if runtime.GOOS == "windows" {
		name = "loras [v2]" // Windows forbids * in names; brackets still reach filepath.Glob
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{ComfyURL: "http://x", Workflows: map[string]json.RawMessage{"default": json.RawMessage(loraWorkflow)},
		Model: "m", Sizes: []string{"512x512"}, Modality: "image", LoraDir: dir, LoraSlots: 2})
	if err != nil {
		t.Fatal(err)
	}
	f := safetensors(6)
	if rec := put(a, sum(f), f); rec.Code != http.StatusCreated {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/loras", nil))
	if !strings.Contains(rec.Body.String(), sum(f)) {
		t.Fatalf("list in a folder with glob characters in its name: %s", rec.Body)
	}
}

func TestLoraNullFileAndLeftovers(t *testing.T) {
	dir := t.TempDir()
	leftover := filepath.Join(dir, "pt-"+strings.Repeat("a", 64)+".safetensors.part-123")
	if err := os.WriteFile(leftover, []byte("cut off"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{ComfyURL: "http://x", Workflows: map[string]json.RawMessage{"default": json.RawMessage(loraWorkflow)},
		Model: "m", Sizes: []string{"512x512"}, Modality: "image", LoraDir: dir, LoraSlots: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); err == nil {
		t.Error("an upload cut short by a crash was not cleaned up")
	}
	b, err := os.ReadFile(filepath.Join(dir, nullLora))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readSafetensorsHeader(bytes.NewReader(b), int64(len(b))); err != nil {
		t.Errorf("the no-op LoRA is not a valid safetensors file: %v", err)
	}
}

func TestPutListDeleteLora(t *testing.T) {
	a, dir := loraAdapter(t, 2, loraWorkflow)
	f := safetensors(4)
	sha := sum(f)
	if rec := put(a, sha, f); rec.Code != http.StatusCreated {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	if b, err := os.ReadFile(filepath.Join(dir, loraFile(sha))); err != nil || !bytes.Equal(b, f) {
		t.Fatalf("stored file differs: %v", err)
	}
	if rec := put(a, sha, f); rec.Code != http.StatusOK {
		t.Fatalf("second put: %d", rec.Code)
	}

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/loras", nil))
	var list struct {
		Data []struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Data) != 1 || list.Data[0].SHA256 != sha || list.Data[0].Size != int64(len(f)) {
		t.Fatalf("list (the no-op file must not appear): %s", rec.Body)
	}

	// A job that has not ended keeps it.
	a.jobs["j"] = &job{ID: "j", Status: "in_progress", Loras: []string{sha}}
	del := func() int {
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/loras/"+sha, nil))
		return rec.Code
	}
	if c := del(); c != http.StatusConflict {
		t.Fatalf("delete while a job uses it: %d", c)
	}
	a.jobs["j"].Status = "completed"
	if c := del(); c != http.StatusNoContent {
		t.Fatalf("delete: %d", c)
	}
	if c := del(); c != http.StatusNoContent {
		t.Fatalf("delete of a LoRA not held: %d", c)
	}
	if got := a.loraNames(); len(got) != 1 || got[0] != nullLora {
		t.Fatalf("files left: %v", got)
	}
}

func TestPutLoraRefusals(t *testing.T) {
	a, dir := loraAdapter(t, 1, `{"1":{"inputs":{"t":"{{prompt}}","a":"{{lora1}}","as":"{{lora1_scale}}"}}}`)
	good := safetensors(9)
	pickle := append([]byte("\x80\x04\x95"), bytes.Repeat([]byte{1}, 40)...)
	hugeHeader := binary.LittleEndian.AppendUint64(nil, 1<<40)
	badOffsets := func() []byte {
		hdr := []byte(`{"w":{"dtype":"F32","shape":[1],"data_offsets":[0,400]}}`)
		return append(append(binary.LittleEndian.AppendUint64(nil, uint64(len(hdr))), hdr...), 1, 2, 3, 4)
	}()
	for _, c := range []struct {
		name string
		sha  string
		body []byte
		want int
	}{
		{"hash does not match", strings.Repeat("0", 64), good, http.StatusBadRequest},
		{"bad sha in path", "nothex", good, http.StatusBadRequest},
		{"pickle, not safetensors", sum(pickle), pickle, http.StatusBadRequest},
		{"header length past the file", sum(hugeHeader), append(hugeHeader, make([]byte, 16)...), http.StatusBadRequest},
		{"tensor outside the file", sum(badOffsets), badOffsets, http.StatusBadRequest},
		{"empty", sum(nil), nil, http.StatusBadRequest},
		{"too large", strings.Repeat("1", 64), make([]byte, 2<<20), http.StatusRequestEntityTooLarge},
	} {
		if rec := put(a, c.sha, c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != nullLora {
			t.Errorf("a refused upload left %s", e.Name())
		}
	}
}

func TestPutLoraBodyShorterThanLength(t *testing.T) {
	a, dir := loraAdapter(t, 1, `{"1":{"inputs":{"t":"{{prompt}}","a":"{{lora1}}","as":"{{lora1_scale}}"}}}`)
	f := safetensors(3)
	req := httptest.NewRequest(http.MethodPut, "/v1/loras/"+sum(f), bytes.NewReader(f[:len(f)-2]))
	req.ContentLength = int64(len(f))
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a cut-off upload: %d", rec.Code)
	}
	if got := a.loraNames(); len(got) != 1 {
		t.Fatalf("a cut-off upload left %v in %s", got, dir)
	}
}

func TestParseAndFillLoras(t *testing.T) {
	a, _ := loraAdapter(t, 2, loraWorkflow)
	f1, f2 := safetensors(1), safetensors(2)
	s1, s2 := sum(f1), sum(f2)
	put(a, s1, f1)
	put(a, s2, f2)
	ref := func(sha string, scale string) string {
		if scale == "" {
			return `{"sha256":"` + sha + `"}`
		}
		return `{"sha256":"` + sha + `","scale":` + scale + `}`
	}
	parse := func(items ...string) ([]loraRef, error) {
		return a.parseLoras(json.RawMessage("[" + strings.Join(items, ",") + "]"))
	}

	refs, err := parse(ref(s1, ""), ref(s2, "1.5"))
	if err != nil || len(refs) != 2 || refs[0].scale != DefaultLoraScale || refs[1].scale != 1.5 {
		t.Fatalf("parse: %v %v", refs, err)
	}
	for _, c := range []struct {
		name  string
		items []string
		want  string
	}{
		{"too many", []string{ref(s1, ""), ref(s2, ""), ref(s1, "")}, "at most 2"},
		{"twice", []string{ref(s1, ""), ref(s1, "1")}, "listed twice"},
		{"negative scale", []string{ref(s1, "-1")}, "from 0 to 2"},
		{"huge scale", []string{ref(s1, "3")}, "from 0 to 2"},
		{"not held", []string{ref(strings.Repeat("c", 64), "")}, "not held"},
		{"unknown key", []string{`{"sha256":"` + s1 + `","path":"../x"}`}, "unknown field"},
		{"no sha", []string{`{"scale":1}`}, "required"},
		{"bad sha", []string{`{"sha256":"../../etc"}`}, "64 lowercase hex"},
	} {
		if _, err := parse(c.items...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if refs, err := a.parseLoras(nil); refs != nil || err != nil {
		t.Errorf("no loras field: %v %v", refs, err)
	}

	// One LoRA: slot 1 takes it, slot 2 is the no-op file at scale 0.
	vals := map[string]any{"prompt": "x"}
	a.fillLoras(vals, refs[:1])
	wf, err := Fill(json.RawMessage(loraWorkflow), vals)
	if err != nil {
		t.Fatal(err)
	}
	in := wf.(map[string]any)["1"].(map[string]any)["inputs"].(map[string]any)
	if in["a"] != loraFile(s1) || in["as"] != DefaultLoraScale || in["b"] != nullLora || in["bs"] != 0.0 {
		t.Fatalf("filled inputs: %v", in)
	}
}

func prefixed(names ...string) []byte {
	hdr := `{"__metadata__":{"format":"pt"}`
	for i, n := range names {
		hdr += `,"` + n + `":{"dtype":"F32","shape":[1],"data_offsets":[` + string(rune('0'+i*4)) + `,` + string(rune('0'+i*4+4)) + `]}`
	}
	hdr += "}"
	b := binary.LittleEndian.AppendUint64(nil, uint64(len(hdr)))
	b = append(b, hdr...)
	return append(b, make([]byte, 4*len(names))...)
}

func TestLoraStripPrefix(t *testing.T) {
	a, dir := loraAdapter(t, 2, loraWorkflow)
	a.cfg.LoraStripPrefix = "transformer."
	f := prefixed("transformer.blocks.0.to_k.lora_A.weight", "transformer.blocks.0.to_k.lora_B.weight")
	if rec := put(a, sum(f), f); rec.Code != http.StatusCreated {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(filepath.Join(dir, loraFile(sum(f))))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(f) || !bytes.Equal(got[len(got)-8:], f[len(f)-8:]) {
		t.Fatalf("size or data changed: %d vs %d", len(got), len(f))
	}
	if bytes.Contains(got, []byte("transformer.")) || !bytes.Contains(got, []byte(`"blocks.0.to_k.lora_A.weight"`)) {
		t.Fatalf("keys not renamed: %s", got)
	}
	if _, err := readSafetensorsHeader(bytes.NewReader(got), int64(len(got))); err != nil {
		t.Fatalf("stored file is not valid safetensors: %v", err)
	}
	// the listing still reports the sha the network knows
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/loras", nil))
	if !strings.Contains(rec.Body.String(), sum(f)) {
		t.Fatalf("list: %s", rec.Body)
	}
}

func TestLoraStripPrefixLeavesOthersAlone(t *testing.T) {
	for name, f := range map[string][]byte{
		"mixed":    prefixed("transformer.a.weight", "b.weight"),
		"no match": prefixed("a.weight", "b.weight"),
		"clash":    prefixed("transformer.a.weight", "a.weight"),
	} {
		a, dir := loraAdapter(t, 2, loraWorkflow)
		a.cfg.LoraStripPrefix = "transformer."
		if rec := put(a, sum(f), f); rec.Code != http.StatusCreated {
			t.Fatalf("%s put: %d %s", name, rec.Code, rec.Body)
		}
		got, _ := os.ReadFile(filepath.Join(dir, loraFile(sum(f))))
		if !bytes.Equal(got, f) {
			t.Errorf("%s: file was changed", name)
		}
	}
	// off by default
	a, dir := loraAdapter(t, 2, loraWorkflow)
	f := prefixed("transformer.a.weight")
	put(a, sum(f), f)
	if got, _ := os.ReadFile(filepath.Join(dir, loraFile(sum(f)))); !bytes.Equal(got, f) {
		t.Error("renamed with the flag off")
	}
}
