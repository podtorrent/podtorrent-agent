package agent

// LoRAs (spec/protocol-v0.md, "LoRAs"): the network sends lora_put with a
// signed URL, the agent streams the file to the engine and keeps track of what
// the engine holds, and requests that name a LoRA hold it while they run.
//
// The download is the agent's one URL fetch, and it is narrow: https only, the
// network's own host or a host the network lists in welcome, no address that
// is loopback, private or link-local, size-capped, hash-checked, and the URL
// itself (which is a credential) is never logged or sent back.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

// maxStatusLoras is the most LoRAs the node lists in status (spec).
const maxStatusLoras = 256

// loraIdle is how long a download may deliver no bytes before it is abandoned.
const loraIdle = 60 * time.Second

// loraMaxTime is the longest a single download may take.
const loraMaxTime = 30 * time.Minute

type loraEntry struct {
	size   int64
	used   time.Time
	added  time.Time // when the agent learned of it; a sync that started earlier must not forget it
	refs   int       // requests running with it
	drop   bool      // lora_drop or eviction pending: hidden from status, deleted when refs reaches 0
	pinned bool      // an operator's library file: never evicted, dropped or counted against the cache
}

type loraFetch struct {
	done     chan struct{}
	err      error
	canceled bool // the download ended because its session did, not because it failed
}

// loraStore is what this node knows the engine holds.
type loraStore struct {
	mu       sync.Mutex
	held     map[string]*loraEntry
	fetching map[string]*loraFetch
	locks    map[string]*sync.Mutex // per sha256: a put, a delete and a drop of one file take turns
	reserved int64                  // bytes of downloads in progress
	synced   bool                   // held was read from the engine at least once
}

func newLoraStore() *loraStore {
	return &loraStore{held: map[string]*loraEntry{}, fetching: map[string]*loraFetch{}, locks: map[string]*sync.Mutex{}}
}

// lock serialises work on one file (the engine's store has no transactions): a
// download, a delete and an eviction of the same sha256 take turns.
func (s *loraStore) lock(sha string) (unlock func()) {
	s.mu.Lock()
	m := s.locks[sha]
	if m == nil {
		m = &sync.Mutex{}
		s.locks[sha] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// list returns the sha256 of the LoRAs requests may use, most recently used
// first, at most maxStatusLoras.
func (s *loraStore) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	type kv struct {
		sha  string
		used time.Time
	}
	var all []kv
	for sha, e := range s.held {
		if !e.drop {
			all = append(all, kv{sha, e.used})
		}
	}
	slices.SortFunc(all, func(a, b kv) int {
		if c := b.used.Compare(a.used); c != 0 {
			return c
		}
		return strings.Compare(a.sha, b.sha)
	})
	if len(all) > maxStatusLoras {
		all = all[:maxStatusLoras]
	}
	out := make([]string, len(all))
	for i, x := range all {
		out[i] = x.sha
	}
	return out
}

// take holds every sha for a request, or names the first one that is not
// available. Call release (see releaser) once when the request ends.
func (s *loraStore) take(shas []string) (missing string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sha := range shas {
		if e := s.held[sha]; e == nil || e.drop {
			return sha, false
		}
	}
	now := time.Now()
	for _, sha := range shas {
		e := s.held[sha]
		e.refs++
		e.used = now
	}
	return "", true
}

// loraOffer reports what the manifest offers, node-wide: the largest file any
// model accepts and the smallest cache any model asks for.
func (a *Agent) loraOffer() (maxBytes, cacheBytes int64, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, mod := range a.manifest.Models {
		if mod.Lora == nil {
			continue
		}
		maxBytes = max(maxBytes, mod.Lora.MaxBytes)
		if !ok || mod.Lora.CacheBytes < cacheBytes {
			cacheBytes = mod.Lora.CacheBytes
		}
		ok = true
	}
	return
}

// engineLora calls the engine's /v1/loras routes. It returns the status code.
func (a *Agent) engineLora(ctx context.Context, method, path string, body io.Reader, size int64, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.cfg.EngineURL+path, body)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return 0, errors.New("engine unreachable")
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
			return resp.StatusCode, errors.New("engine answered badly")
		}
		return resp.StatusCode, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}

// librarySHAs is the set of files the manifest lists as library LoRAs.
func (a *Agent) librarySHAs() map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]bool{}
	for _, mod := range a.manifest.Models {
		if mod.Lora == nil {
			continue
		}
		for _, e := range mod.Lora.Library {
			out[e.SHA256] = true
		}
	}
	return out
}

// syncLoras reads what the engine holds (GET /v1/loras) so a restarted agent
// neither downloads again what is already there nor forgets what to evict.
func (a *Agent) syncLoras(ctx context.Context) {
	if _, _, ok := a.loraOffer(); !ok {
		return
	}
	var list struct {
		Data []struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"data"`
	}
	started := time.Now()
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, err := a.engineLora(cctx, http.MethodGet, "/v1/loras", nil, 0, &list)
	if err != nil || status != http.StatusOK {
		a.cfg.Log.Warn("engine does not list LoRAs; uploaded LoRAs will not work until it does", "status", status, "err", err)
		return
	}
	s := a.loras
	var retry []string
	library := a.librarySHAs()
	s.mu.Lock()
	seen := map[string]bool{}
	for _, d := range list.Data {
		if !protocol.ValidSHA256(d.SHA256) {
			continue
		}
		seen[d.SHA256] = true
		if e := s.held[d.SHA256]; e == nil {
			s.held[d.SHA256] = &loraEntry{size: d.Size, used: time.Now(), added: time.Now()}
		} else {
			e.size = d.Size
			if e.drop && e.refs == 0 {
				retry = append(retry, d.SHA256) // a delete that failed earlier: try again
			}
		}
	}
	for sha, e := range s.held {
		// Gone from the engine. One added after this read started may be newer than it.
		if !seen[sha] && e.refs == 0 && e.added.Before(started) {
			delete(s.held, sha)
		}
	}
	for sha, e := range s.held {
		e.pinned = library[sha]
		if e.pinned {
			e.drop = false // a library file is never waiting to be deleted
		}
	}
	for sha := range library {
		if !seen[sha] {
			a.cfg.Log.Warn("library LoRA is not held by the engine, so it is not offered", "sha256", short(sha))
		}
	}
	s.synced = true
	s.mu.Unlock()
	for _, sha := range retry {
		go a.retryDrop(sha) // in the background: the caller may hold this file's lock
	}
}

// retryDrop deletes a LoRA whose earlier delete failed, unless it has been
// put or used again since.
func (a *Agent) retryDrop(sha string) {
	unlock := a.loras.lock(sha)
	defer unlock()
	a.loras.mu.Lock()
	e := a.loras.held[sha]
	again := e != nil && e.drop && e.refs == 0
	a.loras.mu.Unlock()
	if again {
		a.deleteLocked(sha)
	}
}

// loraRequest reads the LoRAs an image or video request names, checks them
// against the model's offer and holds them. n is how many it holds.
func (a *Agent) loraRequest(model string, m protocol.Message) (release func(), n int, err error) {
	noop := func() {}
	if m.Method != http.MethodPost || (!protocol.IsImage(m.Method, m.Path) && !protocol.StartsVideoJob(m.Method, m.Path)) {
		return noop, 0, nil
	}
	if !bytes.Contains(m.Body, []byte(`"loras"`)) {
		return noop, 0, nil // the common case: no second parse of a body that may hold images
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(m.Body, &fields) != nil {
		return noop, 0, nil // not ours to judge; the engine answers
	}
	raw, present := fields["loras"]
	if !present || string(raw) == "null" {
		return noop, 0, nil
	}
	var head struct {
		Loras []struct {
			SHA256 string `json:"sha256"`
		}
	}
	if json.Unmarshal(raw, &head.Loras) != nil {
		return nil, 0, errors.New(`loras must be a list of {"sha256", "scale"}`)
	}
	if len(head.Loras) == 0 {
		return noop, 0, nil
	}
	var offer *protocol.Lora
	a.mu.Lock()
	for _, mod := range a.manifest.Models {
		if mod.ID == model {
			offer = mod.Lora
		}
	}
	a.mu.Unlock()
	if offer == nil {
		return nil, 0, errors.New("this model takes no loras")
	}
	if len(head.Loras) > offer.Slots {
		return nil, 0, fmt.Errorf("at most %d loras per request", offer.Slots)
	}
	shas := make([]string, len(head.Loras))
	for i, l := range head.Loras {
		if !protocol.ValidSHA256(l.SHA256) {
			return nil, 0, errors.New("loras[].sha256 must be 64 lowercase hex digits")
		}
		shas[i] = l.SHA256
	}
	if missing, ok := a.loras.take(shas); !ok {
		return nil, 0, fmt.Errorf("lora %s is not held by this node", missing)
	}
	return a.releaser(shas), len(shas), nil
}

// releaser returns the function that ends a request's hold on shas: it drops
// the references and deletes a LoRA whose drop was waiting for the request.
func (a *Agent) releaser(shas []string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s := a.loras
			var gone []string
			s.mu.Lock()
			for _, sha := range shas {
				if e := s.held[sha]; e != nil {
					e.refs--
					if e.refs <= 0 && e.drop {
						gone = append(gone, sha)
					}
				}
			}
			s.mu.Unlock()
			for _, sha := range gone {
				a.deleteLora(sha)
			}
			if len(gone) > 0 {
				a.sendCurrent(a.statusMessage())
			}
		})
	}
}

// loraCount reads how many LoRAs a request body names.
func loraCount(body []byte) int {
	var head struct {
		Loras []json.RawMessage `json:"loras"`
	}
	_ = json.Unmarshal(body, &head)
	return len(head.Loras)
}

// deleteLora deletes a LoRA on the engine and forgets it.
func (a *Agent) deleteLora(sha string) {
	unlock := a.loras.lock(sha)
	defer unlock()
	_ = a.deleteLocked(sha)
}

// deleteLocked is deleteLora with the file's lock already held. It reports
// whether the engine no longer has the file.
func (a *Agent) deleteLocked(sha string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if status, err := a.engineLora(ctx, http.MethodDelete, "/v1/loras/"+sha, nil, 0, nil); err != nil || (status >= 400 && status != http.StatusNotFound) {
		a.cfg.Log.Warn("engine did not delete a LoRA", "sha256", sha[:12], "status", status, "err", err)
		return false // stays hidden; the next sync, drop or put retries
	}
	a.loras.mu.Lock()
	if e := a.loras.held[sha]; e != nil && e.refs <= 0 {
		delete(a.loras.held, sha)
	}
	a.loras.mu.Unlock()
	return true
}

// loraDrop handles lora_drop.
func (a *Agent) loraDrop(sha string) {
	if !protocol.ValidSHA256(sha) {
		return
	}
	if _, _, ok := a.loraOffer(); !ok {
		return
	}
	s := a.loras
	s.mu.Lock()
	e := s.held[sha]
	if e != nil && e.pinned {
		s.mu.Unlock()
		return // an operator's library file: the network cannot delete it
	}
	if e != nil && e.refs > 0 {
		e.drop = true // deleted when the last request using it ends
		s.mu.Unlock()
		a.sendCurrent(a.statusMessage()) // so the network stops sending it requests that name it
		return
	}
	if e != nil {
		e.drop = true
	}
	s.mu.Unlock()
	a.deleteLora(sha)
	a.sendCurrent(a.statusMessage())
}

// makeRoom frees disk for need bytes by deleting the least recently used
// LoRAs no request is using, and reserves the space. It refuses, deleting
// nothing, when the file cannot fit even with everything idle gone.
func (a *Agent) makeRoom(need, cache int64) error {
	s := a.loras
	s.mu.Lock()
	var pinned int64
	for _, e := range s.held {
		if e.refs > 0 && !e.pinned {
			pinned += e.size
		}
	}
	if need > cache || pinned+s.reserved+need > cache {
		s.mu.Unlock()
		return errors.New("no room")
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		var total int64
		for _, e := range s.held {
			if !e.pinned {
				total += e.size
			}
		}
		if total+s.reserved+need <= cache {
			s.reserved += need
			s.mu.Unlock()
			return nil
		}
		var victim string
		var oldest time.Time
		for sha, e := range s.held {
			if e.refs == 0 && !e.pinned && (victim == "" || e.used.Before(oldest)) {
				victim, oldest = sha, e.used
			}
		}
		if victim == "" {
			s.mu.Unlock()
			return errors.New("no room")
		}
		s.held[victim].drop = true
		s.mu.Unlock()
		a.deleteLora(victim)
		s.mu.Lock()
		if e := s.held[victim]; e != nil && e.drop {
			// The engine would not delete it: do not loop on it forever.
			s.mu.Unlock()
			return errors.New("no room")
		}
		s.mu.Unlock()
	}
}

// loraPut handles lora_put and answers lora_ready or lora_error.
func (a *Agent) loraPut(ctx context.Context, m protocol.Message, hosts []string, send func(protocol.Message) error) {
	reply := func(err error) {
		if err != nil {
			a.cfg.Log.Warn("LoRA refused", "sha256", short(m.SHA256), "err", err)
			msg := err.Error()
			if len(msg) > 200 {
				msg = strings.ToValidUTF8(msg[:200], "") + "…"
			}
			_ = send(protocol.Message{Type: "lora_error", SHA256: m.SHA256, Message: msg})
			return
		}
		_ = send(protocol.Message{Type: "lora_ready", SHA256: m.SHA256})
		a.sendCurrent(a.statusMessage())
	}
	maxBytes, cacheBytes, ok := a.loraOffer()
	if !ok {
		reply(errors.New("not offered"))
		return
	}
	if !protocol.ValidSHA256(m.SHA256) {
		reply(errors.New("bad sha256"))
		return
	}
	s := a.loras
	for {
		s.mu.Lock()
		// Already here: answer at once. A LoRA waiting to be dropped while a
		// request still uses it is still on the engine, so it is simply kept.
		if e := s.held[m.SHA256]; e != nil && (!e.drop || e.refs > 0) {
			e.drop = false
			e.used = time.Now()
			s.mu.Unlock()
			reply(nil)
			return
		}
		if m.Size <= 0 || m.Size > maxBytes {
			s.mu.Unlock()
			reply(errors.New("too large"))
			return
		}
		if f := s.fetching[m.SHA256]; f != nil {
			s.mu.Unlock()
			select {
			case <-f.done:
				if f.canceled && ctx.Err() == nil {
					continue // that download died with an old link; this one is alive
				}
				reply(f.err)
			case <-ctx.Done():
			}
			return
		}
		f := &loraFetch{done: make(chan struct{})}
		s.fetching[m.SHA256] = f
		s.mu.Unlock()
		a.fetchInto(ctx, m, hosts, cacheBytes, f)
		reply(f.err)
		return
	}
}

// fetchInto makes room, downloads the file named by m and records it, setting
// f.err, and finishes f.
func (a *Agent) fetchInto(ctx context.Context, m protocol.Message, hosts []string, cacheBytes int64, f *loraFetch) {
	s := a.loras
	var reserved int64
	defer func() {
		s.mu.Lock()
		delete(s.fetching, m.SHA256)
		s.reserved -= reserved
		s.mu.Unlock()
		f.canceled = f.err != nil && ctx.Err() != nil
		close(f.done)
	}()
	unlock := s.lock(m.SHA256)
	defer unlock()
	f.err = func() error {
		if m.Expires > 0 && time.Now().Unix() >= m.Expires {
			return errors.New("expired")
		}
		u, err := checkLoraURL(m.URL, hosts)
		if err != nil {
			return err
		}
		if !s.isSynced() {
			a.syncLoras(ctx)
		}
		// An earlier delete of this file that the engine refused would make the
		// engine answer the new upload without reading it: finish that first.
		s.mu.Lock()
		stale := s.held[m.SHA256]
		s.mu.Unlock()
		if stale != nil && !a.deleteLocked(m.SHA256) {
			return errors.New("engine did not delete the old file")
		}
		if err := a.makeRoom(m.Size, cacheBytes); err != nil {
			return err
		}
		reserved = m.Size
		return a.fetchLora(ctx, u, m.SHA256, m.Size, hosts)
	}()
	if f.err == nil {
		s.mu.Lock()
		now := time.Now()
		if e := s.held[m.SHA256]; e != nil {
			e.size, e.used, e.drop = m.Size, now, false // never replace an entry requests hold
		} else {
			s.held[m.SHA256] = &loraEntry{size: m.Size, used: now, added: now}
		}
		s.mu.Unlock()
	}
}

func (s *loraStore) isSynced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.synced
}

// loraMaxHeader bounds the safetensors header read to check a LoRA's fit.
const loraMaxHeader = 10 << 20

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// fetchLora downloads u and streams it to the engine, which checks it again.
func (a *Agent) fetchLora(ctx context.Context, u *url.URL, sha string, size int64, hosts []string) error {
	ctx, cancel := context.WithTimeout(ctx, loraMaxTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("bad url")
	}
	client := a.loraHTTP(hosts)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("download failed")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size {
		return errors.New("size mismatch")
	}
	idle := newIdleReader(resp.Body, loraIdle, cancel)
	defer idle.stop()
	h := sha256.New()
	tee := io.TeeReader(io.LimitReader(idle, size+1), h)
	body, fit := io.Reader(tee), (*fitReader)(nil)
	if matches := a.loraMatches(); len(matches) > 0 {
		fit = &fitReader{r: tee, matches: matches}
		body = fit
	}
	status, err := a.engineLora(ctx, http.MethodPut, "/v1/loras/"+sha, body, size, nil)
	switch {
	case fit != nil && fit.err != nil:
		// Cut the upload at the header: the engine keeps nothing of a cut file.
		return fit.err
	case err != nil && ctx.Err() != nil:
		return errors.New("download failed")
	case err != nil:
		return errors.New("engine unreachable")
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented:
		return errors.New("engine does not take loras")
	case status != http.StatusOK && status != http.StatusCreated:
		return errors.New("engine refused the file")
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		a.deleteLora(sha)
		return errors.New("hash mismatch")
	}
	return nil
}

// loraMatches returns the fit checks a LoRA must pass, or nil when any is
// enough: a model that offers LoRAs without a match takes any file. The file
// must fit at least one model's match, as lora_put does not say which model.
func (a *Agent) loraMatches() []*protocol.LoraMatch {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*protocol.LoraMatch
	for _, mod := range a.manifest.Models {
		if mod.Lora == nil {
			continue
		}
		if mod.Lora.Match.Empty() {
			return nil
		}
		out = append(out, mod.Lora.Match)
	}
	return out
}

// fitReader passes a LoRA through and, once the safetensors header has gone by,
// checks it against the models' matches (names and shapes only). On a mismatch
// it fails the read with err, which stops the upload.
type fitReader struct {
	r       io.Reader
	matches []*protocol.LoraMatch
	buf     []byte
	need    int // bytes of header wanted; 0 until the length is known
	done    bool
	err     error
}

func (f *fitReader) Read(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := f.r.Read(p)
	if n > 0 && !f.done {
		f.take(p[:n])
		if f.err != nil {
			return 0, f.err
		}
	}
	return n, err
}

func (f *fitReader) take(b []byte) {
	f.buf = append(f.buf, b...)
	if f.need == 0 && len(f.buf) >= 8 {
		n, ok := protocol.HeaderLen(f.buf, loraMaxHeader)
		if !ok {
			f.done = true // not for us to judge: the engine refuses a bad file
			return
		}
		f.need = n
	}
	if f.need == 0 || len(f.buf) < f.need {
		return
	}
	f.done = true
	var first error
	for _, m := range f.matches {
		err := m.Fit(f.buf[:f.need])
		if err == nil {
			return
		}
		if first == nil {
			first = err
		}
	}
	f.err = fmt.Errorf("does not fit the model: %v", first)
}

// idleReader cancels a transfer that delivers no bytes for d.
type idleReader struct {
	r io.Reader
	t *time.Timer
	d time.Duration
}

func newIdleReader(r io.Reader, d time.Duration, cancel context.CancelFunc) *idleReader {
	return &idleReader{r: r, d: d, t: time.AfterFunc(d, cancel)}
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.t.Reset(i.d)
	}
	return n, err
}

func (i *idleReader) stop() { i.t.Stop() }

// loraHTTP is the client for LoRA downloads: the configured one, or a default
// that only dials public addresses and follows redirects only to allowed hosts.
func (a *Agent) loraHTTP(hosts []string) *http.Client {
	c := a.cfg.LoraClient
	if c == nil {
		c = &http.Client{Transport: &http.Transport{
			DialContext:         publicDialer,
			TLSHandshakeTimeout: 15 * time.Second,
			MaxIdleConns:        2,
			IdleConnTimeout:     30 * time.Second,
		}}
	}
	cc := *c
	cc.Timeout = 0
	cc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		_, err := checkLoraURL(req.URL.String(), hosts)
		return err
	}
	return &cc
}

// checkLoraURL checks a lora_put URL against the hosts it may come from.
func checkLoraURL(raw string, hosts []string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("bad url")
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, errors.New("bad url")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, errors.New("bad url")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, errors.New("bad url") // never a bare address
	}
	if !slices.Contains(hosts, host) {
		return nil, errors.New("host not allowed")
	}
	return u, nil
}

// loraHosts is the set of hosts a download may use: the network's own, in
// outbound mode, and those it lists in welcome. Lowercase, without ports.
func (a *Agent) loraHosts(welcome []string) []string {
	var hosts []string
	if u, err := url.Parse(a.cfg.NetworkURL); err == nil && u.Hostname() != "" {
		hosts = append(hosts, strings.ToLower(u.Hostname()))
	}
	for _, h := range welcome {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// notPublic lists ranges that are not public addresses but that Go's own
// predicates do not catch: carrier-grade NAT, benchmarking, protocol
// assignments, reserved space, and the translation prefixes that embed other
// addresses (NAT64, 6to4).
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2002::/16"),
}

// publicDialer resolves the host itself and dials only public addresses, so a
// name that points inside the operator's network cannot be used to reach it.
func publicDialer(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	last := errors.New("no public address")
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() ||
			ip.IsUnspecified() || slices.ContainsFunc(notPublic, func(p netip.Prefix) bool { return p.Contains(ip) }) {
			continue
		}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}
