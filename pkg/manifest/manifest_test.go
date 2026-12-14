package manifest

import (
	"math"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	m := Manifest{Node: "example-node-01", Models: []Model{{ID: "mock/echo-1", Slots: 2}}}
	if err := Save(path, m); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, m) {
		t.Fatalf("got %+v, want %+v", got, m)
	}
	if err := Save(path, Manifest{Node: "example-node-01"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("Load accepted a manifest with no slots")
	}
}

func TestValidate(t *testing.T) {
	ok := Manifest{Node: "example-node-01", Tiers: []string{"interactive"},
		Models: []Model{{ID: "mock/echo-1", Slots: 4, InteractiveReserve: 1}}}
	if ps := Validate(ok); len(ps) != 0 {
		t.Fatalf("valid manifest: %v", ps)
	}
	bad := Manifest{Tiers: []string{"fast"}, Price: &Price{PerMtokIn: -1},
		Models: []Model{
			{ID: "a", Slots: 1, InteractiveReserve: 2, Modality: "audio"},
			{ID: "a", CachedPrompts: []CachedPrompt{{Name: "p", SHA256: "xyz"}}},
		}}
	var fields []string
	for _, p := range Validate(bad) {
		fields = append(fields, p.Field)
	}
	want := []string{"node", "tiers[0]", "price", "models[0].interactive_reserve", "models[0].modality",
		"models[1].id", "models[1].slots", "models[1].cached_prompts[0].sha256"}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("problems in %v, want %v", fields, want)
	}
}

func TestValidatePipeline(t *testing.T) {
	m := func(p *Pipeline) Manifest {
		return Manifest{Node: "example-node-01", Models: []Model{{ID: "mock/echo-1", Slots: 1, Pipeline: p}}}
	}
	for _, p := range []*Pipeline{
		{Layers: 48},
		{Layers: 48, Hops: []Hop{{Peer: "mac-a", Lo: 0, Hi: 24}, {Peer: "mac-b", Lo: 24, Hi: 48}}},
	} {
		if ps := Validate(m(p)); len(ps) != 0 {
			t.Fatalf("%+v: %v", p, ps)
		}
	}
	for p, field := range map[*Pipeline]string{
		{}: "models[0].pipeline.layers",
		{Layers: 48, Hops: []Hop{{Lo: 0, Hi: 24}, {Lo: 20, Hi: 48}}}: "models[0].pipeline.hops[1]",
		{Layers: 48, Hops: []Hop{{Lo: 0, Hi: 50}}}:                   "models[0].pipeline.hops[0]",
		{Layers: 48, Hops: []Hop{{Lo: 0, Hi: 24}}}:                   "models[0].pipeline.hops",
	} {
		ps := Validate(m(p))
		if len(ps) != 1 || ps[0].Field != field {
			t.Fatalf("%+v: problems %v, want one in %s", p, ps, field)
		}
	}
}

func TestValidateImageAndParams(t *testing.T) {
	lo, hi := 1.0, 50.0
	ok := Manifest{Node: "example-node-01", Models: []Model{{
		ID: "example/video-1", Slots: 1, Modality: "video", Inputs: []string{"image"},
		Price: &Price{PerVideoSecond: 0.05},
		Params: []Param{
			{Name: "steps", Type: "integer", Min: &lo, Max: &hi},
			{Name: "negative_prompt", Type: "string"},
			{Name: "style", Type: "string", Enum: []string{"film", "anime"}},
		}}, {ID: "example/image-1", Slots: 1, Modality: "image", Price: &Price{PerImage: 0.02}}}}
	if ps := Validate(ok); len(ps) != 0 {
		t.Fatalf("valid manifest: %v", ps)
	}
	bad := Manifest{Node: "example-node-01", Models: []Model{{
		ID: "a", Slots: 1, Inputs: []string{"audio"}, Price: &Price{PerImage: -1},
		Params: []Param{
			{Name: "size", Type: "string"},
			{Name: "Steps", Type: "integer"},
			{Name: "x", Type: "float"},
			{Name: "y", Type: "integer", Enum: []string{"a"}},
			{Name: "x", Type: "string", Min: &lo},
		}}}}
	var fields []string
	for _, p := range Validate(bad) {
		fields = append(fields, p.Field)
	}
	want := []string{"models[0].inputs[0]", "models[0].params[0].name", "models[0].params[1].name",
		"models[0].params[2].type", "models[0].params[3].enum", "models[0].params[4].name", "models[0].params[4]", "models[0].price"}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("problems in %v, want %v", fields, want)
	}
}

func TestValidateLora(t *testing.T) {
	lora := &Lora{Base: "example-image-1", Slots: 2, MaxBytes: 1 << 30, CacheBytes: 8 << 30, PriceExtra: &Price{PerImage: 0.002}}
	ok := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/image-1", Slots: 1, Modality: "image", Lora: lora}}}
	if ps := Validate(ok); len(ps) != 0 {
		t.Fatalf("valid manifest: %v", ps)
	}
	text := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/chat-1", Slots: 1, Lora: lora}}}
	if ps := Validate(text); len(ps) != 1 || ps[0].Field != "models[0].lora" {
		t.Fatalf("a text model offering loras: %v", ps)
	}
	bad := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/image-1", Slots: 1, Modality: "image",
		Lora: &Lora{Base: "", Slots: 9, MaxBytes: 0, CacheBytes: 0, PriceExtra: &Price{PerImage: -1}}}}}
	if ps := Validate(bad); len(ps) != 2 {
		t.Fatalf("a bad lora block and price: %v", ps)
	}
	withMatch := *lora
	withMatch.Match = &LoraMatch{KeyContainsAny: []string{"transformer_blocks"}, Dims: []int64{2048}}
	good := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/image-1", Slots: 1, Modality: "image", Lora: &withMatch}}}
	if ps := Validate(good); len(ps) != 0 {
		t.Fatalf("valid lora.match: %v", ps)
	}
	withMatch.Match = &LoraMatch{Dims: []int64{0}}
	if ps := Validate(good); len(ps) != 1 {
		t.Fatalf("bad lora.match: %v", ps)
	}
	param := []Param{{Name: "loras", Type: "string", Default: []byte(`"x"`)}}
	clash := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/image-1", Slots: 1, Modality: "image", Lora: lora, Params: param}}}
	if ps := Validate(clash); len(ps) != 1 {
		t.Fatalf("a param named loras on a model with lora: %v", ps)
	}
	// Without lora the name stays free, as before.
	free := Manifest{Node: "example-node-01", Models: []Model{{ID: "example/image-1", Slots: 1, Modality: "image", Params: param}}}
	if ps := Validate(free); len(ps) != 0 {
		t.Fatalf("a param named loras on a model without lora: %v", ps)
	}
}

func TestValidateVideoPriceBySize(t *testing.T) {
	m := func(p *Price) Manifest {
		return Manifest{Node: "example-node-01", Models: []Model{{ID: "example/video-1", Slots: 1, Modality: "video", Price: p}}}
	}
	ok := m(&Price{PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"832x480": 0.04, "1280x720": 0.08},
		Batch: &Price{PerVideoSecond: 0.05, PerVideoSecondBySize: map[string]float64{"832x480": 0.02}}})
	if ps := Validate(ok); len(ps) != 0 {
		t.Fatalf("valid map: %v", ps)
	}
	for name, p := range map[string]*Price{
		"no default rate": {PerVideoSecondBySize: map[string]float64{"832x480": 0.04}},
		"bad key":         {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"720p": 0.04}},
		"uppercase x":     {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"832X480": 0.04}},
		"zero side":       {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"0x480": 0.04}},
		"leading zero":    {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"0832x480": 0.04}},
		"negative":        {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"832x480": -1}},
		"nan":             {PerVideoSecond: 0.08, PerVideoSecondBySize: map[string]float64{"832x480": math.NaN()}},
		"bad batch map":   {PerVideoSecond: 0.08, Batch: &Price{PerVideoSecondBySize: map[string]float64{"832x480": 0.04}}},
	} {
		if ps := Validate(m(p)); len(ps) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}
