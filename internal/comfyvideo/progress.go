package comfyvideo

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Live progress. ComfyUI tells the client that queued a prompt how it runs,
// on its websocket (/ws?clientId=…): "execution_start", "execution_cached"
// (nodes it skips), "executing" (the node it starts; null when done),
// "progress" (value of max steps in the current node, e.g. sampler steps) and
// "execution_success" / "execution_error" / "execution_interrupted". Watch
// follows these for the prompts this adapter queued, and the job view turns
// them into 0–99 % (100 is only "completed"). Without the websocket (an older
// ComfyUI, a proxy that does not pass it) an in-progress job reports 50, as
// before. Only node ids, class names and step counts are read: never prompts
// or outputs, and nothing here is logged or stored.

// Shares of the bar by kind of node: the samplers' steps take most of a
// render, decoding and saving the clip comes after them, and the rest
// (loaders, text encoders) runs first. Shares of kinds a workflow lacks go to
// the others.
const (
	shareSampler = 75
	sharePost    = 15
	shareOther   = 10
)

// nodeKind sorts a workflow node by its class_type.
func nodeKind(class string) int {
	c := strings.ToLower(class)
	switch {
	case strings.Contains(c, "sampler") && !strings.Contains(c, "select"):
		return 0 // KSampler, SamplerCustomAdvanced, model-specific video samplers
	case strings.Contains(c, "decode"), strings.Contains(c, "save"), strings.Contains(c, "combine"), strings.Contains(c, "createvideo"):
		return 1 // VAE decode, video combine / save
	}
	return 2
}

// nodeWeights gives each node of a workflow (API format) its part of the
// bar; they add up to 1. Nil if the workflow cannot be read.
func nodeWeights(wf json.RawMessage) map[string]float64 {
	var nodes map[string]struct {
		Class string `json:"class_type"`
	}
	if json.Unmarshal(wf, &nodes) != nil || len(nodes) == 0 {
		return nil
	}
	var count [3]int
	kinds := make(map[string]int, len(nodes))
	for id, n := range nodes {
		k := nodeKind(n.Class)
		kinds[id] = k
		count[k]++
	}
	share := [3]float64{shareSampler, sharePost, shareOther}
	total := 0.0
	for k := range share {
		if count[k] == 0 {
			share[k] = 0
		}
		total += share[k]
	}
	w := make(map[string]float64, len(nodes))
	for id, k := range kinds {
		w[id] = share[k] / total / float64(count[k])
	}
	return w
}

// track is what Watch has seen of one prompt.
type track struct {
	weights map[string]float64 // set when the job is registered
	started bool               // saw execution_start: the node list below is complete
	ended   bool
	done    map[string]bool    // nodes run or cached
	frac    map[string]float64 // step fraction of nodes still running
	cur     string             // node running now
	best    int                // highest percentage reported, so the bar never goes back
	seen    time.Time
}

type progressBook struct {
	mu     sync.Mutex
	tracks map[string]*track // by ComfyUI prompt id
	last   string            // prompt that last sent an event, for progress events without prompt_id
}

func (b *progressBook) get(promptID string) *track {
	t := b.tracks[promptID]
	if t == nil {
		t = &track{done: map[string]bool{}, frac: map[string]float64{}}
		b.tracks[promptID] = t
	}
	t.seen = time.Now()
	return t
}

// register attaches a queued job's node weights to its prompt.
func (b *progressBook) register(promptID string, weights map[string]float64) {
	if weights == nil {
		return
	}
	b.mu.Lock()
	b.get(promptID).weights = weights
	b.mu.Unlock()
}

func (b *progressBook) forget(promptID string) {
	b.mu.Lock()
	delete(b.tracks, promptID)
	b.mu.Unlock()
}

// percent is the job's progress for a prompt ComfyUI is running, 0–99, and
// false when the websocket has not followed it from its start.
func (b *progressBook) percent(promptID string) (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tracks[promptID]
	if t == nil || t.weights == nil || !t.started {
		return 0, false
	}
	sum := 0.0
	for id, w := range t.weights {
		if t.done[id] {
			sum += w
		} else {
			sum += w * t.frac[id]
		}
	}
	t.best = max(t.best, min(99, int(math.Floor(sum*99))))
	return t.best, true
}

// event applies one websocket message.
func (b *progressBook) event(msg []byte) {
	var m struct {
		Type string `json:"type"`
		Data struct {
			PromptID    string   `json:"prompt_id"`
			Node        *string  `json:"node"`
			DisplayNode string   `json:"display_node"`
			Nodes       []string `json:"nodes"`
			Value       float64  `json:"value"`
			Max         float64  `json:"max"`
		} `json:"data"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return
	}
	d := m.Data
	b.mu.Lock()
	defer b.mu.Unlock()
	id := d.PromptID
	if id == "" {
		if m.Type != "progress" || b.last == "" {
			return
		}
		id = b.last // ComfyUI before prompt ids in progress events
	}
	switch m.Type {
	case "execution_start":
		t := b.get(id)
		t.started = true
		b.last = id
	case "execution_cached":
		t := b.get(id)
		for _, n := range d.Nodes {
			t.done[n] = true
		}
	case "executing":
		t := b.get(id)
		b.last = id
		if t.cur != "" {
			t.done[t.cur] = true
		}
		t.cur = ""
		if d.Node != nil {
			t.cur = b.nodeID(t, *d.Node, d.DisplayNode)
		}
	case "progress":
		t := b.get(id)
		if d.Max <= 0 {
			return
		}
		n := t.cur
		if d.Node != nil {
			n = b.nodeID(t, *d.Node, d.DisplayNode)
		}
		// Several passes in one node restart value at 0: keep the highest.
		t.frac[n] = max(t.frac[n], min(1, d.Value/d.Max))
	case "execution_success", "execution_error", "execution_interrupted":
		t := b.get(id)
		t.ended = true
		if t.cur != "" {
			t.done[t.cur] = true
			t.cur = ""
		}
		if t.weights == nil {
			delete(b.tracks, id) // not a video job of ours (an image request)
		}
	}
}

// nodeID maps a running node to one of the workflow's: nodes that ComfyUI
// expands at run time carry the workflow node's id as display_node.
func (b *progressBook) nodeID(t *track, node, display string) string {
	if _, ok := t.weights[node]; !ok && display != "" {
		return display
	}
	return node
}

// sweep drops tracks of prompts no job holds, once quiet for a while.
func (b *progressBook) sweep(keep func(promptID string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, t := range b.tracks {
		if !keep(id) && time.Since(t.seen) > 10*time.Minute {
			delete(b.tracks, id)
		}
	}
}

// Watch follows ComfyUI's websocket until ctx ends, reconnecting with a
// backoff, so in-progress video jobs report how far they are. Run it in its
// own goroutine; without it jobs report 50 % while they render.
func (a *Adapter) Watch(ctx context.Context) {
	if a.cfg.Modality != "video" {
		return
	}
	u := a.cfg.ComfyURL + "/ws?clientId=" + a.clientID
	if rest, ok := strings.CutPrefix(u, "http"); ok {
		u = "ws" + rest // http→ws, https→wss
	}
	client := &http.Client{Transport: a.cfg.HTTPClient.Transport}
	wait, warned := time.Second, false
	for ctx.Err() == nil {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, _, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPClient: client})
		cancel()
		if err == nil {
			wait, warned = time.Second, false
			a.cfg.Log.Debug("following ComfyUI progress")
			err = a.follow(ctx, conn)
			_ = conn.CloseNow()
		}
		if ctx.Err() != nil {
			return
		}
		if !warned {
			a.cfg.Log.Info("no live progress from ComfyUI's websocket; in-progress jobs report 50%", "err", err)
			warned = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

// follow reads one websocket connection until it fails. Binary messages
// (previews) are discarded unread.
func (a *Adapter) follow(ctx context.Context, conn *websocket.Conn) error {
	conn.SetReadLimit(-1) // previews can be large; they are streamed to io.Discard
	for {
		typ, r, err := conn.Reader(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			if _, err := io.Copy(io.Discard, r); err != nil {
				return err
			}
			continue
		}
		msg, err := io.ReadAll(io.LimitReader(r, 1<<20))
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, r)
		a.prog.event(msg)
	}
}
