package comfyvideo

// LoRAs (spec/protocol-v0.md, "LoRAs"): the agent hands the adapter LoRA files
// with PUT /v1/loras/{sha256}; the adapter keeps them in ComfyUI's loras folder
// as pt-<sha256>.safetensors and fills the workflow's {{lora1}}, {{lora1_scale}},
// ... placeholders for the requests that name them.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

const (
	loraPrefix = "pt-"
	loraSuffix = ".safetensors"
	// nullLora is the file unused slots point at, with scale 0. It holds no
	// tensors, which ComfyUI's loader accepts and applies as no change.
	nullLora = "pt-null.safetensors"
	// maxSafetensorsHeader bounds the JSON header of a safetensors file.
	maxSafetensorsHeader = 10 << 20
	// DefaultLoraScale is the strength of a LoRA that names none.
	DefaultLoraScale = 0.8
	// maxLoraScale is the largest accepted scale (the network accepts 0 to 2).
	maxLoraScale = 2.0
)

// loraFile is the name of a held LoRA in ComfyUI's loras folder.
func loraFile(sha string) string { return loraPrefix + sha + loraSuffix }

// loraRef is one LoRA a request uses.
type loraRef struct {
	sha   string
	scale float64
}

// loraPlaceholders lists the placeholders a workflow needs for n slots.
func loraPlaceholders(n int) []string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("lora%d", i), fmt.Sprintf("lora%d_scale", i))
	}
	return out
}

// checkLoraConfig checks the LoRA settings against the workflows, so a
// mistake shows when the program starts, not on a client's first request.
func checkLoraConfig(cfg Config) error {
	if cfg.LoraSlots < 0 || cfg.LoraSlots > protocol.MaxLoraSlots {
		return fmt.Errorf("lora slots must be from 0 to %d", protocol.MaxLoraSlots)
	}
	if err := cfg.LoraMatch.Check(); err != nil {
		return err
	}
	if cfg.LoraSlots > 0 {
		if cfg.LoraDir == "" {
			return errors.New("lora slots need the lora dir (ComfyUI's models/loras folder)")
		}
		if st, err := os.Stat(cfg.LoraDir); err != nil || !st.IsDir() {
			return fmt.Errorf("lora dir %q is not a folder", cfg.LoraDir)
		}
	}
	// Names the adapter fills when LoRAs are on are not available as params.
	// With LoRAs off they are ordinary names an operator may declare.
	declared := map[string]bool{}
	for _, p := range cfg.Params {
		declared[p.Name] = true
	}
	if cfg.LoraSlots > 0 {
		for _, name := range append(loraPlaceholders(cfg.LoraSlots), "loras") {
			if declared[name] {
				return fmt.Errorf("param %q is reserved for LoRAs (-lora-slots is %d)", name, cfg.LoraSlots)
			}
		}
	}
	for mode, wf := range cfg.Workflows {
		ph := placeholders(wf)
		if cfg.LoraSlots == 0 {
			for _, name := range loraPlaceholders(protocol.MaxLoraSlots) {
				if ph[name] && !declared[name] {
					return fmt.Errorf("workflow %q uses {{%s}}; set -lora-slots and -lora-dir", mode, name)
				}
			}
			continue
		}
		for _, name := range loraPlaceholders(cfg.LoraSlots) {
			if !ph[name] {
				return fmt.Errorf("workflow %q has no {{%s}}: with %d lora slots it needs a loader for each", mode, name, cfg.LoraSlots)
			}
		}
		for _, name := range loraPlaceholders(protocol.MaxLoraSlots)[2*cfg.LoraSlots:] {
			if ph[name] && !declared[name] {
				return fmt.Errorf("workflow %q uses {{%s}}, beyond the %d lora slots", mode, name, cfg.LoraSlots)
			}
		}
	}
	return nil
}

// initLoras prepares the loras folder: the no-op file, and no leftovers of
// uploads that a crash cut short.
func (a *Adapter) initLoras() error {
	if a.cfg.LoraSlots == 0 {
		return nil
	}
	null := filepath.Join(a.cfg.LoraDir, nullLora)
	if _, err := os.Stat(null); err != nil {
		// 8-byte little-endian header length (2), then the header "{}".
		if err := writeFileAtomic(null, append(binary.LittleEndian.AppendUint64(nil, 2), '{', '}')); err != nil {
			return fmt.Errorf("lora dir: %w", err)
		}
	}
	entries, err := os.ReadDir(a.cfg.LoraDir) // not Glob: a folder name may hold * or [
	if err != nil {
		return fmt.Errorf("lora dir: %w", err)
	}
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, loraPrefix) && strings.Contains(n, ".part-") {
			_ = os.Remove(filepath.Join(a.cfg.LoraDir, n))
		}
	}
	return nil
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".part-init"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// std returns the standard request fields of a kind of request, plus loras
// when the adapter takes them.
func (a *Adapter) std(k kind) map[string]bool {
	base := videoFields
	if k != kindVideo {
		base = imageFields
	}
	if a.cfg.LoraSlots == 0 {
		return base
	}
	m := make(map[string]bool, len(base)+1)
	for f := range base {
		m[f] = true
	}
	m["loras"] = true
	return m
}

// parseLoras reads a request's loras field: up to LoraSlots entries of
// {"sha256", "scale"}, each held here. Unknown keys are refused.
func (a *Adapter) parseLoras(raw json.RawMessage) ([]loraRef, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, errors.New(`loras must be a list of {"sha256", "scale"}`)
	}
	if len(list) > a.cfg.LoraSlots {
		return nil, fmt.Errorf("loras: at most %d per request", a.cfg.LoraSlots)
	}
	var refs []loraRef
	for i, item := range list {
		ref := loraRef{scale: DefaultLoraScale}
		for k, v := range item {
			switch k {
			case "sha256":
				if json.Unmarshal(v, &ref.sha) != nil || !protocol.ValidSHA256(ref.sha) {
					return nil, fmt.Errorf("loras[%d].sha256 must be 64 lowercase hex digits", i)
				}
			case "scale":
				if string(v) == "null" {
					continue
				}
				if json.Unmarshal(v, &ref.scale) != nil || math.IsNaN(ref.scale) || ref.scale < 0 || ref.scale > maxLoraScale {
					return nil, fmt.Errorf("loras[%d].scale must be a number from 0 to %g", i, maxLoraScale)
				}
			default:
				return nil, fmt.Errorf("loras[%d]: unknown field %q", i, k)
			}
		}
		if ref.sha == "" {
			return nil, fmt.Errorf("loras[%d].sha256 is required", i)
		}
		if slices.ContainsFunc(refs, func(r loraRef) bool { return r.sha == ref.sha }) {
			return nil, fmt.Errorf("loras[%d]: %s is listed twice", i, ref.sha[:12])
		}
		if _, err := os.Stat(filepath.Join(a.cfg.LoraDir, loraFile(ref.sha))); err != nil {
			return nil, fmt.Errorf("lora %s is not held by this node", ref.sha[:12])
		}
		if err := a.checkFit(ref.sha); err != nil {
			return nil, fmt.Errorf("loras[%d]: lora %s does not fit this model: %v", i, ref.sha, err)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// checkFit reads the held file's safetensors header (names and shapes only)
// and applies the model's lora.match. A file that cannot be read passes: the
// engine refuses a bad file, and a mismatch must be certain.
func (a *Adapter) checkFit(sha string) error {
	if a.cfg.LoraMatch.Empty() {
		return nil
	}
	f, err := os.Open(filepath.Join(a.cfg.LoraDir, loraFile(sha)))
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	hdr, err := readSafetensorsHeader(f, st.Size())
	if err != nil {
		return nil
	}
	return a.cfg.LoraMatch.Fit(hdr)
}

// fillLoras sets the {{loraN}} and {{loraN_scale}} values: the request's LoRAs
// in order, then the no-op file at scale 0 for the slots left.
func (a *Adapter) fillLoras(vals map[string]any, refs []loraRef) {
	for i := 0; i < a.cfg.LoraSlots; i++ {
		file, scale := nullLora, 0.0
		if i < len(refs) {
			file, scale = loraFile(refs[i].sha), refs[i].scale
		}
		vals[fmt.Sprintf("lora%d", i+1)], vals[fmt.Sprintf("lora%d_scale", i+1)] = file, scale
	}
}

func shas(refs []loraRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.sha
	}
	return out
}

// loraBusy reports whether a queued or running job, or an image request being
// answered, uses sha. Call with mu held.
func (a *Adapter) loraBusy(sha string) bool {
	if a.imgLoras[sha] > 0 {
		return true
	}
	for _, j := range a.jobs {
		if !j.ended() && slices.Contains(j.Loras, sha) {
			return true
		}
	}
	return false
}

func (a *Adapter) holdImageLoras(refs []loraRef) (release func()) {
	a.mu.Lock()
	for _, r := range refs {
		a.imgLoras[r.sha]++
	}
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		for _, r := range refs {
			a.imgLoras[r.sha]--
		}
		a.mu.Unlock()
	}
}

// loraRoutes serves the agent's LoRA requests (spec: "Engine requests").
func (a *Adapter) loraRoutes(mux *http.ServeMux) {
	if a.cfg.LoraSlots == 0 {
		return
	}
	mux.HandleFunc("GET /v1/loras", a.listLoras)
	mux.HandleFunc("PUT /v1/loras/{sha256}", a.putLora)
	mux.HandleFunc("DELETE /v1/loras/{sha256}", a.deleteLora)
}

func (a *Adapter) listLoras(w http.ResponseWriter, r *http.Request) {
	data := []map[string]any{}
	for _, name := range a.loraNames() {
		sha := strings.TrimSuffix(strings.TrimPrefix(name, loraPrefix), loraSuffix)
		if !protocol.ValidSHA256(sha) {
			continue // pt-null and anything else the operator keeps there
		}
		if st, err := os.Stat(filepath.Join(a.cfg.LoraDir, name)); err == nil {
			data = append(data, map[string]any{"sha256": sha, "size": st.Size()})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// putLora stores a LoRA. It writes to a temporary file, checks the length, the
// safetensors header and the hash, and only then renames it into place, so a
// cut or wrong upload never leaves a file a request could use.
func (a *Adapter) putLora(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha256")
	if !protocol.ValidSHA256(sha) {
		apiError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex digits")
		return
	}
	final := filepath.Join(a.cfg.LoraDir, loraFile(sha))
	if _, err := os.Stat(final); err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sha256": sha})
		return
	}
	size := r.ContentLength
	switch {
	case size < 8+2:
		apiError(w, http.StatusBadRequest, "Content-Length is required and must be the file's size")
		return
	case size > a.cfg.MaxLoraBytes:
		apiError(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}
	body := http.MaxBytesReader(w, r.Body, size+1)
	hdr, err := readSafetensorsHeader(body, size)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.cfg.LoraMatch.Fit(hdr); err != nil {
		apiError(w, http.StatusBadRequest, fmt.Sprintf("lora %s does not fit this model: %v", sha, err))
		return
	}
	tmp, err := os.CreateTemp(a.cfg.LoraDir, loraPrefix+sha+".part-*")
	if err != nil {
		a.cfg.Log.Warn("lora dir not writable", "err", err)
		apiError(w, http.StatusInsufficientStorage, "cannot write the loras folder")
		return
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	// The hash covers the bytes as sent; the stored header may have its keys
	// renamed (same length), so the file keeps the name the network knows.
	h := sha256.New()
	h.Write(hdr)
	out := io.MultiWriter(tmp, h)
	n, err := tmp.Write(stripKeyPrefix(hdr, a.cfg.LoraStripPrefix))
	if err == nil {
		var m int64
		m, err = io.Copy(out, body)
		n += int(m)
	}
	if err == nil && int64(n) != size {
		err = errors.New("body is not as long as Content-Length")
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, "upload failed: "+err.Error())
		return
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		apiError(w, http.StatusBadRequest, "sha256 does not match the file")
		return
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		apiError(w, http.StatusInsufficientStorage, "cannot write the loras folder")
		return
	}
	a.cfg.Log.Info("lora stored", "sha256", sha[:12], "bytes", size)
	writeJSON(w, http.StatusCreated, map[string]any{"sha256": sha})
}

func (a *Adapter) deleteLora(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha256")
	if !protocol.ValidSHA256(sha) {
		apiError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex digits")
		return
	}
	a.mu.Lock()
	busy := a.loraBusy(sha)
	a.mu.Unlock()
	if busy {
		apiError(w, http.StatusConflict, "a job is using this LoRA")
		return
	}
	if err := os.Remove(filepath.Join(a.cfg.LoraDir, loraFile(sha))); err != nil && !errors.Is(err, os.ErrNotExist) {
		apiError(w, http.StatusInternalServerError, "cannot delete")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// readSafetensorsHeader reads the 8-byte length and the JSON header of a
// safetensors file of total bytes, checks that it is one, and returns the
// bytes read. Only safetensors is accepted: other formats can run code when
// loaded.
func readSafetensorsHeader(r io.Reader, total int64) ([]byte, error) {
	var lenBuf [8]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, errors.New("not a safetensors file")
	}
	n := binary.LittleEndian.Uint64(lenBuf[:])
	if n < 2 || n > maxSafetensorsHeader || int64(n) > total-8 {
		return nil, errors.New("not a safetensors file")
	}
	hdr := make([]byte, n)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, errors.New("not a safetensors file")
	}
	var tensors map[string]json.RawMessage
	if json.Unmarshal(hdr, &tensors) != nil {
		return nil, errors.New("not a safetensors file")
	}
	data := total - 8 - int64(n)
	for name, raw := range tensors {
		if name == "__metadata__" {
			continue
		}
		var t struct {
			DType   string  `json:"dtype"`
			Shape   []int64 `json:"shape"`
			Offsets []int64 `json:"data_offsets"`
		}
		if json.Unmarshal(raw, &t) != nil || t.DType == "" || len(t.Offsets) != 2 ||
			t.Offsets[0] < 0 || t.Offsets[0] > t.Offsets[1] || t.Offsets[1] > data {
			return nil, errors.New("not a safetensors file: a tensor does not fit the file")
		}
	}
	return append(lenBuf[:], hdr...), nil
}

// stripKeyPrefix returns hdr (the 8-byte length and JSON header of a
// safetensors file) with prefix removed from every tensor name, when all of
// them start with it. Some ComfyUI versions map LTX LoRA keys by bare layer
// name and skip a file whose keys start with the diffusers "transformer."
// prefix. The new header is padded with spaces to the old length, so offsets
// and the file size do not change. Anything unusual returns hdr as it is.
func stripKeyPrefix(hdr []byte, prefix string) []byte {
	if prefix == "" || len(hdr) < 10 {
		return hdr
	}
	var tensors map[string]json.RawMessage
	if json.Unmarshal(hdr[8:], &tensors) != nil {
		return hdr
	}
	renamed := make(map[string]json.RawMessage, len(tensors))
	for name, raw := range tensors {
		if name != "__metadata__" {
			rest, ok := strings.CutPrefix(name, prefix)
			if !ok || rest == "" {
				return hdr
			}
			name = rest
		}
		if _, dup := renamed[name]; dup {
			return hdr
		}
		renamed[name] = raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(renamed) != nil {
		return hdr
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	if len(body) > len(hdr)-8 {
		return hdr
	}
	out := make([]byte, len(hdr))
	copy(out, hdr[:8])
	copy(out[8:], body)
	for i := 8 + len(body); i < len(out); i++ {
		out[i] = ' '
	}
	return out
}

// loraNames lists the pt-*.safetensors files in the loras folder, sorted. It
// reads the folder rather than globbing, so a folder name with glob characters
// in it still works.
func (a *Adapter) loraNames() []string {
	entries, _ := os.ReadDir(a.cfg.LoraDir)
	var out []string
	for _, e := range entries {
		if n := e.Name(); !e.IsDir() && strings.HasPrefix(n, loraPrefix) && strings.HasSuffix(n, loraSuffix) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
