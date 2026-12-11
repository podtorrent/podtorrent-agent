package protocol

// LoRA fit check (spec: "Does it fit?"). It reads only the tensor names and
// shapes in a safetensors header, never weights.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Limits of a LoraMatch.
const (
	MaxMatchEntries = 32 // strings per list; dims per list
	MaxMatchString  = 64 // characters in one string
)

// LoraMatch is what a LoRA's tensors must look like to fit a model's base
// (spec: "Does it fit?"). Every list that is set must be satisfied; a nil or
// empty match accepts everything.
type LoraMatch struct {
	// KeyContainsAny: at least one tensor name contains one of these.
	KeyContainsAny []string `json:"key_contains_any,omitempty"`
	// KeyContainsNone: no tensor name contains any of these.
	KeyContainsNone []string `json:"key_contains_none,omitempty"`
	// Dims: at least one tensor of two or more dimensions has a dimension
	// equal to one of these (the base model's hidden sizes).
	Dims []int64 `json:"dims,omitempty"`
}

// Check reports what is wrong with the declaration itself, or nil.
func (m *LoraMatch) Check() error {
	if m == nil {
		return nil
	}
	for name, list := range map[string][]string{"key_contains_any": m.KeyContainsAny, "key_contains_none": m.KeyContainsNone} {
		if len(list) > MaxMatchEntries {
			return fmt.Errorf("lora.match.%s has more than %d entries", name, MaxMatchEntries)
		}
		for _, s := range list {
			if s == "" || len(s) > MaxMatchString {
				return fmt.Errorf("lora.match.%s entries must be 1 to %d characters", name, MaxMatchString)
			}
		}
	}
	if len(m.Dims) > MaxMatchEntries {
		return fmt.Errorf("lora.match.dims has more than %d entries", MaxMatchEntries)
	}
	for _, d := range m.Dims {
		if d < 1 {
			return fmt.Errorf("lora.match.dims entries must be at least 1")
		}
	}
	return nil
}

// Empty reports whether the match checks nothing.
func (m *LoraMatch) Empty() bool {
	return m == nil || len(m.KeyContainsAny)+len(m.KeyContainsNone)+len(m.Dims) == 0
}

// Fit checks a safetensors file against the match. hdr is the file's 8-byte
// length and JSON header (as read from its start, or more). It returns nil
// when the file fits, when the match is empty, and when the header cannot be
// read (a bad file is the engine's to refuse, not a mismatch). Otherwise the
// error says, briefly, what did not match.
func (m *LoraMatch) Fit(hdr []byte) error {
	if m.Empty() || len(hdr) < 10 {
		return nil
	}
	n := binary.LittleEndian.Uint64(hdr[:8])
	if n > uint64(len(hdr)-8) {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(hdr[8:8+n], &raw) != nil {
		return nil
	}
	type tensor struct {
		name  string
		shape []int64
	}
	var ts []tensor
	for name, v := range raw {
		if name == "__metadata__" {
			continue
		}
		var t struct {
			Shape []int64 `json:"shape"`
		}
		if json.Unmarshal(v, &t) != nil {
			return nil
		}
		ts = append(ts, tensor{name, t.Shape})
	}
	slices.SortFunc(ts, func(a, b tensor) int { return strings.Compare(a.name, b.name) })
	if len(m.KeyContainsAny) > 0 {
		ok := slices.ContainsFunc(ts, func(t tensor) bool { return containsAny(t.name, m.KeyContainsAny) })
		if !ok {
			return fmt.Errorf("no tensor name contains any of %q", m.KeyContainsAny)
		}
	}
	if len(m.KeyContainsNone) > 0 {
		for _, t := range ts {
			if sub := firstContained(t.name, m.KeyContainsNone); sub != "" {
				return fmt.Errorf("tensor name %q contains %q", t.name, sub)
			}
		}
	}
	if len(m.Dims) > 0 {
		ok := slices.ContainsFunc(ts, func(t tensor) bool {
			return len(t.shape) >= 2 && slices.ContainsFunc(t.shape, func(d int64) bool { return slices.Contains(m.Dims, d) })
		})
		if !ok {
			return fmt.Errorf("no tensor has a dimension in %v", m.Dims)
		}
	}
	return nil
}

func containsAny(s string, subs []string) bool { return firstContained(s, subs) != "" }

func firstContained(s string, subs []string) string {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return sub
		}
	}
	return ""
}

// HeaderLen reports how many bytes of a safetensors file Fit needs, from its
// first 8 bytes: the length prefix plus the JSON header. ok is false when the
// length is not plausible.
func HeaderLen(prefix []byte, maxHeader uint64) (n int, ok bool) {
	if len(prefix) < 8 {
		return 0, false
	}
	h := binary.LittleEndian.Uint64(prefix[:8])
	if h < 2 || h > maxHeader {
		return 0, false
	}
	return 8 + int(h), true
}
