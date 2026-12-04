package comfyvideo

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

// Request fields every request of a modality may carry (spec: "Model
// parameters"). Anything else must be declared in Config.Params, or the
// request gets a 400 naming the field, rather than being silently dropped.
var (
	videoFields = fieldSet("model", "prompt", "seconds", "size", "quality", "seed", "input_reference", "user")
	imageFields = fieldSet("model", "prompt", "n", "size", "quality", "seed", "response_format", "output_format",
		"user", "image", "mask")
	// Placeholders the adapter fills itself; operators cannot declare them as params.
	builtinPlaceholders = fieldSet("prompt", "width", "height", "seconds", "fps", "frames", "seed", "n",
		"image", "image2", "image3", "image4", "mask")
)

func fieldSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

var paramName = regexp.MustCompile(`^[a-z0-9_]+$`)

var placeholderRe = regexp.MustCompile(`\{\{\s*([a-z0-9_]+)\s*\}\}`)

// placeholders lists the {{names}} a workflow uses.
func placeholders(wf []byte) map[string]bool {
	out := map[string]bool{}
	for _, m := range placeholderRe.FindAllSubmatch(wf, -1) {
		out[string(m[1])] = true
	}
	return out
}

// checkParams validates the operator's declared extra parameters.
func checkParams(params []protocol.Param, std map[string]bool) error {
	seen := map[string]bool{}
	for _, p := range params {
		switch {
		case !paramName.MatchString(p.Name):
			return fmt.Errorf("param %q: name must be lowercase letters, digits and _", p.Name)
		case std[p.Name] || builtinPlaceholders[p.Name]:
			return fmt.Errorf("param %q is a standard field and need not be declared", p.Name)
		case seen[p.Name]:
			return fmt.Errorf("param %q is declared twice", p.Name)
		}
		seen[p.Name] = true
		if !p.Required && len(p.Default) == 0 {
			// A workflow placeholder must always get a value.
			return fmt.Errorf("param %q needs a default, or required: true", p.Name)
		}
		if len(p.Default) > 0 {
			if _, err := coerce(p, p.Default); err != nil {
				return fmt.Errorf("param %q default: %w", p.Name, err)
			}
		}
	}
	return nil
}

// coerce checks raw against the declaration and returns the typed value.
func coerce(p protocol.Param, raw json.RawMessage) (any, error) {
	fail := func(want string) (any, error) { return nil, fmt.Errorf("%s must be %s", p.Name, want) }
	switch p.Type {
	case "string":
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return fail("a string")
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
			return fail("one of " + strings.Join(p.Enum, ", "))
		}
		return s, nil
	case "boolean":
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return fail("true or false")
		}
		return b, nil
	case "integer", "number":
		var f float64
		if json.Unmarshal(raw, &f) != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return fail("a number")
		}
		if p.Type == "integer" && f != math.Trunc(f) {
			return fail("a whole number")
		}
		if (p.Min != nil && f < *p.Min) || (p.Max != nil && f > *p.Max) {
			return fail("in the range " + bounds(p))
		}
		if p.Type == "integer" {
			return int64(f), nil
		}
		return f, nil
	}
	return fail("a known type")
}

func bounds(p protocol.Param) string {
	lo, hi := "-∞", "∞"
	if p.Min != nil {
		lo = strconv.FormatFloat(*p.Min, 'f', -1, 64)
	}
	if p.Max != nil {
		hi = strconv.FormatFloat(*p.Max, 'f', -1, 64)
	}
	return lo + " to " + hi
}

// extras returns the values of the declared params for a request: what the
// request set, else the default. A field that is neither standard nor
// declared is an error.
func (a *Adapter) extras(body map[string]json.RawMessage, std map[string]bool) (map[string]any, error) {
	vals := map[string]any{}
	declared := map[string]protocol.Param{}
	for _, p := range a.cfg.Params {
		declared[p.Name] = p
	}
	names := make([]string, 0, len(body))
	for k := range body {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		if std[k] {
			continue
		}
		p, ok := declared[k]
		if !ok {
			return nil, fmt.Errorf("unknown parameter %q", k)
		}
		v, err := coerce(p, body[k])
		if err != nil {
			return nil, err
		}
		vals[k] = v
	}
	for _, p := range a.cfg.Params {
		if _, ok := vals[p.Name]; ok {
			continue
		}
		if p.Required {
			return nil, fmt.Errorf("%s is required", p.Name)
		}
		v, _ := coerce(p, p.Default)
		vals[p.Name] = v
	}
	return vals, nil
}

// fillString replaces every {{name}} in t, in one pass, with the string or
// number value of name; unknown names and other types are left as they are.
func fillString(t string, vals map[string]any) string {
	return placeholderRe.ReplaceAllStringFunc(t, func(m string) string {
		name := placeholderRe.FindStringSubmatch(m)[1]
		switch v := vals[name].(type) {
		case string:
			return v
		case int, int64, float64:
			b, _ := json.Marshal(v)
			return string(b)
		}
		return m
	})
}
