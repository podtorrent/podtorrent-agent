// Package protocol holds the message types of the PodTorrent node protocol v0.
// See spec/protocol-v0.md.
package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const Version = 0

// Message is the envelope for every frame. Only the fields for its Type are set.
type Message struct {
	Type        string            `json:"type"`
	Protocol    *int              `json:"protocol,omitempty"`
	Agent       string            `json:"agent,omitempty"`
	Node        string            `json:"node,omitempty"`
	Manifest    *Manifest         `json:"manifest,omitempty"`
	FreeSlots   *int              `json:"free_slots,omitempty"`
	FreeByModel map[string]int    `json:"free_by_model,omitempty"`
	ID          string            `json:"id,omitempty"`
	Method      string            `json:"method,omitempty"`
	Path        string            `json:"path,omitempty"`
	Body        json.RawMessage   `json:"body,omitempty"`
	Status      int               `json:"status,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Data        string            `json:"data,omitempty"`
	Encoding    string            `json:"encoding,omitempty"` // "base64" for binary response_chunk data
	Message     string            `json:"message,omitempty"`
	ReceiptKey  string            `json:"receipt_key,omitempty"` // base64 Ed25519 public key (hello, welcome)
	Receipt     string            `json:"receipt,omitempty"`     // serialised Receipt; Sig signs these bytes
	Sig         string            `json:"sig,omitempty"`
	// LoRAs (spec: "LoRAs"). SHA256, Size, URL and Expires are in lora_put,
	// lora_drop, lora_ready and lora_error; Loras is in status; LoraHosts is in welcome.
	SHA256    string   `json:"sha256,omitempty"`
	Size      int64    `json:"size,omitempty"`
	URL       string   `json:"url,omitempty"`
	Expires   int64    `json:"expires,omitempty"` // Unix seconds
	Loras     []string `json:"loras,omitempty"`
	LoraHosts []string `json:"lora_hosts,omitempty"`
}

// Receipt is one side's account of a finished request (spec: "Receipts").
// The network's receipt adds Tier, CostUSD and NodeSig.
type Receipt struct {
	ID               string   `json:"id"`
	Node             string   `json:"node"`
	Model            string   `json:"model"`
	Status           int      `json:"status"`
	PromptTokens     *int     `json:"prompt_tokens"`
	CompletionTokens *int     `json:"completion_tokens"`
	CachedTokens     *int     `json:"cached_tokens"`
	VideoSeconds     *float64 `json:"video_seconds,omitempty"` // video jobs only
	Images           *int     `json:"images,omitempty"`        // image requests only: how many were made
	Loras            *int     `json:"loras,omitempty"`         // requests that used LoRAs: how many
	Size             string   `json:"size,omitempty"`          // video jobs and image requests only
	TS               int64    `json:"ts"`
	Tier             string   `json:"tier,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	NodeSig          *string  `json:"node_sig,omitempty"`
}

// SameCounts reports whether two receipts agree on the fields that are compared.
func (r Receipt) SameCounts(o Receipt) bool {
	eq := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	eqf := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return r.ID == o.ID && r.Node == o.Node && r.Model == o.Model && r.Status == o.Status &&
		eq(r.PromptTokens, o.PromptTokens) && eq(r.CompletionTokens, o.CompletionTokens) && eq(r.CachedTokens, o.CachedTokens) &&
		eqf(r.VideoSeconds, o.VideoSeconds) && eq(r.Images, o.Images) &&
		// Compared only when both sides say: a network that does not know LoRAs sends none.
		(r.Loras == nil || o.Loras == nil || *r.Loras == *o.Loras)
}

type Manifest struct {
	Node   string   `json:"node"`
	Models []Model  `json:"models"`
	Tiers  []string `json:"tiers,omitempty"` // "interactive", "batch"; default both
	Price  *Price   `json:"price,omitempty"`
	// Declared full-load power draw, for tokens per watt on the dashboard.
	PowerWatts float64 `json:"power_watts,omitempty"`
}

type Model struct {
	ID         string `json:"id"`
	Quant      string `json:"quant,omitempty"`
	ContextMax int    `json:"context_max,omitempty"`
	Slots      int    `json:"slots"`
	Speed      *Speed `json:"speed,omitempty"`
	// Slots batch work may not take, kept for interactive requests.
	InteractiveReserve int            `json:"interactive_reserve,omitempty"`
	CachedPrompts      []CachedPrompt `json:"cached_prompts,omitempty"`
	Price              *Price         `json:"price,omitempty"` // overrides the node-wide price
	PowerWatts         float64        `json:"power_watts,omitempty"`
	Modality           string         `json:"modality,omitempty"` // "text" (default), "video" or "image"
	// Reference inputs the model accepts besides the prompt: "image" (a first
	// frame or reference image, or the image to edit) and "mask". Empty means
	// none; a request that sends one the model does not list is refused.
	Inputs []string `json:"inputs,omitempty"`
	// Extra request fields the model accepts, beyond the OpenAI ones for its
	// modality. A request field that is neither is refused with a 400 by the
	// network; an engine may still be stricter.
	Params []Param `json:"params,omitempty"`
	// Set when the engine serves the model as the head of a layer-split pipeline.
	Pipeline *Pipeline `json:"pipeline,omitempty"`
	// Set when the model takes LoRAs that clients upload (spec: "LoRAs").
	Lora *Lora `json:"lora,omitempty"`
}

// Lora is a model's offer to apply uploaded LoRAs (spec: "LoRAs").
type Lora struct {
	Base       string `json:"base"`                  // base model family label, 1 to 64 characters
	Slots      int    `json:"slots"`                 // most LoRAs one request may use, 1 to 4
	MaxBytes   int64  `json:"max_bytes"`             // largest file accepted
	CacheBytes int64  `json:"cache_bytes"`           // disk kept for LoRAs, node-wide
	PriceExtra *Price `json:"price_extra,omitempty"` // added to the unit price when a request uses a LoRA
	// LoRAs the operator holds in the engine, selectable by name (spec: "Library LoRAs").
	Library []LibraryLora `json:"library,omitempty"`
	// What a LoRA's tensor names and shapes must look like to fit the base
	// model (spec: "Does it fit?"). Absent: no check.
	Match *LoraMatch `json:"match,omitempty"`
}

// LibraryLora is one LoRA the operator provides (spec: "Library LoRAs").
type LibraryLora struct {
	Name         string   `json:"name"`                    // 1 to 64 characters of a-z, 0-9, - and _; unique in the node
	SHA256       string   `json:"sha256"`                  // the file's identity
	Size         int64    `json:"size"`                    // bytes
	Label        string   `json:"label,omitempty"`         // for people, up to 64 characters
	DefaultScale *float64 `json:"default_scale,omitempty"` // 0 to 2, default 0.8
}

// MaxLibraryLoras is the most library entries one model may list.
const MaxLibraryLoras = 32

// MaxLoraSlots is the most LoRAs one request may use.
const MaxLoraSlots = 4

// Check reports what is wrong with a model's LoRA offer, or nil.
func (l *Lora) Check() error {
	switch {
	case l.Base == "" || len(l.Base) > 64:
		return errors.New("lora.base must be 1 to 64 characters")
	case l.Slots < 1 || l.Slots > MaxLoraSlots:
		return fmt.Errorf("lora.slots must be from 1 to %d", MaxLoraSlots)
	case l.MaxBytes <= 0:
		return errors.New("lora.max_bytes must be greater than 0")
	case l.CacheBytes < l.MaxBytes:
		return errors.New("lora.cache_bytes must be at least lora.max_bytes")
	case len(l.Library) > MaxLibraryLoras:
		return fmt.Errorf("lora.library has more than %d entries", MaxLibraryLoras)
	}
	if err := l.Match.Check(); err != nil {
		return err
	}
	names := map[string]bool{}
	for i, e := range l.Library {
		f := fmt.Sprintf("lora.library[%d]", i)
		switch {
		case !validLibraryName(e.Name):
			return fmt.Errorf("%s.name must be 1 to 64 characters of a-z, 0-9, - and _", f)
		case names[e.Name]:
			return fmt.Errorf("%s.name %q is listed twice", f, e.Name)
		case !ValidSHA256(e.SHA256):
			return fmt.Errorf("%s.sha256 must be 64 lowercase hex digits", f)
		case e.Size <= 0:
			return fmt.Errorf("%s.size must be greater than 0", f)
		case len(e.Label) > 64:
			return fmt.Errorf("%s.label must be at most 64 characters", f)
		case e.DefaultScale != nil && (*e.DefaultScale < 0 || *e.DefaultScale > 2):
			return fmt.Errorf("%s.default_scale must be from 0 to 2", f)
		}
		names[e.Name] = true
	}
	return nil
}

func validLibraryName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// ValidSHA256 reports whether s is 64 lowercase hex digits.
func ValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Pipeline describes a model served across several machines by layer range
// (spec/protocol-v0.md, "Layer-split pipelines"). Informational: the network
// treats the node like any other.
type Pipeline struct {
	Layers int   `json:"layers"`
	Hops   []Hop `json:"hops,omitempty"` // the current route, in order
}

// Hop is one stage of a pipeline: layers [Lo, Hi) on one machine.
type Hop struct {
	Peer string `json:"peer,omitempty"` // the machine's name, or its node id once known
	Lo   int    `json:"lo"`
	Hi   int    `json:"hi"`
}

// CachedPrompt is an opening of the conversation the engine keeps processed.
// SHA256 is computed as in spec/protocol-v0.md ("Cached prompts").
type CachedPrompt struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Tokens int    `json:"tokens,omitempty"`
}

// Param declares one extra request field a model accepts (spec: "Model
// parameters"). Type is "string", "integer", "number" or "boolean". Min and
// Max bound numbers; Enum lists the allowed strings. Default is informational.
type Param struct {
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Min      *float64        `json:"min,omitempty"`
	Max      *float64        `json:"max,omitempty"`
	Enum     []string        `json:"enum,omitempty"`
	Default  json.RawMessage `json:"default,omitempty"`
	Required bool            `json:"required,omitempty"`
}

type Speed struct {
	SingleTPS float64 `json:"single_tps,omitempty"`
	BatchTPS  float64 `json:"batch_tps,omitempty"`
}

type Price struct {
	PerMtokIn       float64 `json:"per_mtok_in"`
	PerMtokOut      float64 `json:"per_mtok_out"`
	PerMtokInCached float64 `json:"per_mtok_in_cached,omitempty"`
	PerVideoSecond  float64 `json:"per_video_second,omitempty"` // video models
	// PerVideoSecondBySize is the per-second video price for each accepted
	// size, keyed "WIDTHxHEIGHT". PerVideoSecond is then the rate when a
	// request names no size.
	PerVideoSecondBySize map[string]float64 `json:"per_video_second_by_size,omitempty"`
	PerImage             float64            `json:"per_image,omitempty"` // image models
	Batch                *Price             `json:"batch,omitempty"`     // batch-tier price
}

// TotalSlots is the node-wide concurrency limit.
func (m *Manifest) TotalSlots() int {
	n := 0
	for _, mod := range m.Models {
		n += mod.Slots
	}
	return n
}

// Allowed reports whether the network may ask a node to call method path on
// its engine (spec: the request table). A path may carry a query string of
// plain name=value pairs, as in OpenAI's list and content-variant requests.
func Allowed(method, path string) bool {
	p, q, hasQ := strings.Cut(path, "?")
	if hasQ && !validQuery(q) {
		return false
	}
	switch method {
	case "POST":
		if hasQ {
			return false
		}
		switch p {
		case "/v1/chat/completions", "/v1/videos", "/v1/images/generations", "/v1/images/edits":
			return true
		}
		id, ok := remixID(p)
		return ok && validJobID(id)
	case "GET":
		if p == "/v1/videos" {
			return true
		}
		if !strings.HasPrefix(p, "/v1/videos/") {
			return false
		}
		id, rest, _ := strings.Cut(strings.TrimPrefix(p, "/v1/videos/"), "/")
		return validJobID(id) && (rest == "" || rest == "content") && (rest == "content" || !hasQ)
	case "DELETE":
		id, rest, _ := strings.Cut(strings.TrimPrefix(p, "/v1/videos/"), "/")
		return !hasQ && strings.HasPrefix(p, "/v1/videos/") && validJobID(id) && rest == ""
	}
	return false
}

// remixID returns the source job id of a POST /v1/videos/{id}/remix path.
func remixID(p string) (string, bool) {
	id, rest, ok := strings.Cut(strings.TrimPrefix(p, "/v1/videos/"), "/")
	return id, ok && strings.HasPrefix(p, "/v1/videos/") && rest == "remix"
}

func validQuery(q string) bool {
	if len(q) > 256 {
		return false
	}
	for _, c := range q {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("_-.=&", c) {
			return false
		}
	}
	return true
}

// StartsVideoJob reports whether the request creates a video job (and so
// holds its slot until the job ends): a new video or a remix.
func StartsVideoJob(method, path string) bool {
	if method != "POST" {
		return false
	}
	if path == "/v1/videos" {
		return true
	}
	_, ok := remixID(path)
	return ok
}

// IsImage reports whether the request is an image generation or edit: answered
// in one response, billed per image.
func IsImage(method, path string) bool {
	return method == "POST" && (path == "/v1/images/generations" || path == "/v1/images/edits")
}

// VideoJobID returns the job id in a video status, content, delete or remix
// path, or "".
func VideoJobID(path string) string {
	p, _, _ := strings.Cut(path, "?")
	id, _, _ := strings.Cut(strings.TrimPrefix(p, "/v1/videos/"), "/")
	return id
}

func validJobID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func Int(v int) *int { return &v }
