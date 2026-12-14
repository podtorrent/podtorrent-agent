package comfyvideo_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/podtorrent/podtorrent-agent/internal/comfyvideo"
	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

// fakeComfy is just enough of ComfyUI: it accepts uploads and prompts and
// reports every prompt finished at once with one output file.
type fakeComfy struct {
	mu        sync.Mutex
	prompts   []map[string]any
	uploads   []string
	files     map[string][]byte
	ext       string // extension of the output file
	count     int    // output files per prompt
	interrupt int
}

func newFakeComfy(ext string, count int) (*fakeComfy, *httptest.Server) {
	f := &fakeComfy{files: map[string][]byte{}, ext: ext, count: count}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/image", func(w http.ResponseWriter, r *http.Request) {
		file, hdr, err := r.FormFile("image")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		b, _ := io.ReadAll(file)
		f.mu.Lock()
		f.uploads = append(f.uploads, hdr.Filename)
		f.files[hdr.Filename] = b
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"name": hdr.Filename, "subfolder": "", "type": "input"})
	})
	mux.HandleFunc("POST /prompt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Prompt map[string]any `json:"prompt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.prompts = append(f.prompts, body.Prompt)
		id := "p" + string(rune('0'+len(f.prompts)))
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"prompt_id": id})
	})
	mux.HandleFunc("GET /history/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var outs []map[string]string
		for i := 0; i < f.count; i++ {
			outs = append(outs, map[string]string{"filename": id + "_" + string(rune('a'+i)) + f.ext, "subfolder": "", "type": "output"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{id: map[string]any{
			"outputs": map[string]any{"9": map[string]any{"images": outs}},
			"status":  map[string]any{"status_str": "success", "completed": true},
		}})
	})
	mux.HandleFunc("GET /queue", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"queue_running":[],"queue_pending":[]}`))
	})
	mux.HandleFunc("POST /interrupt", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.interrupt++
		f.mu.Unlock()
	})
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tinyPNG())
	})
	return f, httptest.NewServer(mux)
}

func tinyPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func dataURL() string { return "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG()) }

const i2vWorkflow = `{
  "3": {"class_type": "TextEncode", "inputs": {"text": "{{prompt}}", "negative": "{{negative_prompt}}"}},
  "4": {"class_type": "LoadImage", "inputs": {"image": "{{image}}"}},
  "5": {"class_type": "Latent", "inputs": {"width": "{{width}}", "height": "{{height}}", "length": "{{frames}}", "cfg": "{{guidance}}"}},
  "7": {"class_type": "Sampler", "inputs": {"seed": "{{seed}}"}}
}`

const imageWorkflow = `{
  "3": {"class_type": "TextEncode", "inputs": {"text": "{{prompt}}"}},
  "5": {"class_type": "EmptyLatentImage", "inputs": {"width": "{{width}}", "height": "{{height}}", "batch_size": "{{n}}"}},
  "7": {"class_type": "Sampler", "inputs": {"seed": "{{seed}}"}}
}`

func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func errMsg(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["message"].(string)
	return s
}

func guidanceParams() []protocol.Param {
	lo, hi := 1.0, 20.0
	return []protocol.Param{
		{Name: "negative_prompt", Type: "string", Default: json.RawMessage(`""`)},
		{Name: "guidance", Type: "number", Min: &lo, Max: &hi, Default: json.RawMessage(`7`)},
	}
}

// A video request with a reference image, a seed and declared params reaches
// ComfyUI intact; fields nobody declared are refused by name.
func TestVideoReferenceSeedAndParams(t *testing.T) {
	fc, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	// Two workflows: text-only "best", and "best-image" which takes {{image}}.
	t2v := strings.Replace(strings.Replace(i2vWorkflow, `"4": {"class_type": "LoadImage", "inputs": {"image": "{{image}}"}},`, "", 1), `,
  "7"`, `,
  "7"`, 1)
	c := cfg(comfyvideo.Config{ComfyURL: comfy.URL, Params: guidanceParams()})
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(t2v), "best-image": json.RawMessage(i2vWorkflow)}
	c.DefaultMode = "best"
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	body := `{"model":"example/video-1","prompt":"a fox","seconds":"5","seed":42,"guidance":9.5,"negative_prompt":"blurry","input_reference":"` + dataURL() + `"}`
	status, job := post(t, srv.URL+"/v1/videos", body)
	if status != 200 || job["object"] != "video" {
		t.Fatalf("submit: %d %v", status, job)
	}
	fc.mu.Lock()
	wf := fc.prompts[0]
	uploads := append([]string(nil), fc.uploads...)
	fc.mu.Unlock()
	if len(uploads) != 1 || !strings.HasSuffix(uploads[0], ".png") {
		t.Fatalf("uploads: %v", uploads)
	}
	if !bytes.Equal(fc.files[uploads[0]], tinyPNG()) {
		t.Error("uploaded bytes differ from the reference image")
	}
	b, _ := json.Marshal(wf)
	for _, want := range []string{`"seed":42`, `"cfg":9.5`, `"negative":"blurry"`, `"image":"` + uploads[0] + `"`, `"text":"a fox"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("workflow lacks %s: %s", want, b)
		}
	}

	for body, wantMsg := range map[string]string{
		`{"prompt":"x","flavour":"mild"}`:                                   `unknown parameter "flavour"`,
		`{"prompt":"x","guidance":99}`:                                      "guidance must be in the range 1 to 20",
		`{"prompt":"x","seed":-1}`:                                          "seed must be",
		`{"prompt":"x","input_reference":"https://example.com/a"}`:          "input_reference must be a base64 data: URL",
		`{"prompt":"x","input_reference":"data:image/png;base64,aGVsbG8="}`: "input_reference must be a PNG, JPEG or WebP image",
	} {
		status, out := post(t, srv.URL+"/v1/videos", body)
		if status != 400 || !strings.Contains(errMsg(out), wantMsg) {
			t.Errorf("%s: %d %q, want 400 containing %q", body, status, errMsg(out), wantMsg)
		}
	}

	// Without an image the text-only workflow runs and nothing is uploaded.
	if status, _ := post(t, srv.URL+"/v1/videos", `{"prompt":"a fox"}`); status != 200 {
		t.Errorf("text-only: %d", status)
	}
	if len(fc.uploads) != 1 {
		t.Errorf("uploads after text-only request: %v", fc.uploads)
	}
}

// A model whose workflow takes no image says so instead of ignoring it.
func TestReferenceRefusedWhenUnsupported(t *testing.T) {
	_, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	a, _ := comfyvideo.New(cfg(comfyvideo.Config{ComfyURL: comfy.URL}))
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	status, out := post(t, srv.URL+"/v1/videos", `{"prompt":"x","input_reference":"`+dataURL()+`"}`)
	if status != 400 || !strings.Contains(errMsg(out), "takes no input_reference") {
		t.Errorf("%d %q", status, errMsg(out))
	}
}

func TestListAndDelete(t *testing.T) {
	fc, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	a, _ := comfyvideo.New(cfg(comfyvideo.Config{ComfyURL: comfy.URL}))
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	var ids []string
	for i := 0; i < 3; i++ {
		_, job := post(t, srv.URL+"/v1/videos", `{"prompt":"x"}`)
		ids = append(ids, job["id"].(string))
	}
	get := func(p string) (int, map[string]any) {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, list := get("/v1/videos?limit=2")
	if data, _ := list["data"].([]any); status != 200 || len(data) != 2 || list["has_more"] != true {
		t.Fatalf("list: %d %v", status, list)
	}
	if _, bad := get("/v1/videos?limit=500"); bad["error"] == nil {
		t.Error("limit 500 accepted")
	}
	_, rest := get("/v1/videos?limit=2&after=" + list["last_id"].(string))
	if data, _ := rest["data"].([]any); len(data) != 1 {
		t.Errorf("second page: %v", rest)
	}

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/videos/"+ids[0], nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var del map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&del)
	resp.Body.Close()
	if del["deleted"] != true || del["object"] != "video.deleted" {
		t.Errorf("delete: %v", del)
	}
	if status, _ := get("/v1/videos/" + ids[0]); status != 404 {
		t.Errorf("deleted job still answers: %d", status)
	}
	_ = fc

	resp, _ = http.Post(srv.URL+"/v1/videos/"+ids[1]+"/remix", "application/json", strings.NewReader(`{"prompt":"y"}`))
	resp.Body.Close()
	if resp.StatusCode != 501 {
		t.Errorf("remix: %d", resp.StatusCode)
	}
}

func imageAdapter(t *testing.T, comfyURL string) *httptest.Server {
	t.Helper()
	c := cfg(comfyvideo.Config{ComfyURL: comfyURL, Modality: "image"})
	c.Model = "example/image-1"
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(imageWorkflow)}
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(a.Handler())
}

func TestImageGeneration(t *testing.T) {
	fc, comfy := newFakeComfy(".png", 3)
	defer comfy.Close()
	srv := imageAdapter(t, comfy.URL)
	defer srv.Close()

	status, out := post(t, srv.URL+"/v1/images/generations", `{"model":"example/image-1","prompt":"a red square","n":2,"size":"640x640","seed":5}`)
	if status != 200 {
		t.Fatalf("generations: %d %v", status, out)
	}
	data, _ := out["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("n=2 gave %d images", len(data))
	}
	b64, _ := data[0].(map[string]any)["b64_json"].(string)
	if raw, err := base64.StdEncoding.DecodeString(b64); err != nil || !bytes.Equal(raw, tinyPNG()) {
		t.Errorf("image bytes: %v", err)
	}
	b, _ := json.Marshal(fc.prompts[0])
	for _, want := range []string{`"batch_size":2`, `"width":640`, `"seed":5`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("workflow lacks %s: %s", want, b)
		}
	}

	for body, wantMsg := range map[string]string{
		`{"prompt":"x","n":9}`:                       "n must be",
		`{"prompt":"x","response_format":"url"}`:     "b64_json",
		`{"prompt":"x","style":"vivid"}`:             `unknown parameter "style"`,
		`{"prompt":"x","image":"` + dataURL() + `"}`: "belong to /v1/images/edits",
	} {
		status, out := post(t, srv.URL+"/v1/images/generations", body)
		if status != 400 || !strings.Contains(errMsg(out), wantMsg) {
			t.Errorf("%s: %d %q, want 400 containing %q", body, status, errMsg(out), wantMsg)
		}
	}
	// Edits need an image, and this model's workflow takes none.
	status, out = post(t, srv.URL+"/v1/images/edits", `{"prompt":"x"}`)
	if status != 400 || !strings.Contains(errMsg(out), "image is required") {
		t.Errorf("edits without image: %d %q", status, errMsg(out))
	}
	status, out = post(t, srv.URL+"/v1/images/edits", `{"prompt":"x","image":"`+dataURL()+`"}`)
	if status != 400 || !strings.Contains(errMsg(out), "takes no image") {
		t.Errorf("edits on a text-only workflow: %d %q", status, errMsg(out))
	}
	// A video node's routes are not there.
	if status, _ := post(t, srv.URL+"/v1/videos", `{"prompt":"x"}`); status != 404 && status != 405 {
		t.Errorf("/v1/videos on an image node: %d", status)
	}
}

func TestImageEditWithMask(t *testing.T) {
	fc, comfy := newFakeComfy(".png", 1)
	defer comfy.Close()
	wf := `{"3": {"inputs": {"text": "{{prompt}}"}}, "4": {"inputs": {"image": "{{image}}"}}, "5": {"inputs": {"image": "{{image2}}"}},
	  "6": {"inputs": {"mask": "{{mask}}"}}, "7": {"inputs": {"seed": "{{seed}}"}}}`
	c := cfg(comfyvideo.Config{ComfyURL: comfy.URL, Modality: "image"})
	c.Model = "example/image-1"
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(wf)}
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	img := `{"image_url":"` + dataURL() + `"}`
	status, out := post(t, srv.URL+"/v1/images/edits", `{"prompt":"x","image":[`+img+`,"`+dataURL()+`"],"mask":"`+dataURL()+`"}`)
	if status != 200 {
		t.Fatalf("edit: %d %v", status, out)
	}
	if len(fc.uploads) != 3 {
		t.Errorf("uploads: %v", fc.uploads)
	}
	status, out = post(t, srv.URL+"/v1/images/edits", `{"prompt":"x","image":"`+dataURL()+`"}`)
	if status != 400 || !strings.Contains(errMsg(out), "image is required for quality") && !strings.Contains(errMsg(out), "mask is required") {
		t.Errorf("edit without the second image or mask: %d %q", status, errMsg(out))
	}
}

func TestParamChecks(t *testing.T) {
	lo := 1.0
	for name, params := range map[string][]protocol.Param{
		"standard field":  {{Name: "size", Type: "string", Default: json.RawMessage(`"x"`)}},
		"builtin":         {{Name: "frames", Type: "integer", Default: json.RawMessage(`1`)}},
		"no default":      {{Name: "style", Type: "string"}},
		"bad default":     {{Name: "steps", Type: "integer", Min: &lo, Default: json.RawMessage(`0`)}},
		"duplicate":       {{Name: "a", Type: "string", Default: json.RawMessage(`""`)}, {Name: "a", Type: "string", Default: json.RawMessage(`""`)}},
		"upper case name": {{Name: "Steps", Type: "integer", Default: json.RawMessage(`1`)}},
	} {
		if _, err := comfyvideo.New(cfg(comfyvideo.Config{Params: params})); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := comfyvideo.New(cfg(comfyvideo.Config{Params: []protocol.Param{{Name: "steps", Type: "integer", Required: true}}})); err != nil {
		t.Errorf("required param without default: %v", err)
	}
}

// Reference images are bounded and checked before anything reaches ComfyUI.
func TestReferenceLimits(t *testing.T) {
	fc, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	i2v := cfg(comfyvideo.Config{ComfyURL: comfy.URL, MaxInputBytes: 512})
	i2v.Workflows = map[string]json.RawMessage{"best": json.RawMessage(`{"3":{"inputs":{"text":"{{prompt}}"}},"4":{"inputs":{"image":"{{image}}"}}}`)}
	a, err := comfyvideo.New(i2v)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	big := "data:image/png;base64," + base64.StdEncoding.EncodeToString(append(tinyPNG(), make([]byte, 600)...))
	for name, ref := range map[string]string{
		"too large":      big,
		"bad base64":     "data:image/png;base64,@@@",
		"not base64":     "data:image/png,rawbytes",
		"file id":        `{"file_id":"file_1"}`,
		"number":         `5`,
		"gif":            "data:image/gif;base64," + base64.StdEncoding.EncodeToString([]byte("GIF89a\x01\x00\x01\x00")),
		"empty":          "data:image/png;base64,",
		"missing field":  `{}`,
		"required image": "",
	} {
		field := `,"input_reference":` + ref
		if !strings.HasPrefix(ref, "{") && ref != "5" && ref != "" {
			field = `,"input_reference":"` + ref + `"`
		}
		if ref == "" {
			field = ""
		}
		status, out := post(t, srv.URL+"/v1/videos", `{"prompt":"x"`+field+`}`)
		if status != 400 {
			t.Errorf("%s: status %d %v", name, status, out)
		}
	}
	if len(fc.uploads) != 0 || len(fc.prompts) != 0 {
		t.Errorf("a refused request reached ComfyUI: %d uploads, %d prompts", len(fc.uploads), len(fc.prompts))
	}
	// The object form is accepted.
	if status, out := post(t, srv.URL+"/v1/videos", `{"prompt":"x","input_reference":{"image_url":"`+dataURL()+`"}}`); status != 200 {
		t.Errorf("object form: %d %v", status, out)
	}
}

// Without {{n}} an image workflow runs n times, with seeds seed, seed+1, ...
func TestImageRunsNTimesWithoutBatchPlaceholder(t *testing.T) {
	fc, comfy := newFakeComfy(".png", 1)
	defer comfy.Close()
	c := cfg(comfyvideo.Config{ComfyURL: comfy.URL, Modality: "image"})
	c.Model = "example/image-1"
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(`{"3":{"inputs":{"text":"{{prompt}}","seed":"{{seed}}"}}}`)}
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	status, out := post(t, srv.URL+"/v1/images/generations", `{"prompt":"x","n":3,"seed":10}`)
	if data, _ := out["data"].([]any); status != 200 || len(data) != 3 {
		t.Fatalf("n=3: %d %v", status, out)
	}
	if len(fc.prompts) != 3 {
		t.Fatalf("ComfyUI ran %d times, want 3", len(fc.prompts))
	}
	var seeds []float64
	for _, p := range fc.prompts {
		seeds = append(seeds, p["3"].(map[string]any)["inputs"].(map[string]any)["seed"].(float64))
	}
	if seeds[0] != 10 || seeds[1] != 11 || seeds[2] != 12 {
		t.Errorf("seeds = %v", seeds)
	}
}

// A request for a quality that is only an -image variant, or unknown, is refused.
func TestQualityVariantsAreNotModes(t *testing.T) {
	_, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	c := cfg(comfyvideo.Config{ComfyURL: comfy.URL})
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(workflow), "best-image": json.RawMessage(i2vWorkflow)}
	c.DefaultMode = "best"
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Modes(); len(got) != 1 || got[0] != "best" {
		t.Errorf("modes = %v", got)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	if status, _ := post(t, srv.URL+"/v1/videos", `{"prompt":"x","quality":"best-image"}`); status != 400 {
		t.Errorf("quality best-image: %d", status)
	}
}

// Reference images are deleted from ComfyUI's input folder when the job ends,
// and when the job is deleted.
func TestReferenceImagesDeletedWithJob(t *testing.T) {
	fc, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	in := t.TempDir()
	c := cfg(comfyvideo.Config{ComfyURL: comfy.URL, InputDir: in})
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(`{"3":{"inputs":{"text":"{{prompt}}"}},"4":{"inputs":{"image":"{{image}}"}}}`)}
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	_, job := post(t, srv.URL+"/v1/videos", `{"prompt":"x","input_reference":"`+dataURL()+`"}`)
	fc.mu.Lock()
	name := fc.uploads[0]
	fc.mu.Unlock()
	// The fake ComfyUI does not write files, so put the upload where ComfyUI would.
	path := in + "/" + name
	if err := os.WriteFile(path, tinyPNG(), 0o600); err != nil {
		t.Fatal(err)
	}
	// Polling the job makes the adapter see it finished (the fake finishes at once).
	resp, err := http.Get(srv.URL + "/v1/videos/" + job["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("reference image still in the input folder after the job ended: %v", err)
	}
}

// The job object, which the agent's receipt is built from, names the size as
// WIDTHxHEIGHT: the requested one, or the first allowed when none is given. A
// size the model does not list is refused, never rounded. The seed given is the
// one the workflow runs with.
func TestJobSizeIsWidthByHeight(t *testing.T) {
	fc, comfy := newFakeComfy(".mp4", 1)
	defer comfy.Close()
	a, err := comfyvideo.New(cfg(comfyvideo.Config{ComfyURL: comfy.URL}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	for body, want := range map[string]string{
		`{"prompt":"a fox"}`:                           "832x480",
		`{"prompt":"a fox","size":"auto"}`:             "832x480",
		`{"prompt":"a fox","size":"640x640"}`:          "640x640",
		`{"prompt":"a fox","size":"640x640","seed":7}`: "640x640",
	} {
		status, job := post(t, srv.URL+"/v1/videos", body)
		if status != 200 || job["size"] != want {
			t.Errorf("%s: %d size %v, want %s", body, status, job["size"], want)
		}
	}
	if status, _ := post(t, srv.URL+"/v1/videos", `{"prompt":"a fox","size":"1280x720"}`); status != 400 {
		t.Errorf("unlisted size: %d, want 400", status)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if b, _ := json.Marshal(fc.prompts[3]); !strings.Contains(string(b), `"seed":7`) {
		t.Errorf("seed 7 not used: %s", b)
	}
}
