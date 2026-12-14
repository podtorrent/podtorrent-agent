package internal_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/podtorrent/podtorrent-agent/internal/agent"
	"github.com/podtorrent/podtorrent-agent/internal/mockengine"
	"github.com/podtorrent/podtorrent-agent/internal/mocknet"
	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

// loraEnv is a mock network, a node and a mock engine, plus a TLS file server
// that stands in for the network's storage. Downloads go to host
// "example.com", which the test client maps to the file server.
type loraEnv struct {
	t      *testing.T
	mn     *mocknet.Server
	netURL string
	engine *httptest.Server
	files  map[string][]byte // path -> body served by the file server
	cancel context.CancelFunc
	agent  *agent.Agent
}

const (
	loraImg   = "mock/image-lora"
	loraVideo = "mock/video-lora"
	loraPlain = "mock/image-plain"
)

func newLoraEnv(t *testing.T, cacheBytes int64, delay time.Duration) *loraEnv {
	t.Helper()
	return newLoraEnvMatch(t, cacheBytes, delay, nil)
}

// newLoraEnvMatch is newLoraEnv with lora.match declared on the LoRA models.
func newLoraEnvMatch(t *testing.T, cacheBytes int64, delay time.Duration, match *protocol.LoraMatch) *loraEnv {
	t.Helper()
	e := &loraEnv{t: t, files: map[string][]byte{}}
	files := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := e.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(files.Close)
	pool := x509.NewCertPool()
	pool.AddCert(files.Certificate())
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, files.Listener.Addr().String())
		},
	}}

	e.engine = httptest.NewServer(mockengine.Handler([]string{loraImg, loraVideo, loraPlain}, delay))
	t.Cleanup(e.engine.Close)
	e.mn = mocknet.New("node-token", "client-key")
	e.mn.LoraHosts = []string{"example.com"}
	net := httptest.NewServer(e.mn.Handler())
	t.Cleanup(net.Close)
	e.netURL = net.URL

	lora := &protocol.Lora{Base: "mock-base", Slots: 2, MaxBytes: 4000, CacheBytes: cacheBytes, Match: match}
	e.start(client, protocol.Manifest{Node: "lora-node", Models: []protocol.Model{
		{ID: loraImg, Slots: 2, Modality: "image", Lora: lora, Price: &protocol.Price{PerImage: 0.02}},
		{ID: loraVideo, Slots: 1, Modality: "video", Lora: lora, Price: &protocol.Price{PerVideoSecond: 0.05}},
		{ID: loraPlain, Slots: 1, Modality: "image", Price: &protocol.Price{PerImage: 0.02}},
	}})
	t.Cleanup(func() { e.cancel() })
	return e
}

func (e *loraEnv) start(client *http.Client, m protocol.Manifest) {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.agent = agent.New(agent.Config{
		NetworkURL: "ws" + strings.TrimPrefix(e.netURL, "http") + "/v0/node/connect",
		Token:      "node-token", EngineURL: e.engine.URL, JobPoll: 10 * time.Millisecond,
		LoraClient: client, Manifest: m,
	})
	go func() { _ = e.agent.Run(ctx) }()
}

// file registers a file on the file server and returns its sha256 and URL.
func (e *loraEnv) file(name string, size int, seed byte) (sha, url string) {
	b := make([]byte, size)
	for i := range b {
		b[i] = seed + byte(i%251)
	}
	e.files["/"+name] = b
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), "https://example.com/" + name
}

func (e *loraEnv) put(sha, url string, size int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return e.putExpiring(ctx, sha, url, size, time.Now().Add(time.Minute).Unix())
}

func (e *loraEnv) putExpiring(ctx context.Context, sha, url string, size int, expires int64) error {
	// The node connects asynchronously: wait for it.
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err = e.mn.PutLora(ctx, sha, int64(size), url, expires); err == nil || err.Error() != "no node connected" {
			return err
		}
	}
	return err
}

func (e *loraEnv) call(path, body string) (int, string) {
	req, _ := http.NewRequest("POST", e.netURL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer client-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// engineLoras reads what the engine holds.
func (e *loraEnv) engineLoras() []string {
	resp, err := http.Get(e.engine.URL + "/v1/loras")
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			SHA256 string `json:"sha256"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	var shas []string
	for _, d := range out.Data {
		shas = append(shas, d.SHA256)
	}
	slices.Sort(shas)
	return shas
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func loraBody(model string, shas ...string) string {
	var items []string
	for _, s := range shas {
		items = append(items, fmt.Sprintf(`{"sha256":%q,"scale":0.7}`, s))
	}
	return fmt.Sprintf(`{"model":%q,"prompt":"x","n":1,"loras":[%s]}`, model, strings.Join(items, ","))
}

func TestLoraPutAndUse(t *testing.T) {
	e := newLoraEnv(t, 10000, 5*time.Millisecond)
	sha, url := e.file("a.bin", 1000, 1)
	if err := e.put(sha, url, 1000); err != nil {
		t.Fatalf("lora_put: %v", err)
	}
	eventually(t, "status to list the LoRA", func() bool { return slices.Contains(e.mn.NodeLoras(), sha) })
	if got := e.engineLoras(); len(got) != 1 || got[0] != sha {
		t.Fatalf("engine holds %v", got)
	}
	// A second put for a held file answers at once, without a new download.
	delete(e.files, "/a.bin")
	if err := e.put(sha, url, 1000); err != nil {
		t.Fatalf("second lora_put: %v", err)
	}

	// A request that uses it works, and its receipt carries the count.
	var code int
	var out string
	eventually(t, "image request with a LoRA", func() bool {
		code, out = e.call("/v1/images/generations", loraBody(loraImg, sha))
		return code == 200
	})
	if !strings.Contains(out, "b64_json") {
		t.Fatalf("response: %s", out)
	}
	eventually(t, "matched receipt", func() bool {
		return strings.Contains(metricsOf(e.agent), `podtorrent_agent_network_receipts_total{result="matched"} 1`)
	})

	// Refused: a LoRA the node does not hold, too many, bad hash, a model that takes none.
	other := strings.Repeat("ab", 32)
	for _, c := range []struct{ name, model, body, want string }{
		{"not held", loraImg, loraBody(loraImg, other), "not held"},
		{"too many", loraImg, loraBody(loraImg, sha, other, other), "at most 2"},
		{"bad sha", loraImg, loraBody(loraImg, "XYZ"), "64 lowercase hex"},
		{"model without loras", loraPlain, loraBody(loraPlain, sha), "takes no loras"},
	} {
		code, out := e.call("/v1/images/generations", c.body)
		if code == 200 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s, want an error containing %q", c.name, code, out, c.want)
		}
	}
}

func TestLoraPutRefusals(t *testing.T) {
	e := newLoraEnv(t, 10000, 5*time.Millisecond)
	sha, url := e.file("ok.bin", 500, 3)
	badSha, _ := e.file("other.bin", 500, 9)
	e.files["/wrong.bin"] = e.files["/ok.bin"] // these bytes do not hash to badSha, the sha it is announced under

	ctx := context.Background()
	for _, c := range []struct {
		name    string
		sha     string
		url     string
		size    int
		expires int64
		want    string
	}{
		{"http scheme", sha, "http://example.com/ok.bin", 500, 0, "bad url"},
		{"bare address", sha, "https://127.0.0.1/ok.bin", 500, 0, "bad url"},
		{"localhost", sha, "https://localhost/ok.bin", 500, 0, "bad url"},
		{"credentials in url", sha, "https://user:pw@example.com/ok.bin", 500, 0, "bad url"},
		{"host not listed", sha, "https://evil.example.org/ok.bin", 500, 0, "host not allowed"},
		{"too large", sha, url, 5000, 0, "too large"},
		{"expired", sha, url, 500, time.Now().Add(-time.Minute).Unix(), "expired"},
		{"missing file", sha, "https://example.com/none.bin", 500, 0, "download failed"},
		{"size differs from the file", sha, url, 400, 0, "size mismatch"},
		{"hash differs", badSha, "https://example.com/wrong.bin", 500, 0, "engine refused the file"},
	} {
		err := e.putExpiring(ctx, c.sha, c.url, c.size, c.expires)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	if got := e.engineLoras(); len(got) != 0 {
		t.Fatalf("a refused LoRA reached the engine: %v", got)
	}
	if got := e.mn.NodeLoras(); len(got) != 0 {
		t.Fatalf("status lists %v", got)
	}
	// The node still works after every refusal.
	if err := e.put(sha, url, 500); err != nil {
		t.Fatalf("a good lora_put after refusals: %v", err)
	}
}

func TestLoraEvictsLeastRecentlyUsed(t *testing.T) {
	e := newLoraEnv(t, 2500, 5*time.Millisecond) // room for two 1000-byte files
	a, ua := e.file("a.bin", 1000, 1)
	b, ub := e.file("b.bin", 1000, 2)
	c, uc := e.file("c.bin", 1000, 3)
	for _, f := range []struct{ sha, url string }{{a, ua}, {b, ub}} {
		if err := e.put(f.sha, f.url, 1000); err != nil {
			t.Fatal(err)
		}
	}
	// Using a makes b the least recently used.
	eventually(t, "request using a", func() bool {
		code, _ := e.call("/v1/images/generations", loraBody(loraImg, a))
		return code == 200
	})
	if err := e.put(c, uc, 1000); err != nil {
		t.Fatalf("third put: %v", err)
	}
	eventually(t, "b to be evicted", func() bool {
		got := e.mn.NodeLoras()
		return slices.Contains(got, a) && slices.Contains(got, c) && !slices.Contains(got, b)
	})
	if got := e.engineLoras(); !slices.Equal(got, sortedCopy(a, c)) {
		t.Fatalf("engine holds %v, want a and c", got)
	}
}

func TestLoraDropWaitsForRequest(t *testing.T) {
	e := newLoraEnv(t, 10000, 100*time.Millisecond) // a video job takes about a second
	sha, url := e.file("v.bin", 1000, 5)
	if err := e.put(sha, url, 1000); err != nil {
		t.Fatal(err)
	}
	var code int
	var out string
	eventually(t, "video job with a LoRA", func() bool {
		code, out = e.call("/v1/videos", `{"model":"`+loraVideo+`","prompt":"x","seconds":"4","loras":[{"sha256":"`+sha+`"}]}`)
		return code == 200
	})
	if err := e.mn.DropLora(context.Background(), sha); err != nil {
		t.Fatal(err)
	}
	// Hidden from status at once (no new request may use it), but still on
	// the engine while the job runs.
	eventually(t, "status to hide the dropped LoRA", func() bool { return !slices.Contains(e.mn.NodeLoras(), sha) })
	if got := e.engineLoras(); len(got) != 1 {
		t.Fatalf("the engine lost the LoRA while a job was using it: %v (%s)", got, out)
	}
	if code, out = e.call("/v1/images/generations", loraBody(loraImg, sha)); code == 200 {
		t.Fatalf("a new request used a dropped LoRA: %s", out)
	}
	eventually(t, "the engine to delete it when the job ends", func() bool { return len(e.engineLoras()) == 0 })
}

func TestLoraSurvivesAgentRestart(t *testing.T) {
	e := newLoraEnv(t, 10000, 5*time.Millisecond)
	sha, url := e.file("r.bin", 800, 7)
	if err := e.put(sha, url, 800); err != nil {
		t.Fatal(err)
	}
	eventually(t, "status to list it", func() bool { return slices.Contains(e.mn.NodeLoras(), sha) })
	e.cancel()
	eventually(t, "node to disconnect", func() bool { return e.mn.NodeLoras() == nil })

	// A new agent reads what the engine holds and reports it, with no download.
	delete(e.files, "/r.bin")
	e.start(nil, protocol.Manifest{Node: "lora-node", Models: []protocol.Model{
		{ID: loraImg, Slots: 1, Modality: "image", Lora: &protocol.Lora{Base: "mock-base", Slots: 1, MaxBytes: 4000, CacheBytes: 10000}},
	}})
	eventually(t, "restarted node to list the LoRA", func() bool { return slices.Contains(e.mn.NodeLoras(), sha) })
}

func sortedCopy(s ...string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

func metricsOf(a *agent.Agent) string { return metrics(a) }

// A LoRA whose drop is waiting for a running job and that the network then puts
// again is simply kept: no download, and the job's hold on it is not lost.
func TestLoraPutAfterDropKeepsRunningJobsHold(t *testing.T) {
	e := newLoraEnv(t, 10000, 100*time.Millisecond)
	sha, url := e.file("k.bin", 1000, 11)
	if err := e.put(sha, url, 1000); err != nil {
		t.Fatal(err)
	}
	eventually(t, "video job with a LoRA", func() bool {
		code, _ := e.call("/v1/videos", `{"model":"`+loraVideo+`","prompt":"x","seconds":"4","loras":[{"sha256":"`+sha+`"}]}`)
		return code == 200
	})
	if err := e.mn.DropLora(context.Background(), sha); err != nil {
		t.Fatal(err)
	}
	eventually(t, "status to hide it", func() bool { return !slices.Contains(e.mn.NodeLoras(), sha) })
	delete(e.files, "/k.bin") // a download would now fail
	if err := e.put(sha, url, 1000); err != nil {
		t.Fatalf("put of a LoRA a job still holds: %v", err)
	}
	eventually(t, "status to list it again", func() bool { return slices.Contains(e.mn.NodeLoras(), sha) })
	time.Sleep(1500 * time.Millisecond) // the job ends
	if got := e.engineLoras(); len(got) != 1 {
		t.Fatalf("the engine lost a LoRA that was put again: %v", got)
	}
	if !slices.Contains(e.mn.NodeLoras(), sha) {
		t.Fatal("the LoRA left status after the job ended")
	}
}

func TestLoraPutOfHeldFileIgnoresSize(t *testing.T) {
	e := newLoraEnv(t, 10000, 5*time.Millisecond)
	sha, url := e.file("h.bin", 600, 4)
	if err := e.put(sha, url, 600); err != nil {
		t.Fatal(err)
	}
	// The spec says a held LoRA is answered at once, before any other check.
	if err := e.put(sha, url, 0); err != nil {
		t.Fatalf("put of a held file with no size: %v", err)
	}
	if err := e.put(sha, url, 999999); err != nil {
		t.Fatalf("put of a held file with a large size: %v", err)
	}
}

func TestLoraMalformedField(t *testing.T) {
	e := newLoraEnv(t, 10000, 5*time.Millisecond)
	sha, url := e.file("m.bin", 600, 4)
	if err := e.put(sha, url, 600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"model":"` + loraImg + `","prompt":"x","loras":"nope"}`,
		`{"model":"` + loraImg + `","prompt":"x","loras":[{"sha256":5}]}`,
		`{"model":"` + loraImg + `","prompt":"x","loras":{"sha256":"` + sha + `"}}`,
	} {
		var code int
		var out string
		eventually(t, "a refusal", func() bool {
			code, out = e.call("/v1/images/generations", body)
			return code != 503
		})
		if code == 200 || !strings.Contains(out, "loras") {
			t.Errorf("%s: %d %s", body, code, out)
		}
	}
}

// safetensorsFile builds a safetensors file whose tensors have the given names
// and shapes, with zeroed data.
func safetensorsFile(tensors map[string][]int64) []byte {
	hdr := map[string]any{}
	var off int64
	for name, shape := range tensors {
		n := int64(4)
		for _, d := range shape {
			n *= d
		}
		hdr[name] = map[string]any{"dtype": "F32", "shape": shape, "data_offsets": []int64{off, off + n}}
		off += n
	}
	h, _ := json.Marshal(hdr)
	b := binary.LittleEndian.AppendUint64(nil, uint64(len(h)))
	b = append(b, h...)
	return append(b, make([]byte, off)...)
}

func TestLoraPutRefusesAFileThatDoesNotFit(t *testing.T) {
	e := newLoraEnvMatch(t, 100000, 5*time.Millisecond, &protocol.LoraMatch{KeyContainsAny: []string{"transformer_blocks"}})
	add := func(name string, tensors map[string][]int64) (string, string, int) {
		b := safetensorsFile(tensors)
		e.files["/"+name] = b
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:]), "https://example.com/" + name, len(b)
	}
	badSha, badURL, badSize := add("other.safetensors", map[string][]int64{"double_blocks.0.attn.lora_A.weight": {4, 64}})
	err := e.put(badSha, badURL, badSize)
	if err == nil || !strings.Contains(err.Error(), "does not fit the model") {
		t.Fatalf("a file of another family: got %v", err)
	}
	if got := e.engineLoras(); len(got) != 0 {
		t.Fatalf("a refused LoRA reached the engine: %v", got)
	}
	goodSha, goodURL, goodSize := add("good.safetensors", map[string][]int64{"diffusion_model.transformer_blocks.0.attn1.to_q.lora_A.weight": {4, 64}})
	if err := e.put(goodSha, goodURL, goodSize); err != nil {
		t.Fatalf("a file that fits: %v", err)
	}
}
