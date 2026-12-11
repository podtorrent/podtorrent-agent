// Package agent connects an operator's OpenAI-compatible engine to the
// PodTorrent network over one outbound WebSocket (spec/protocol-v0.md).
package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

const Name = "podtorrent-agent/0.8.0"

type Config struct {
	NetworkURL string // ws(s)://host/v0/node/connect
	Token      string
	EngineURL  string // e.g. http://127.0.0.1:8000
	Manifest   protocol.Manifest
	Log        *slog.Logger
	HTTPClient *http.Client
	JobPoll    time.Duration // how often to check a video job on the engine; default 2 s
	MaxJobTime time.Duration // longest a video job may hold its slot before it is cancelled; default 5 min
	Engine     string        // "" for any OpenAI-compatible engine, or EngineExo
	EnginePoll time.Duration // exo: how often to read which models are loaded; default 5 s
	FirstEvent time.Duration // exo: longest wait for a stream's first event; default 60 s
	// LoraClient downloads LoRAs (spec: "LoRAs"). Default: a client that dials
	// only public addresses. Tests set their own.
	LoraClient *http.Client
}

type Agent struct {
	cfg      Config
	Metrics  *Metrics
	receipts *receipts
	loras    *loraStore

	mu         sync.Mutex
	inFlight   map[string]context.CancelFunc
	manifest   protocol.Manifest            // current; guarded by mu
	busy       map[string]int               // requests in flight per model; guarded by mu
	notify     map[chan struct{}]bool       // sessions to tell about manifest changes; guarded by mu
	send       func(protocol.Message) error // current session's sender, for video jobs; guarded by mu
	node       string                       // node id from the current welcome; guarded by mu
	gen        int                          // session count; guarded by mu
	ready      []string                     // exo: models loaded on the engine, sorted; guarded by mu
	readyKnown bool                         // exo: ready has been read once; guarded by mu
}

func New(cfg Config) *Agent {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	cfg.EngineURL = strings.TrimRight(cfg.EngineURL, "/")
	if cfg.MaxJobTime <= 0 {
		cfg.MaxJobTime = maxJobTime
	}
	if cfg.JobPoll <= 0 {
		cfg.JobPoll = 2 * time.Second
	}
	if cfg.EnginePoll <= 0 {
		cfg.EnginePoll = 5 * time.Second
	}
	if cfg.FirstEvent <= 0 {
		cfg.FirstEvent = time.Minute
	}
	return &Agent{cfg: cfg, Metrics: NewMetrics(), receipts: newReceipts(), loras: newLoraStore(), inFlight: map[string]context.CancelFunc{},
		manifest: cfg.Manifest, busy: map[string]int{}, notify: map[chan struct{}]bool{}}
}

// SetManifest replaces the manifest. Connected sessions send it to the
// network at once (a "manifest" message); requests in flight are unaffected.
func (a *Agent) SetManifest(m protocol.Manifest) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.manifest = m
	for ch := range a.notify {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (a *Agent) Manifest() protocol.Manifest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.manifest
}

// acquire takes a slot for model, or says why not.
func (a *Agent) acquire(model string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, mod := range a.manifest.Models {
		if mod.ID == model {
			if !a.engineReady(model) {
				return errors.New("model not loaded on the engine")
			}
			if a.busy[model] >= mod.Slots {
				return errors.New("no free slots")
			}
			a.busy[model]++
			return nil
		}
	}
	return errors.New("model not served by this node")
}

func (a *Agent) release(model string) {
	a.mu.Lock()
	a.busy[model]--
	a.mu.Unlock()
}

// free reports free slots per model and in total.
func (a *Agent) free() (int, map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	total, by := 0, map[string]int{}
	for _, mod := range a.manifest.Models {
		by[mod.ID] = max(0, mod.Slots-a.busy[mod.ID])
		if !a.engineReady(mod.ID) {
			by[mod.ID] = 0
		}
		total += by[mod.ID]
	}
	return total, by
}

// Run keeps the link up until ctx ends, reconnecting with backoff.
func (a *Agent) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		start := time.Now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		a.cfg.Log.Warn("link down, reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (a *Agent) session(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, a.cfg.NetworkURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + a.cfg.Token}},
	})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	return a.Serve(ctx, conn, a.cfg.NetworkURL)
}

// Serve runs the node side of the protocol on an open connection, whichever
// side opened it: the agent (outbound mode) or the network (inbound mode).
func (a *Agent) Serve(ctx context.Context, conn *websocket.Conn, peer string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(32 << 20)

	send := func(m protocol.Message) error { return wsjson.Write(ctx, conn, m) }

	manifest := a.Manifest()
	if err := send(protocol.Message{Type: "hello", Protocol: protocol.Int(protocol.Version), Agent: Name, Manifest: &manifest,
		ReceiptKey: a.receipts.publicKey()}); err != nil {
		return err
	}
	var welcome protocol.Message
	if err := wsjson.Read(ctx, conn, &welcome); err != nil {
		return fmt.Errorf("waiting for welcome: %w", err)
	}
	if welcome.Type != "welcome" {
		return fmt.Errorf("expected welcome, got %q: %s", welcome.Type, welcome.Message)
	}
	a.receipts.setNetworkKey(welcome.ReceiptKey)
	loraHosts := a.loraHosts(welcome.LoraHosts)
	a.cfg.Log.Info("connected", "node", welcome.Node, "network", peer)
	a.Metrics.connected(true)
	defer a.Metrics.connected(false)

	var statusMu sync.Mutex
	sendStatus := func() {
		statusMu.Lock()
		defer statusMu.Unlock()
		_ = send(a.statusMessage())
	}
	// Watch for manifest changes before the first status, and resend if one
	// landed since hello, so no change is lost in between.
	changed := make(chan struct{}, 1)
	a.mu.Lock()
	a.notify[changed] = true
	if !reflect.DeepEqual(a.manifest, manifest) {
		changed <- struct{}{}
	}
	a.send, a.node = func(m protocol.Message) error {
		if m.Type == "status" {
			statusMu.Lock()
			defer statusMu.Unlock()
		}
		return send(m)
	}, welcome.Node
	a.gen++
	gen := a.gen
	a.mu.Unlock()
	sendStatus()
	go func() { // a slow engine must not hold up the first requests
		a.syncLoras(ctx)
		sendStatus()
	}()
	defer func() {
		a.mu.Lock()
		delete(a.notify, changed)
		if a.gen == gen {
			a.send = nil
		}
		a.mu.Unlock()
	}()

	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sendStatus()
			case <-changed:
				m := a.Manifest()
				_ = send(protocol.Message{Type: "manifest", Manifest: &m})
				sendStatus()
				a.cfg.Log.Info("manifest sent", "models", len(m.Models))
			}
		}
	}()

	for {
		var m protocol.Message
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			return err
		}
		switch m.Type {
		case "request":
			if m.Method == http.MethodGet || m.Method == http.MethodDelete {
				// Video job status, content, list or delete: no slot.
				go a.forward(ctx, m, welcome.Node, "", send)
				continue
			}
			model := requestModel(m.Body)
			releaseLoras, loras, err := a.loraRequest(model, m)
			if err != nil {
				a.Metrics.request(model, "refused")
				_ = send(protocol.Message{Type: "response_error", ID: m.ID, Message: err.Error()})
				sendStatus() // the network counted a slot for it; tell it the truth
				continue
			}
			if err := a.acquire(model); err != nil {
				releaseLoras()
				a.Metrics.request(model, "refused")
				_ = send(protocol.Message{Type: "response_error", ID: m.ID, Message: err.Error()})
				continue
			}
			sendStatus()
			go func() {
				outcome, job := a.forward(ctx, m, welcome.Node, model, send)
				a.Metrics.request(model, outcome)
				if job != "" {
					// The video job keeps its slot, and its LoRAs, until the engine finishes it.
					go a.watchJob(m.ID, job, model, loras, releaseLoras)
					return
				}
				releaseLoras()
				a.release(model)
				sendStatus()
			}()
		case "lora_put":
			go a.loraPut(ctx, m, loraHosts, send)
		case "lora_drop":
			go a.loraDrop(m.SHA256)
		case "cancel":
			a.mu.Lock()
			if c := a.inFlight[m.ID]; c != nil {
				c()
			}
			a.mu.Unlock()
		case "receipt":
			result := a.receipts.check(m)
			a.Metrics.receipt(result)
			if result != "matched" {
				a.cfg.Log.Warn("network receipt", "id", m.ID, "result", result)
			}
		case "error":
			return fmt.Errorf("network: %s", m.Message)
		}
	}
}

// imageRequest reads how many images and which size an image request asked
// for: n defaults to 1, as in OpenAI's API.
func imageRequest(body []byte) (n int, size string) {
	var req struct {
		N    *int   `json:"n"`
		Size string `json:"size"`
	}
	_ = json.Unmarshal(body, &req)
	n = 1
	if req.N != nil && *req.N > 0 {
		n = *req.N
	}
	return n, req.Size
}

func requestModel(body []byte) string {
	var head struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &head)
	return head.Model
}

// CheckEngine asks the engine which models it serves (GET /v1/models) and
// returns the manifest models it does not list.
func CheckEngine(ctx context.Context, client *http.Client, engineURL string, m protocol.Manifest) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(engineURL, "/")+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/models: %s", resp.Status)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("GET /v1/models: %w", err)
	}
	have := map[string]bool{}
	for _, d := range list.Data {
		have[d.ID] = true
	}
	var missing []string
	for _, mod := range m.Models {
		if !have[mod.ID] {
			missing = append(missing, mod.ID)
		}
	}
	return missing, nil
}

// forward sends one request to the engine and streams the answer back.
// It returns the outcome for metrics: "ok", "engine_error" or "failed", and
// for an accepted video job (POST /v1/videos) the engine's job id. After a
// chat response ends it sends this node's signed receipt; video jobs get
// theirs from watchJob.
func (a *Agent) forward(ctx context.Context, m protocol.Message, node, model string, send func(protocol.Message) error) (outcome, job string) {
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.inFlight[m.ID] = cancel
	a.mu.Unlock()
	defer func() {
		cancel()
		a.mu.Lock()
		delete(a.inFlight, m.ID)
		a.mu.Unlock()
	}()

	outcome = "failed"
	fail := func(err error) {
		a.cfg.Log.Warn("request failed", "id", m.ID, "err", err)
		_ = send(protocol.Message{Type: "response_error", ID: m.ID, Message: err.Error()})
	}
	if !protocol.Allowed(m.Method, m.Path) {
		fail(fmt.Errorf("path not allowed: %s %s", m.Method, m.Path))
		return
	}
	exo := a.cfg.Engine == EngineExo
	if exo && m.Method == http.MethodPost && hasRemoteURL(m.Body) {
		fail(errors.New("this node takes no remote URLs in requests; send images inline as data: URLs"))
		return
	}
	var body io.Reader
	if m.Method == http.MethodPost {
		body = bytes.NewReader(m.Body)
	}
	req, err := http.NewRequestWithContext(ctx, m.Method, a.cfg.EngineURL+m.Path, body)
	if err != nil {
		fail(err)
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	urlPath, _, _ := strings.Cut(m.Path, "?")
	binary := strings.HasSuffix(urlPath, "/content")
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		fail(errors.New("engine unreachable"))
		return
	}
	defer resp.Body.Close()

	var first []byte
	if exo && resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		if first, err = firstEvent(resp.Body, a.cfg.FirstEvent, cancel); err != nil {
			fail(err)
			return
		}
	}
	if err := send(protocol.Message{Type: "response_start", ID: m.ID, Status: resp.StatusCode,
		Headers: map[string]string{"content-type": resp.Header.Get("Content-Type")}}); err != nil {
		return
	}
	buf := make([]byte, 16<<10)
	var tail usageTail
	if len(first) > 0 {
		tail.Write(first)
		if send(protocol.Message{Type: "response_chunk", ID: m.ID, Data: string(first)}) != nil {
			return
		}
	}
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			chunk := protocol.Message{Type: "response_chunk", ID: m.ID, Data: string(buf[:n])}
			if binary {
				chunk.Data, chunk.Encoding = base64.StdEncoding.EncodeToString(buf[:n]), "base64"
			} else {
				tail.Write(buf[:n])
			}
			if serr := send(chunk); serr != nil {
				return
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(err)
			return
		}
	}
	video := protocol.StartsVideoJob(m.Method, m.Path)
	if video && resp.StatusCode < 400 {
		job = parseJob(tail.b).ID
	}
	if send(protocol.Message{Type: "response_end", ID: m.ID}) == nil {
		switch {
		case m.Path == "/v1/chat/completions":
			p, c, cached := tail.counts()
			_ = send(a.receipts.sign(protocol.Receipt{ID: m.ID, Node: node, Model: model, Status: resp.StatusCode,
				PromptTokens: p, CompletionTokens: c, CachedTokens: cached, TS: time.Now().UnixMilli()}))
		case protocol.IsImage(m.Method, m.Path):
			// One receipt per image request, counting the images asked for
			// when the engine answered 200.
			rc := protocol.Receipt{ID: m.ID, Node: node, Model: model, Status: resp.StatusCode, TS: time.Now().UnixMilli()}
			if resp.StatusCode == http.StatusOK {
				n, size := imageRequest(m.Body)
				rc.Images, rc.Size = &n, size
				if l := loraCount(m.Body); l > 0 {
					rc.Loras = &l
				}
			}
			_ = send(a.receipts.sign(rc))
		}
	}
	if resp.StatusCode >= 400 {
		return "engine_error", ""
	}
	if video && job == "" {
		a.cfg.Log.Warn("video job without id", "id", m.ID)
	}
	return "ok", job
}

// watchJob checks a video job on the engine until it ends, then frees its
// slot and sends the receipt for request id on the current session.
func (a *Agent) watchJob(id, job, model string, loras int, releaseLoras func()) {
	defer func() {
		releaseLoras()
		a.release(model)
		a.sendCurrent(a.statusMessage())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.MaxJobTime)
	defer cancel()
	t := time.NewTicker(a.cfg.JobPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			// A hung engine job would hold the slot and make the node look busy
			// to everyone else: cancel it on the engine and report it failed.
			a.cfg.Log.Warn("video job timed out; cancelling", "id", id)
			a.cancelJob(job)
			a.mu.Lock()
			node := a.node
			a.mu.Unlock()
			a.sendCurrent(a.receipts.sign(protocol.Receipt{ID: id, Node: node, Model: model, Status: http.StatusInternalServerError,
				TS: time.Now().UnixMilli()}))
			return
		case <-t.C:
		}
		j, err := a.jobStatus(ctx, job)
		if err != nil || (j.Status != "completed" && j.Status != "failed") {
			continue
		}
		status := http.StatusOK
		if j.Status == "failed" {
			status = http.StatusInternalServerError
		}
		a.mu.Lock()
		node := a.node
		a.mu.Unlock()
		rc := protocol.Receipt{ID: id, Node: node, Model: model, Status: status,
			VideoSeconds: j.Seconds, Size: j.Size, TS: time.Now().UnixMilli()}
		if status == http.StatusOK && loras > 0 {
			rc.Loras = &loras
		}
		a.sendCurrent(a.receipts.sign(rc))
		return
	}
}

// cancelJob asks the engine to stop and forget a video job (best effort).
func (a *Agent) cancelJob(job string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, a.cfg.EngineURL+"/v1/videos/"+job, nil)
	if err != nil {
		return
	}
	if resp, err := a.cfg.HTTPClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// maxJobTime is the default for Config.MaxJobTime: a 5 s clip renders in about
// 2 to 3 minutes, so 5 minutes means the engine is hung.
const maxJobTime = 5 * time.Minute

func (a *Agent) jobStatus(ctx context.Context, job string) (videoJob, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.EngineURL+"/v1/videos/"+job, nil)
	if err != nil {
		return videoJob{}, err
	}
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return videoJob{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// The engine forgot the job (it was deleted, or expired): it will
		// never finish, so end it rather than hold the slot for hours.
		return videoJob{ID: job, Status: "failed"}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return videoJob{}, fmt.Errorf("job status: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return videoJob{}, err
	}
	return parseJob(b), nil
}

// videoJob is what the agent reads from an engine's video job object: no prompt.
type videoJob struct {
	ID      string
	Status  string
	Seconds *float64
	Size    string
}

func parseJob(b []byte) videoJob {
	var raw struct {
		ID      string          `json:"id"`
		Status  string          `json:"status"`
		Seconds json.RawMessage `json:"seconds"`
		Size    string          `json:"size"`
	}
	if json.Unmarshal(b, &raw) != nil || !protocol.Allowed(http.MethodGet, "/v1/videos/"+raw.ID) {
		return videoJob{}
	}
	j := videoJob{ID: raw.ID, Status: raw.Status, Size: raw.Size}
	// OpenAI sends seconds as a string ("8"); some engines send a number.
	if s, err := strconv.ParseFloat(strings.Trim(string(raw.Seconds), `"`), 64); err == nil {
		j.Seconds = &s
	}
	return j
}

func (a *Agent) statusMessage() protocol.Message {
	total, byModel := a.free()
	return protocol.Message{Type: "status", FreeSlots: protocol.Int(total), FreeByModel: byModel, Loras: a.loras.list()}
}

// sendCurrent sends m on the current session, if there is one.
func (a *Agent) sendCurrent(m protocol.Message) {
	a.mu.Lock()
	send := a.send
	a.mu.Unlock()
	if send != nil {
		_ = send(m)
	}
}
