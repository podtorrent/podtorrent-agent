package comfyvideo

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// request is a video or image request, checked and ready to queue.
type request struct {
	mode  string
	size  string
	secs  float64
	n     int // images asked for
	seed  int64
	vals  map[string]any      // placeholder values, except uploaded images
	refs  map[string]refImage // placeholder name ("image", "image2", "mask") to image
	loras []loraRef
	wfRaw json.RawMessage
}

type kind int

const (
	kindVideo kind = iota
	kindGenerate
	kindEdit
)

func badRequest(format string, args ...any) (*request, int, error) {
	return nil, http.StatusBadRequest, fmt.Errorf(format, args...)
}

// parse checks a request body against what this node serves. It returns the
// HTTP status to answer with when the request is refused. Unknown fields are
// refused, not dropped: a client must be told its parameter did nothing.
func (a *Adapter) parse(r *http.Request, k kind) (*request, int, error) {
	var body map[string]json.RawMessage
	// A reference image is inline (base64), so allow for it; the agent's own
	// frame limit is 32 MB.
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&body); err != nil || body == nil {
		return badRequest("body must be JSON")
	}
	std := a.std(k)
	str := func(name string) (string, bool, error) {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			return "", false, nil
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", true, fmt.Errorf("%s must be a string", name)
		}
		return s, true, nil
	}

	if model, _, err := str("model"); err != nil {
		return badRequest("%v", err)
	} else if model != "" && model != a.cfg.Model {
		return badRequest("model %q is not served here", model)
	}
	prompt, _, err := str("prompt")
	if err != nil {
		return badRequest("%v", err)
	}
	if strings.TrimSpace(prompt) == "" {
		return badRequest("prompt is required")
	}
	vals, err := a.extras(body, std)
	if err != nil {
		return badRequest("%v", err)
	}
	q := &request{vals: vals, refs: map[string]refImage{}, n: 1}
	if q.loras, err = a.parseLoras(body["loras"]); err != nil {
		return badRequest("%v", err)
	}
	a.fillLoras(q.vals, q.loras)

	// Size: "auto" (OpenAI's) and no size both mean the first allowed one.
	size, _, err := str("size")
	if err != nil {
		return badRequest("%v", err)
	}
	if size == "" || size == "auto" {
		size = a.cfg.Sizes[0]
	}
	if !slices.Contains(a.cfg.Sizes, size) {
		return badRequest("size must be one of %s", strings.Join(a.cfg.Sizes, ", "))
	}
	q.size = size

	// Seed: the client's, or random.
	if raw, ok := body["seed"]; ok && string(raw) != "null" {
		var f float64
		if json.Unmarshal(raw, &f) != nil || f < 0 || f != math.Trunc(f) || f > 1<<53 {
			return badRequest("seed must be a whole number from 0 to 2^53")
		}
		q.seed = int64(f)
	} else {
		b, _ := rand.Int(rand.Reader, big.NewInt(1<<48))
		q.seed = b.Int64()
	}

	switch k {
	case kindVideo:
		q.secs = a.cfg.DefSecs
		if raw, ok := body["seconds"]; ok {
			if s := strings.Trim(string(raw), `"`); s != "" && s != "null" {
				v, err := strconv.ParseFloat(s, 64)
				if err != nil || v < a.cfg.MinSecs || v > a.cfg.MaxSecs {
					return badRequest("seconds must be from %g to %g", a.cfg.MinSecs, a.cfg.MaxSecs)
				}
				q.secs = v
			}
		}
		if raw, ok := body["input_reference"]; ok && string(raw) != "null" {
			img, err := decodeRef(raw, a.cfg.MaxInputBytes)
			if err != nil {
				return badRequest("input_reference %v", err)
			}
			q.refs["image"] = img
		}
	default:
		if raw, ok := body["n"]; ok && string(raw) != "null" {
			var f float64
			if json.Unmarshal(raw, &f) != nil || f != math.Trunc(f) || f < 1 || f > float64(a.cfg.MaxImages) {
				return badRequest("n must be a whole number from 1 to %d", a.cfg.MaxImages)
			}
			q.n = int(f)
		}
		if f, _, _ := str("response_format"); f != "" && f != "b64_json" {
			return badRequest("response_format must be b64_json; this node returns images inline")
		}
		if f, _, _ := str("output_format"); f != "" && f != "png" {
			return badRequest("output_format must be png")
		}
		_, hasImage := body["image"]
		_, hasMask := body["mask"]
		switch {
		case k == kindGenerate && (hasImage || hasMask):
			return badRequest("image and mask belong to /v1/images/edits")
		case k == kindEdit && !hasImage:
			return badRequest("image is required")
		}
		if hasImage {
			imgs, err := refList(body["image"], a.cfg.MaxInputBytes, 4)
			if err != nil {
				return badRequest("image %v", err)
			}
			for i, img := range imgs {
				q.refs[imageName(i)] = img
			}
		}
		if hasMask {
			m, err := decodeRef(body["mask"], a.cfg.MaxInputBytes)
			if err != nil {
				return badRequest("mask %v", err)
			}
			q.refs["mask"] = m
		}
	}

	// Quality mode, and the variant that takes reference images.
	mode, _, err := str("quality")
	if err != nil {
		return badRequest("%v", err)
	}
	if mode == "" || mode == "auto" {
		mode = a.cfg.DefaultMode
	}
	if strings.HasSuffix(mode, withImage) || a.cfg.Workflows[mode] == nil {
		return badRequest("quality must be one of %s", strings.Join(a.Modes(), ", "))
	}
	q.mode = mode
	wf := a.cfg.Workflows[mode]
	if v := a.cfg.Workflows[mode+withImage]; len(q.refs) > 0 && v != nil {
		wf = v
	}
	q.wfRaw = wf

	// The workflow decides which inputs it takes.
	ph := placeholders(wf)
	for name := range q.refs {
		if !ph[name] {
			return badRequest("this model takes no %s", inputField(k, name))
		}
	}
	for _, name := range []string{"image", "image2", "image3", "image4", "mask"} {
		if _, given := q.refs[name]; ph[name] && !given {
			return badRequest("%s is required for quality %q", inputField(k, name), mode)
		}
	}

	width, height, _ := parseSize(size)
	q.vals["prompt"], q.vals["width"], q.vals["height"] = prompt, width, height
	q.vals["seconds"], q.vals["fps"], q.vals["frames"] = q.secs, a.cfg.FPS, a.Frames(q.secs)
	q.vals["seed"] = q.seed
	q.vals["n"] = 1
	if ph["n"] {
		q.vals["n"] = q.n
	}
	return q, 0, nil
}

func imageName(i int) string {
	if i == 0 {
		return "image"
	}
	return "image" + strconv.Itoa(i+1)
}

// inputField names a placeholder as the client's field.
func inputField(k kind, name string) string {
	switch {
	case k == kindVideo:
		return "input_reference"
	case name == "mask":
		return "mask"
	}
	return "image"
}

// busy counts the unfinished jobs and image requests, which hold the GPU.
func (a *Adapter) busy() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := a.active
	for _, j := range a.jobs {
		if !j.ended() {
			n++
		}
	}
	return n
}

// queue uploads the request's reference images and queues its workflow with
// seed. It returns ComfyUI's prompt id and the uploaded names.
func (a *Adapter) queue(ctx context.Context, q *request, seed int64) (promptID string, inputs []string, err error) {
	vals := make(map[string]any, len(q.vals)+len(q.refs))
	for k, v := range q.vals {
		vals[k] = v
	}
	vals["seed"] = seed
	for name, img := range q.refs {
		file, err := a.upload(ctx, img)
		if err != nil {
			a.removeInputs(inputs)
			return "", nil, fmt.Errorf("upload: %w", err)
		}
		inputs = append(inputs, file)
		vals[name] = file
	}
	wf, err := Fill(q.wfRaw, vals)
	if err != nil {
		a.removeInputs(inputs)
		return "", nil, err
	}
	body, _ := json.Marshal(map[string]any{"prompt": wf, "client_id": a.clientID})
	var queued struct {
		PromptID string `json:"prompt_id"`
	}
	if status, err := a.comfy(ctx, http.MethodPost, "/prompt", body, &queued); err != nil || queued.PromptID == "" {
		a.cfg.Log.Warn("ComfyUI refused the workflow", "status", status, "err", err)
		a.removeInputs(inputs)
		return "", nil, errors.New("ComfyUI refused the job; check the workflow and that ComfyUI is running")
	}
	return queued.PromptID, inputs, nil
}

func (a *Adapter) submit(w http.ResponseWriter, r *http.Request) {
	q, status, err := a.parse(r, kindVideo)
	if err != nil {
		apiError(w, status, err.Error())
		return
	}
	if a.busy() > a.cfg.MaxQueued {
		apiError(w, http.StatusTooManyRequests, "queue full, try again later")
		return
	}
	promptID, inputs, err := a.queue(r.Context(), q, q.seed)
	if err != nil {
		apiError(w, http.StatusBadGateway, err.Error())
		return
	}
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	j := &job{ID: "video_" + hex.EncodeToString(b), PromptID: promptID, Model: a.cfg.Model, Seconds: q.secs, Size: q.size,
		Mode: q.mode, Created: time.Now(), Status: "queued", Inputs: inputs, Loras: shas(q.loras)}
	a.prog.register(promptID, nodeWeights(q.wfRaw))
	a.mu.Lock()
	a.prune()
	a.jobs[j.ID] = j
	a.save()
	a.mu.Unlock()
	a.cfg.Log.Info("job queued", "id", j.ID, "seconds", q.secs, "size", q.size, "quality", q.mode, "reference", len(inputs) > 0)
	writeJSON(w, http.StatusOK, a.view(j))
}

// list answers GET /v1/videos like OpenAI: newest first, with limit, after
// and order=asc|desc.
func (a *Adapter) list(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	limit := 20
	if s := qs.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			apiError(w, http.StatusBadRequest, "limit must be from 1 to 100")
			return
		}
		limit = n
	}
	order := qs.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		apiError(w, http.StatusBadRequest, "order must be asc or desc")
		return
	}
	a.mu.Lock()
	if a.prune() {
		a.save()
	}
	jobs := make([]*job, 0, len(a.jobs))
	for _, j := range a.jobs {
		jobs = append(jobs, j)
	}
	a.mu.Unlock()
	slices.SortFunc(jobs, func(x, y *job) int {
		if c := y.Created.Compare(x.Created); c != 0 {
			return c
		}
		return strings.Compare(y.ID, x.ID)
	})
	if order == "asc" {
		slices.Reverse(jobs)
	}
	if after := qs.Get("after"); after != "" {
		i := slices.IndexFunc(jobs, func(j *job) bool { return j.ID == after })
		if i < 0 {
			apiError(w, http.StatusBadRequest, "after is not a known video")
			return
		}
		jobs = jobs[i+1:]
	}
	more := len(jobs) > limit
	if more {
		jobs = jobs[:limit]
	}
	data := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		data = append(data, a.view(j))
	}
	out := map[string]any{"object": "list", "data": data, "has_more": more}
	if len(jobs) > 0 {
		out["first_id"], out["last_id"] = jobs[0].ID, jobs[len(jobs)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

// remove answers DELETE /v1/videos/{id}: it stops the job if it is still
// running and deletes its clip and reference images.
func (a *Adapter) remove(w http.ResponseWriter, r *http.Request) {
	j := a.job(w, r)
	if j == nil {
		return
	}
	a.mu.Lock()
	ended, promptID := j.ended(), j.PromptID
	a.mu.Unlock()
	if !ended {
		a.cancel(r.Context(), promptID)
	}
	a.mu.Lock()
	file, inputs := j.File, j.Inputs
	delete(a.jobs, j.ID)
	a.save()
	a.mu.Unlock()
	a.deleteOutput(file)
	a.removeInputs(inputs)
	writeJSON(w, http.StatusOK, map[string]any{"id": j.ID, "object": "video.deleted", "deleted": true})
}

// cancel stops a prompt in ComfyUI, whether it is running or waiting.
func (a *Adapter) cancel(ctx context.Context, promptID string) {
	var q struct {
		Running []json.RawMessage `json:"queue_running"`
		Pending []json.RawMessage `json:"queue_pending"`
	}
	if _, err := a.comfy(ctx, http.MethodGet, "/queue", nil, &q); err != nil {
		return
	}
	switch {
	case inQueue(q.Running, promptID):
		_, _ = a.comfy(ctx, http.MethodPost, "/interrupt", []byte("{}"), nil)
	case inQueue(q.Pending, promptID):
		body, _ := json.Marshal(map[string]any{"delete": []string{promptID}})
		_, _ = a.comfy(ctx, http.MethodPost, "/queue", body, nil)
	}
}

var imageExt = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp"}

// images answers /v1/images/generations and /v1/images/edits: the request
// waits for ComfyUI and returns the pictures inline as base64, like OpenAI's
// gpt-image models.
func (a *Adapter) images(edit bool) http.HandlerFunc {
	k := kindGenerate
	if edit {
		k = kindEdit
	}
	return func(w http.ResponseWriter, r *http.Request) {
		q, status, err := a.parse(r, k)
		if err != nil {
			apiError(w, status, err.Error())
			return
		}
		if a.busy() > a.cfg.MaxQueued {
			apiError(w, http.StatusTooManyRequests, "queue full, try again later")
			return
		}
		a.mu.Lock()
		a.active++
		a.mu.Unlock()
		releaseLoras := a.holdImageLoras(q.loras)
		defer func() {
			releaseLoras()
			a.mu.Lock()
			a.active--
			a.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(r.Context(), a.cfg.ImageTimeout)
		defer cancel()

		// A workflow with {{n}} makes all the images in one run; without it
		// the workflow runs n times with seeds seed, seed+1, ...
		runs := q.n
		if placeholders(q.wfRaw)["n"] {
			runs = 1
		}
		var data []map[string]string
		for i := 0; i < runs; i++ {
			imgs, st, err := a.renderImages(ctx, q, q.seed+int64(i))
			if err != nil {
				apiError(w, st, err.Error())
				return
			}
			for _, b := range imgs {
				data = append(data, map[string]string{"b64_json": base64.StdEncoding.EncodeToString(b)})
			}
		}
		if len(data) > q.n {
			data = data[:q.n]
		}
		writeJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": data, "size": q.size,
			"output_format": "png", "quality": q.mode})
	}
}

// renderImages queues one run, waits for it and returns the image bytes. The
// files are deleted from ComfyUI's folders afterwards when those are known.
func (a *Adapter) renderImages(ctx context.Context, q *request, seed int64) ([][]byte, int, error) {
	promptID, inputs, err := a.queue(ctx, q, seed)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	defer a.removeInputs(inputs)
	created := time.Now()
	t := time.NewTicker(700 * time.Millisecond)
	defer t.Stop()
	for {
		status, files, why, ok := a.where(ctx, promptID, created, imageExt)
		if ctx.Err() != nil {
			a.cancel(context.WithoutCancel(ctx), promptID)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, http.StatusGatewayTimeout, errors.New("the image took too long")
			}
			return nil, 499, errors.New("client closed the request")
		}
		if ok && status == "failed" {
			a.cfg.Log.Info("image run failed", "why", why)
			return nil, http.StatusBadGateway, errors.New("image generation failed: " + why)
		}
		if ok && status == "completed" {
			var out [][]byte
			for _, f := range files {
				b, err := a.fetch(ctx, f)
				a.deleteOutput(&f)
				if err != nil {
					return nil, http.StatusBadGateway, err
				}
				out = append(out, b)
			}
			return out, 0, nil
		}
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

// fetch reads an output file from ComfyUI.
func (a *Adapter) fetch(ctx context.Context, f output) ([]byte, error) {
	qs := url.Values{"filename": {f.Filename}, "subfolder": {f.Subfolder}, "type": {f.Type}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ComfyURL+"/view?"+qs.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Transport: a.cfg.HTTPClient.Transport}).Do(req)
	if err != nil {
		return nil, errors.New("ComfyUI unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || imageExt[strings.ToLower(path.Ext(f.Filename))] == "" {
		return nil, errors.New("ComfyUI no longer has this image")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, errors.New("ComfyUI cut the image short")
	}
	return b, nil
}
