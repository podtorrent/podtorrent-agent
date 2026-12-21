package comfyvideo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/podtorrent/podtorrent-agent/internal/comfyvideo"
)

// A two-pass video workflow: loader, text encoder, two samplers, decode, save.
const twoPassWorkflow = `{
  "1": {"class_type": "CheckpointLoaderSimple", "inputs": {}},
  "2": {"class_type": "CLIPTextEncode", "inputs": {"text": "{{prompt}}"}},
  "3": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}},
  "4": {"class_type": "KSampler", "inputs": {"seed": "{{seed}}"}},
  "5": {"class_type": "KSamplerAdvanced", "inputs": {}},
  "6": {"class_type": "VAEDecode", "inputs": {}},
  "7": {"class_type": "SaveVideo", "inputs": {}}
}`

// liveComfy is a ComfyUI whose one prompt runs until the test ends it, with
// a websocket the test writes events to (or none, when ws is false).
type liveComfy struct {
	mu       sync.Mutex
	state    string // running, completed or failed
	clientID string // from POST /prompt
	conns    chan *websocket.Conn
	wsClient chan string // clientId of each websocket
}

func newLiveComfy(t *testing.T, ws bool) (*liveComfy, *httptest.Server) {
	f := &liveComfy{state: "running", conns: make(chan *websocket.Conn, 4), wsClient: make(chan string, 4)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prompt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientID string `json:"client_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.clientID = body.ClientID
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"prompt_id": "p1"})
	})
	mux.HandleFunc("GET /history/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		state := f.state
		f.mu.Unlock()
		switch state {
		case "completed":
			_ = json.NewEncoder(w).Encode(map[string]any{"p1": map[string]any{
				"outputs": map[string]any{"7": map[string]any{"images": []map[string]string{{"filename": "p1.mp4", "subfolder": "", "type": "output"}}}},
				"status":  map[string]any{"status_str": "success", "completed": true}}})
		case "failed":
			_ = json.NewEncoder(w).Encode(map[string]any{"p1": map[string]any{
				"outputs": map[string]any{}, "status": map[string]any{"status_str": "error", "completed": false}}})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	mux.HandleFunc("GET /queue", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"queue_running":[[0,"p1",{},{},[]]],"queue_pending":[]}`))
	})
	if ws {
		mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			f.wsClient <- r.URL.Query().Get("clientId")
			f.conns <- c
			<-r.Context().Done()
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *liveComfy) set(state string) {
	f.mu.Lock()
	f.state = state
	f.mu.Unlock()
}

// startJob serves an adapter on comfyURL with Watch running and queues one video.
func startJob(t *testing.T, comfyURL, wf string) (*httptest.Server, string) {
	c := cfg(comfyvideo.Config{ComfyURL: comfyURL})
	c.Workflows = map[string]json.RawMessage{"best": json.RawMessage(wf)}
	a, err := comfyvideo.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Watch(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	code, v := post(t, srv.URL+"/v1/videos", `{"model":"example/video-1","prompt":"a lighthouse"}`)
	if code != 200 {
		t.Fatalf("submit: %d %v", code, v)
	}
	return srv, v["id"].(string)
}

func getJob(t *testing.T, srv *httptest.Server, id string) (string, int) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/v1/videos/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v struct {
		Status   string `json:"status"`
		Progress int    `json:"progress"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v.Status, v.Progress
}

func send(t *testing.T, c *websocket.Conn, typ string, data map[string]any) {
	t.Helper()
	data["prompt_id"] = "p1"
	b, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func TestLiveProgressRisesWithSteps(t *testing.T) {
	f, comfy := newLiveComfy(t, true)
	srv, id := startJob(t, comfy.URL, twoPassWorkflow)
	var c *websocket.Conn
	select {
	case c = <-f.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter never opened ComfyUI's websocket")
	}
	f.mu.Lock()
	queuedAs := f.clientID
	f.mu.Unlock()
	if ws := <-f.wsClient; ws == "" || ws != queuedAs {
		t.Fatalf("websocket clientId %q, prompt queued with client_id %q", ws, queuedAs)
	}

	last := -1
	// await polls the job until its progress reaches at least lo, checking
	// that it stays in progress, below 100, and never goes back.
	await := func(lo, hi int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, p := getJob(t, srv, id)
			if status != "in_progress" || p > 99 {
				t.Fatalf("status %s progress %d while rendering", status, p)
			}
			if p < last {
				t.Fatalf("progress went back from %d to %d", last, p)
			}
			last = p
			if p >= lo {
				if p > hi {
					t.Fatalf("progress %d, want at most %d", p, hi)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("progress stuck at %d, want at least %d", p, lo)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Binary previews are skipped.
	_ = c.Write(context.Background(), websocket.MessageBinary, make([]byte, 100<<10))
	send(t, c, "execution_start", map[string]any{})
	send(t, c, "execution_cached", map[string]any{"nodes": []string{"1", "3"}})
	send(t, c, "executing", map[string]any{"node": "2"})
	await(0, 10)
	send(t, c, "executing", map[string]any{"node": "4"})
	for step := 1; step <= 20; step++ {
		send(t, c, "progress", map[string]any{"value": step, "max": 20, "node": "4"})
		if step == 10 {
			await(20, 40)
		}
	}
	await(40, 55)
	// The second pass restarts at step 0 in another node: the bar keeps rising.
	send(t, c, "executing", map[string]any{"node": "5"})
	send(t, c, "progress", map[string]any{"value": 0, "max": 8, "node": "5"})
	for step := 1; step <= 8; step++ {
		send(t, c, "progress", map[string]any{"value": step, "max": 8, "node": "5"})
	}
	// A node that loops twice (value back to 1) does not move the bar back.
	send(t, c, "progress", map[string]any{"value": 1, "max": 8, "node": "5"})
	await(75, 85)
	send(t, c, "executing", map[string]any{"node": "6"})
	send(t, c, "executing", map[string]any{"node": "7"})
	await(85, 92)
	send(t, c, "executing", map[string]any{"node": nil})
	send(t, c, "execution_success", map[string]any{})
	await(99, 99)

	f.set("completed")
	if status, p := getJob(t, srv, id); status != "completed" || p != 100 {
		t.Fatalf("finished job: status %s progress %d", status, p)
	}
}

func TestProgressFallsBackTo50WithoutWebsocket(t *testing.T) {
	f, comfy := newLiveComfy(t, false)
	srv, id := startJob(t, comfy.URL, twoPassWorkflow)
	for range 3 {
		if status, p := getJob(t, srv, id); status != "in_progress" || p != 50 {
			t.Fatalf("status %s progress %d, want in_progress 50", status, p)
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.set("completed")
	if status, p := getJob(t, srv, id); status != "completed" || p != 100 {
		t.Fatalf("finished job: status %s progress %d", status, p)
	}
}

// Connected after the prompt started, the adapter cannot know which nodes
// already ran: it keeps reporting 50.
func TestProgressNeedsTheStart(t *testing.T) {
	f, comfy := newLiveComfy(t, true)
	srv, id := startJob(t, comfy.URL, twoPassWorkflow)
	c := <-f.conns
	send(t, c, "executing", map[string]any{"node": "4"})
	send(t, c, "progress", map[string]any{"value": 5, "max": 20, "node": "4"})
	time.Sleep(50 * time.Millisecond)
	if status, p := getJob(t, srv, id); status != "in_progress" || p != 50 {
		t.Fatalf("status %s progress %d, want in_progress 50", status, p)
	}
}

func TestFailedJobProgressUnchanged(t *testing.T) {
	f, comfy := newLiveComfy(t, true)
	srv, id := startJob(t, comfy.URL, twoPassWorkflow)
	c := <-f.conns
	send(t, c, "execution_start", map[string]any{})
	send(t, c, "executing", map[string]any{"node": "4"})
	send(t, c, "progress", map[string]any{"value": 15, "max": 20, "node": "4"})
	send(t, c, "execution_error", map[string]any{})
	f.set("failed")
	resp, err := http.Get(srv.URL + "/v1/videos/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&v)
	if v["status"] != "failed" || v["progress"] != float64(0) || v["error"] == nil {
		t.Fatalf("failed job: %s", fmt.Sprint(v))
	}
}
