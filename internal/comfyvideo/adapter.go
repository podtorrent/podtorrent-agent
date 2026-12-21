// Package comfyvideo serves the video job API in spec/protocol-v0.md
// ("Video") in front of a ComfyUI server, so a video model that runs as a
// ComfyUI workflow can join the network without changes to ComfyUI.
//
// The operator exports the model's workflow in ComfyUI's API format and
// marks the inputs with placeholders (see Fill); several workflows can be
// offered as quality modes. Each POST /v1/videos queues the filled workflow
// with POST /prompt; status comes from /history and /queue, and the clip from
// /view, and how far a running job is from ComfyUI's websocket (Watch).
// Prompts and clips are never logged or stored here.
package comfyvideo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

type Config struct {
	ComfyURL string // e.g. http://127.0.0.1:8188
	// Workflows by quality mode, each in ComfyUI's API format with
	// placeholders. Requests pick one with "quality"; DefaultMode otherwise.
	Workflows   map[string]json.RawMessage
	DefaultMode string
	Model       string   // model id served at /v1/models
	Sizes       []string // allowed "WxH"; the first is the default
	MinSecs     float64
	MaxSecs     float64
	DefSecs     float64 // when the request has no seconds
	FPS         int
	// FrameMultiple > 0 makes frames = n*FrameMultiple + FrameOffset, the
	// nearest such count to seconds*FPS (models that need 8n+1 frames use
	// 8 and 1; MiniMax-H3 uses 17 and 5).
	FrameMultiple int
	FrameOffset   int
	Keep          time.Duration // forget ended jobs after this; their content then 404s
	MaxQueued     int           // unfinished jobs beyond the one rendering; more get 429
	StatePath     string        // optional: keep jobs here across restarts
	OutputDir     string        // optional: ComfyUI's output folder; clips there are deleted after Keep
	// Optional: ComfyUI's input folder. Reference images uploaded for a job are
	// deleted from it when the job ends. Without it ComfyUI keeps them.
	InputDir string
	// "video" (the default) serves /v1/videos; "image" serves
	// /v1/images/generations and /v1/images/edits.
	Modality string
	// Extra request fields the model accepts, beyond the standard ones. They
	// fill {{name}} placeholders in the workflow. Same shape as the manifest's
	// models[].params.
	Params        []protocol.Param
	MaxImages     int           // images per request for the image modality; default 4
	MaxInputBytes int           // largest reference image or mask; default 20 MB
	ImageTimeout  time.Duration // longest an image request waits for ComfyUI; default 10 minutes
	HTTPClient    *http.Client
	Log           *slog.Logger
	// LoRAs uploaded by clients (spec: "LoRAs"). LoraSlots is how many one
	// request may use (0 turns the feature off); the workflow needs a loader
	// for each, filled by {{lora1}}, {{lora1_scale}}, ... LoraDir is ComfyUI's
	// models/loras folder, where uploads are kept as pt-<sha256>.safetensors.
	// MaxLoraBytes is the largest upload accepted; default 2 GiB.
	LoraDir      string
	LoraSlots    int
	MaxLoraBytes int64
	// LoraStripPrefix, if set, is removed from every tensor name of an uploaded
	// LoRA whose names all start with it (see stripKeyPrefix). Empty: stored as sent.
	LoraStripPrefix string
	// LoraMatch, if set, is the model's lora.match from the manifest: an
	// upload, or a held file a request names, that does not fit is refused
	// with 400 (spec: "Does it fit?"). Nil: no check.
	LoraMatch *protocol.LoraMatch
}

// job is what the adapter keeps per job: never the prompt text.
type job struct {
	ID       string    `json:"id"`
	PromptID string    `json:"prompt_id"` // ComfyUI's id for the queued workflow
	Model    string    `json:"model"`
	Seconds  float64   `json:"seconds"`
	Size     string    `json:"size"`
	Mode     string    `json:"mode"`
	Created  time.Time `json:"created"`
	Status   string    `json:"status"` // "", queued, in_progress, completed, failed
	Finished time.Time `json:"finished,omitzero"`
	File     *output   `json:"file,omitempty"`
	Inputs   []string  `json:"inputs,omitempty"` // names of uploaded reference images in ComfyUI's input folder
	Loras    []string  `json:"loras,omitempty"`  // sha256 of the uploaded LoRAs the job uses
	Error    string    `json:"error,omitempty"`
}

func (j *job) ended() bool { return j.Status == "completed" || j.Status == "failed" }

type output struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

type Adapter struct {
	cfg    Config
	mu     sync.Mutex
	jobs   map[string]*job
	active int // image requests being answered
	// imgLoras counts the image requests being answered per LoRA, so a delete
	// waits for them. Guarded by mu.
	imgLoras map[string]int
	clientID string       // ours on ComfyUI's websocket; prompts are queued with it
	prog     progressBook // live progress from Watch
}

// New checks the workflows, loads saved jobs, and returns an adapter.
func New(cfg Config) (*Adapter, error) {
	if len(cfg.Workflows) == 0 {
		return nil, errors.New("no workflow")
	}
	switch cfg.Modality {
	case "":
		cfg.Modality = "video"
	case "video", "image":
	default:
		return nil, fmt.Errorf("modality %q must be video or image", cfg.Modality)
	}
	std := videoFields
	if cfg.Modality == "image" {
		std = imageFields
	}
	if err := checkParams(cfg.Params, std); err != nil {
		return nil, err
	}
	for mode, wf := range cfg.Workflows {
		if err := checkWorkflow(wf); err != nil {
			return nil, fmt.Errorf("workflow %q: %w", mode, err)
		}
	}
	if err := checkLoraConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.MaxLoraBytes <= 0 {
		cfg.MaxLoraBytes = 2 << 30
	}
	if cfg.DefaultMode == "" && len(cfg.Workflows) == 1 {
		for mode := range cfg.Workflows {
			cfg.DefaultMode = mode
		}
	}
	if _, ok := cfg.Workflows[cfg.DefaultMode]; !ok {
		return nil, fmt.Errorf("default quality %q has no workflow", cfg.DefaultMode)
	}
	if len(cfg.Sizes) == 0 {
		return nil, errors.New("no sizes")
	}
	for _, s := range cfg.Sizes {
		if _, _, err := parseSize(s); err != nil {
			return nil, err
		}
	}
	if cfg.Modality == "video" && (cfg.FPS <= 0 || cfg.MinSecs <= 0 || cfg.MaxSecs < cfg.MinSecs || cfg.DefSecs < cfg.MinSecs || cfg.DefSecs > cfg.MaxSecs) {
		return nil, errors.New("need fps > 0 and 0 < min seconds <= default <= max")
	}
	if cfg.MaxImages <= 0 {
		cfg.MaxImages = 4
	}
	if cfg.MaxInputBytes <= 0 {
		cfg.MaxInputBytes = maxInputBytes
	}
	if cfg.ImageTimeout <= 0 {
		cfg.ImageTimeout = 10 * time.Minute
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Keep <= 0 {
		cfg.Keep = 24 * time.Hour
	}
	if cfg.MaxQueued <= 0 {
		cfg.MaxQueued = 4
	}
	cfg.ComfyURL = strings.TrimRight(cfg.ComfyURL, "/")
	cid := make([]byte, 6)
	_, _ = rand.Read(cid)
	a := &Adapter{cfg: cfg, jobs: map[string]*job{}, imgLoras: map[string]int{},
		clientID: "podtorrent-comfy-video-" + hex.EncodeToString(cid), prog: progressBook{tracks: map[string]*track{}}}
	if err := a.initLoras(); err != nil {
		return nil, err
	}
	if cfg.StatePath != "" {
		b, err := os.ReadFile(cfg.StatePath)
		if err == nil {
			var saved []*job
			if err := json.Unmarshal(b, &saved); err != nil {
				return nil, fmt.Errorf("state %s: %w", cfg.StatePath, err)
			}
			for _, j := range saved {
				a.jobs[j.ID] = j
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return a, nil
}

func checkWorkflow(wf json.RawMessage) error {
	if !bytes.Contains(wf, []byte("{{prompt}}")) {
		return errors.New(`no "{{prompt}}" placeholder`)
	}
	var w map[string]any
	if err := json.Unmarshal(wf, &w); err != nil {
		return err
	}
	if _, ok := w["nodes"]; ok {
		return errors.New("in ComfyUI's UI format; export it with \"Export (API)\"")
	}
	return nil
}

// withImage is the suffix of a quality mode's variant used when the request
// carries a reference image: "best" with an image runs "best-image" if there
// is one. Variants are not modes of their own.
const withImage = "-image"

// Modes lists the quality modes, the default first.
func (a *Adapter) Modes() []string {
	modes := []string{a.cfg.DefaultMode}
	for m := range a.cfg.Workflows {
		if m != a.cfg.DefaultMode && !strings.HasSuffix(m, withImage) {
			modes = append(modes, m)
		}
	}
	slices.Sort(modes[1:])
	return modes
}

func (a *Adapter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list",
			"data": []map[string]string{{"id": a.cfg.Model, "object": "model", "owned_by": "comfyui"}}})
	})
	a.loraRoutes(mux)
	if a.cfg.Modality == "image" {
		mux.HandleFunc("POST /v1/images/generations", a.images(false))
		mux.HandleFunc("POST /v1/images/edits", a.images(true))
		return mux
	}
	mux.HandleFunc("POST /v1/videos", a.submit)
	mux.HandleFunc("GET /v1/videos", a.list)
	mux.HandleFunc("GET /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		j := a.job(w, r)
		if j == nil {
			return
		}
		a.refresh(r.Context(), j)
		writeJSON(w, http.StatusOK, a.view(j))
	})
	mux.HandleFunc("GET /v1/videos/{id}/content", a.content)
	mux.HandleFunc("DELETE /v1/videos/{id}", a.remove)
	mux.HandleFunc("POST /v1/videos/{id}/remix", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, http.StatusNotImplemented, "this model does not support remix")
	})
	return mux
}

// Prune forgets jobs past Keep, deleting their clips when OutputDir is set.
// Call it every few minutes; requests also prune.
func (a *Adapter) Prune() {
	a.mu.Lock()
	if a.prune() {
		a.save()
	}
	held := make(map[string]bool, len(a.jobs))
	for _, j := range a.jobs {
		held[j.PromptID] = !j.ended()
	}
	a.mu.Unlock()
	a.prog.sweep(func(id string) bool { return held[id] })
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func parseSize(s string) (int, int, error) {
	ws, hs, ok := strings.Cut(s, "x")
	wi, err1 := strconv.Atoi(ws)
	hi, err2 := strconv.Atoi(hs)
	if !ok || err1 != nil || err2 != nil || wi <= 0 || hi <= 0 {
		return 0, 0, fmt.Errorf("size %q is not WIDTHxHEIGHT", s)
	}
	return wi, hi, nil
}

// Frames is the frame count for a clip of secs seconds.
func (a *Adapter) Frames(secs float64) int {
	n := secs * float64(a.cfg.FPS)
	if m := a.cfg.FrameMultiple; m > 0 {
		off := a.cfg.FrameOffset
		return max(1, int(math.Round((n-float64(off))/float64(m))))*m + off
	}
	return int(math.Round(n))
}

// Fill returns the workflow with placeholders replaced. A string value that
// is exactly "{{name}}" becomes the value itself (a number for width,
// height, seconds, fps, frames, seed and numeric params, a boolean for
// boolean ones); "{{name}}" inside a longer string is replaced in place.
func Fill(workflow json.RawMessage, vals map[string]any) (any, error) {
	var w any
	if err := json.Unmarshal(workflow, &w); err != nil {
		return nil, err
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				t[k] = walk(x)
			}
		case []any:
			for i, x := range t {
				t[i] = walk(x)
			}
		case string:
			if m := placeholderRe.FindStringSubmatch(t); m != nil && m[0] == t {
				if x, ok := vals[m[1]]; ok {
					return x
				}
			}
			return fillString(t, vals)
		}
		return v
	}
	return walk(w), nil
}

func (a *Adapter) job(w http.ResponseWriter, r *http.Request) *job {
	a.mu.Lock()
	if a.prune() {
		a.save()
	}
	j := a.jobs[r.PathValue("id")]
	a.mu.Unlock()
	if j == nil {
		apiError(w, http.StatusNotFound, "no such video")
	}
	return j
}

// prune forgets ended jobs past Keep (and unfinished ones past twice that),
// deleting their clips from OutputDir when set. Call with mu held; it
// reports whether anything changed.
func (a *Adapter) prune() bool {
	changed := false
	for id, j := range a.jobs {
		since, limit := j.Finished, a.cfg.Keep
		if !j.ended() || since.IsZero() {
			since, limit = j.Created, 2*a.cfg.Keep
		}
		if time.Since(since) <= limit {
			continue
		}
		a.deleteOutput(j.File)
		a.removeInputs(j.Inputs)
		delete(a.jobs, id)
		changed = true
	}
	return changed
}

// save writes the jobs to StatePath, if set. Call with mu held.
func (a *Adapter) save() {
	if a.cfg.StatePath == "" {
		return
	}
	list := make([]*job, 0, len(a.jobs))
	for _, j := range a.jobs {
		list = append(list, j)
	}
	b, _ := json.Marshal(list)
	tmp := a.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, a.cfg.StatePath)
		if err != nil {
			a.cfg.Log.Warn("save state", "err", err)
		}
	} else {
		a.cfg.Log.Warn("save state", "err", err)
	}
}

func (a *Adapter) view(j *job) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	status, progress := j.Status, 0
	switch status {
	case "", "queued":
		status = "queued"
	case "in_progress":
		progress = 50 // when the websocket cannot say
		if p, ok := a.prog.percent(j.PromptID); ok {
			progress = p
		}
	case "completed":
		progress = 100
	}
	v := map[string]any{"id": j.ID, "object": "video", "model": j.Model, "status": status, "progress": progress,
		"seconds": strconv.FormatFloat(j.Seconds, 'f', -1, 64), "size": j.Size, "quality": j.Mode, "created_at": j.Created.Unix()}
	if status == "completed" {
		v["completed_at"] = j.Finished.Unix()
	}
	if status == "failed" {
		v["error"] = map[string]string{"code": "generation_failed", "message": j.Error}
	}
	return v
}

var videoExt = map[string]string{".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
	".mkv": "video/x-matroska", ".gif": "image/gif"}

// refresh asks ComfyUI where the job is, unless it already ended.
func (a *Adapter) refresh(ctx context.Context, j *job) {
	a.mu.Lock()
	done, promptID, created := j.ended(), j.PromptID, j.Created
	a.mu.Unlock()
	if done {
		return
	}
	status, files, why, ok := a.where(ctx, promptID, created, videoExt)
	if !ok {
		return
	}
	var file *output
	if len(files) > 0 {
		file = &files[0]
	}
	a.mu.Lock()
	j.Status, j.File, j.Error = status, file, why
	inputs := j.Inputs
	if j.ended() {
		j.Finished = time.Now()
		j.Inputs = nil
		a.save()
	}
	a.mu.Unlock()
	if status == "completed" || status == "failed" {
		a.prog.forget(promptID)
		a.removeInputs(inputs)
		a.cfg.Log.Info("job ended", "id", j.ID, "status", status)
	}
}

// where asks ComfyUI about a queued prompt: its status (queued, in_progress,
// completed or failed), the output files with the extensions in ext, and why
// it failed. ok is false when ComfyUI cannot say right now.
func (a *Adapter) where(ctx context.Context, promptID string, created time.Time, ext map[string]string) (status string, files []output, why string, ok bool) {
	var hist map[string]struct {
		Outputs map[string]map[string]json.RawMessage `json:"outputs"`
		Status  struct {
			StatusStr string `json:"status_str"`
			Completed bool   `json:"completed"`
		} `json:"status"`
	}
	if _, err := a.comfy(ctx, http.MethodGet, "/history/"+url.PathEscape(promptID), nil, &hist); err != nil {
		return "", nil, "", false // ComfyUI busy or restarting; report the last known status
	}
	if h, found := hist[promptID]; found {
		if h.Status.StatusStr == "error" {
			return "failed", nil, "ComfyUI reported an error", true
		}
		if files = findFiles(h.Outputs, ext); len(files) > 0 {
			return "completed", files, "", true
		}
		if !h.Status.Completed {
			return "in_progress", nil, "", true
		}
		return "failed", nil, "the workflow saved no output file of the right kind", true
	}
	var q struct {
		Running []json.RawMessage `json:"queue_running"`
		Pending []json.RawMessage `json:"queue_pending"`
	}
	if _, err := a.comfy(ctx, http.MethodGet, "/queue", nil, &q); err != nil {
		return "", nil, "", false
	}
	switch {
	case inQueue(q.Running, promptID):
		return "in_progress", nil, "", true
	case inQueue(q.Pending, promptID):
		return "queued", nil, "", true
	case time.Since(created) > time.Minute:
		return "failed", nil, "ComfyUI no longer knows this job (restarted or queue cleared)", true
	}
	return "", nil, "", false
}

// findFiles returns the output files whose extension is in ext, in node order.
func findFiles(outputs map[string]map[string]json.RawMessage, ext map[string]string) []output {
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var found []output
	for _, k := range keys {
		lists := make([]string, 0, len(outputs[k]))
		for name := range outputs[k] {
			lists = append(lists, name)
		}
		slices.Sort(lists)
		for _, name := range lists {
			var files []output
			if json.Unmarshal(outputs[k][name], &files) != nil {
				continue
			}
			for _, f := range files {
				if ext[strings.ToLower(path.Ext(f.Filename))] != "" && f.Type == "output" {
					found = append(found, f)
				}
			}
		}
	}
	return found
}

// deleteOutput removes a finished file from ComfyUI's output folder, when
// OutputDir is set. Clips and images are the client's content: they do not
// outlive their job.
func (a *Adapter) deleteOutput(f *output) {
	if a.cfg.OutputDir == "" || f == nil || f.Type != "output" {
		return
	}
	root, _ := filepath.Abs(a.cfg.OutputDir)
	p, _ := filepath.Abs(filepath.Join(root, f.Subfolder, f.Filename))
	if rel, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(rel, "..") {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.cfg.Log.Warn("delete output", "err", err)
		}
	}
}

func inQueue(items []json.RawMessage, promptID string) bool {
	for _, it := range items {
		var fields []json.RawMessage
		var id string
		if json.Unmarshal(it, &fields) == nil && len(fields) > 1 && json.Unmarshal(fields[1], &id) == nil && id == promptID {
			return true
		}
	}
	return false
}

func (a *Adapter) content(w http.ResponseWriter, r *http.Request) {
	j := a.job(w, r)
	if j == nil {
		return
	}
	a.refresh(r.Context(), j)
	a.mu.Lock()
	status, file := j.Status, j.File
	a.mu.Unlock()
	if status != "completed" || file == nil {
		apiError(w, http.StatusConflict, "video not ready")
		return
	}
	q := url.Values{"filename": {file.Filename}, "subfolder": {file.Subfolder}, "type": {file.Type}}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, a.cfg.ComfyURL+"/view?"+q.Encode(), nil)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// No overall timeout: clips can be large.
	resp, err := (&http.Client{Transport: a.cfg.HTTPClient.Transport}).Do(req)
	if err != nil {
		apiError(w, http.StatusBadGateway, "ComfyUI unreachable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiError(w, http.StatusNotFound, "ComfyUI no longer has this video")
		return
	}
	w.Header().Set("Content-Type", videoExt[strings.ToLower(path.Ext(file.Filename))])
	if n := resp.Header.Get("Content-Length"); n != "" {
		w.Header().Set("Content-Length", n)
	}
	_, _ = io.Copy(w, resp.Body)
}

// comfy calls ComfyUI and decodes its JSON answer into out.
func (a *Adapter) comfy(ctx context.Context, method, p string, body []byte, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.cfg.ComfyURL+p, rd)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("%s %s: %s", method, p, resp.Status)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}
