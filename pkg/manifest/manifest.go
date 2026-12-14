// Package manifest reads, checks and writes node manifests
// (spec/protocol-v0.md, "Manifest"). It is part of the public API for
// programs built on the agent, such as a desktop app.
package manifest

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

type (
	Manifest     = protocol.Manifest
	Model        = protocol.Model
	Price        = protocol.Price
	Speed        = protocol.Speed
	CachedPrompt = protocol.CachedPrompt
	Pipeline     = protocol.Pipeline
	Param        = protocol.Param
	Hop          = protocol.Hop
	Lora         = protocol.Lora
	LoraMatch    = protocol.LoraMatch
)

// Load reads a manifest file. It fails if the file is not valid JSON or has
// no node name or no slots; Validate finds the other problems.
func Load(path string) (Manifest, error) {
	var m Manifest
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("manifest: %w", err)
	}
	if m.Node == "" || m.TotalSlots() == 0 {
		return m, fmt.Errorf("manifest needs a node name and at least one model with slots > 0")
	}
	return m, nil
}

// Save writes m to path atomically, so an agent watching the file never reads
// half of it.
func Save(path string, m Manifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manifest-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Problem is one thing wrong with a manifest. Field is a JSON path such as
// "models[0].slots".
type Problem struct {
	Field   string
	Message string
}

func (p Problem) String() string { return p.Field + ": " + p.Message }

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate returns every problem it finds in m; none means the network will
// accept it.
func Validate(m Manifest) []Problem {
	var ps []Problem
	add := func(field, format string, args ...any) {
		ps = append(ps, Problem{field, fmt.Sprintf(format, args...)})
	}
	if m.Node == "" {
		add("node", "is required")
	}
	for i, t := range m.Tiers {
		if t != "interactive" && t != "batch" {
			add(fmt.Sprintf("tiers[%d]", i), "must be interactive or batch, not %q", t)
		}
	}
	if m.PowerWatts < 0 {
		add("power_watts", "must not be negative")
	}
	checkPrice(add, "price", m.Price)
	if len(m.Models) == 0 {
		add("models", "needs at least one model")
	}
	seen := map[string]bool{}
	for i, mod := range m.Models {
		f := fmt.Sprintf("models[%d]", i)
		switch {
		case mod.ID == "":
			add(f+".id", "is required")
		case seen[mod.ID]:
			add(f+".id", "%q is listed twice", mod.ID)
		}
		seen[mod.ID] = true
		if mod.Slots <= 0 {
			add(f+".slots", "must be at least 1")
		}
		if mod.InteractiveReserve < 0 || mod.InteractiveReserve > mod.Slots {
			add(f+".interactive_reserve", "must be between 0 and slots (%d)", mod.Slots)
		}
		if mod.ContextMax < 0 {
			add(f+".context_max", "must not be negative")
		}
		if mod.PowerWatts < 0 {
			add(f+".power_watts", "must not be negative")
		}
		if mod.Modality != "" && mod.Modality != "text" && mod.Modality != "video" && mod.Modality != "image" {
			add(f+".modality", "must be text, video or image, not %q", mod.Modality)
		}
		for j, in := range mod.Inputs {
			if in != "image" && in != "mask" {
				add(fmt.Sprintf("%s.inputs[%d]", f, j), "must be image or mask, not %q", in)
			}
		}
		checkParams(add, f+".params", mod.Params)
		if mod.Speed != nil && (mod.Speed.SingleTPS < 0 || mod.Speed.BatchTPS < 0) {
			add(f+".speed", "must not be negative")
		}
		checkPrice(add, f+".price", mod.Price)
		checkPipeline(add, f+".pipeline", mod.Pipeline)
		if mod.Lora != nil {
			if mod.Modality != "image" && mod.Modality != "video" {
				add(f+".lora", "is for image and video models; set modality")
			}
			if err := mod.Lora.Check(); err != nil {
				add(f+".lora", "%v", err)
			}
			checkPrice(add, f+".lora.price_extra", mod.Lora.PriceExtra)
			for j, p := range mod.Params {
				if p.Name == "loras" { // a standard field of models that take LoRAs
					add(fmt.Sprintf("%s.params[%d].name", f, j), "loras is a standard field of a model with lora")
				}
			}
		}
		for j, cp := range mod.CachedPrompts {
			g := fmt.Sprintf("%s.cached_prompts[%d]", f, j)
			if cp.Name == "" {
				add(g+".name", "is required")
			}
			if !sha256Hex.MatchString(cp.SHA256) {
				add(g+".sha256", "must be 64 lowercase hex digits")
			}
		}
	}
	return ps
}

func checkPipeline(add func(string, string, ...any), field string, p *Pipeline) {
	if p == nil {
		return
	}
	if p.Layers <= 0 {
		add(field+".layers", "must be at least 1")
	}
	next := 0
	for i, h := range p.Hops {
		if h.Lo != next || h.Hi <= h.Lo || (p.Layers > 0 && h.Hi > p.Layers) {
			add(fmt.Sprintf("%s.hops[%d]", field, i), "must cover layers from %d, in order, within [0, %d)", next, p.Layers)
			return
		}
		next = h.Hi
	}
	if len(p.Hops) > 0 && next != p.Layers {
		add(field+".hops", "cover layers [0, %d), not all %d", next, p.Layers)
	}
}

func checkPrice(add func(string, string, ...any), field string, p *Price) {
	if p == nil {
		return
	}
	if p.PerMtokIn < 0 || p.PerMtokOut < 0 || p.PerMtokInCached < 0 || p.PerVideoSecond < 0 || p.PerImage < 0 {
		add(field, "prices must not be negative")
	}
	if len(p.PerVideoSecondBySize) > 0 {
		if p.PerVideoSecond <= 0 {
			add(field+".per_video_second", "is required (and above 0) when per_video_second_by_size is set: it is the rate for a request without a size")
		}
		keys := make([]string, 0, len(p.PerVideoSecondBySize))
		for k := range p.PerVideoSecondBySize {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := p.PerVideoSecondBySize[k]
			if !validSize(k) {
				add(field+".per_video_second_by_size", "key %q must be WIDTHxHEIGHT, like \"1280x720\"", k)
			}
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				add(field+".per_video_second_by_size", "price for %q must be a number of at least 0", k)
			}
		}
	}
	checkPrice(add, field+".batch", p.Batch)
}

// validSize reports whether s is WIDTHxHEIGHT with positive whole numbers and
// a lowercase x, as a request's size is written.
func validSize(s string) bool {
	w, h, ok := strings.Cut(s, "x")
	if !ok {
		return false
	}
	for _, d := range []string{w, h} {
		n, err := strconv.Atoi(d)
		if err != nil || n <= 0 || strconv.Itoa(n) != d {
			return false
		}
	}
	return true
}

// reservedParams are request fields the network and engines already define;
// a model cannot redeclare them as extra parameters.
var reservedParams = map[string]bool{"model": true, "prompt": true, "seconds": true, "size": true, "quality": true,
	"n": true, "input_reference": true, "image": true, "mask": true, "response_format": true, "output_format": true,
	"user": true, "seed": true, "width": true, "height": true, "frames": true, "fps": true, "podtorrent": true}

func checkParams(add func(string, string, ...any), field string, params []protocol.Param) {
	seen := map[string]bool{}
	for i, p := range params {
		f := fmt.Sprintf("%s[%d]", field, i)
		switch {
		case p.Name == "" || strings.ToLower(p.Name) != p.Name || strings.ContainsAny(p.Name, " .{}\"/"):
			add(f+".name", "must be a lowercase field name, like \"seed\"")
		case reservedParams[p.Name]:
			add(f+".name", "%q is a standard field and need not be declared", p.Name)
		case seen[p.Name]:
			add(f+".name", "%q is listed twice", p.Name)
		}
		seen[p.Name] = true
		switch p.Type {
		case "string", "boolean":
			if p.Min != nil || p.Max != nil {
				add(f, "min and max apply to numbers only")
			}
		case "integer", "number":
			if len(p.Enum) > 0 {
				add(f+".enum", "applies to strings only")
			}
			if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
				add(f, "min must not exceed max")
			}
		default:
			add(f+".type", "must be string, integer, number or boolean, not %q", p.Type)
		}
	}
}
