package protocol_test

import (
	"testing"

	"github.com/podtorrent/podtorrent-agent/internal/protocol"
)

func TestAllowed(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/v1/chat/completions", true},
		{"POST", "/v1/videos", true},
		{"POST", "/v1/videos/video_abc/remix", true},
		{"POST", "/v1/images/generations", true},
		{"POST", "/v1/images/edits", true},
		{"POST", "/v1/images/variations", false},
		{"POST", "/v1/embeddings", false},
		{"POST", "/v1/videos/../remix", false},
		{"POST", "/v1/videos/a/b/remix", false},
		{"POST", "/v1/videos?x=1", false},
		{"GET", "/v1/videos", true},
		{"GET", "/v1/videos?limit=5&after=video_abc&order=desc", true},
		{"GET", "/v1/videos?limit=5;rm", false},
		{"GET", "/v1/videos/video_abc", true},
		{"GET", "/v1/videos/video_abc?x=1", false},
		{"GET", "/v1/videos/video_abc/content", true},
		{"GET", "/v1/videos/video_abc/content?variant=thumbnail", true},
		{"GET", "/v1/videos/video_abc/other", false},
		{"GET", "/v1/videos/../state", false},
		{"GET", "/state", false},
		{"DELETE", "/v1/videos/video_abc", true},
		{"DELETE", "/v1/videos/video_abc/content", false},
		{"DELETE", "/v1/videos", false},
		{"DELETE", "/v1/chat/completions", false},
		{"PUT", "/v1/videos", false},
	} {
		if got := protocol.Allowed(c.method, c.path); got != c.want {
			t.Errorf("Allowed(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

func TestJobHelpers(t *testing.T) {
	if !protocol.StartsVideoJob("POST", "/v1/videos") || !protocol.StartsVideoJob("POST", "/v1/videos/video_a/remix") ||
		protocol.StartsVideoJob("GET", "/v1/videos") || protocol.StartsVideoJob("POST", "/v1/images/generations") {
		t.Error("StartsVideoJob")
	}
	if !protocol.IsImage("POST", "/v1/images/edits") || protocol.IsImage("GET", "/v1/images/edits") {
		t.Error("IsImage")
	}
	if got := protocol.VideoJobID("/v1/videos/video_a/content?variant=thumbnail"); got != "video_a" {
		t.Errorf("VideoJobID = %q", got)
	}
}

func TestReceiptImagesCompared(t *testing.T) {
	a := protocol.Receipt{ID: "x", Images: protocol.Int(2)}
	b := protocol.Receipt{ID: "x", Images: protocol.Int(3)}
	if a.SameCounts(b) || !a.SameCounts(a) {
		t.Error("image counts are not compared")
	}
}
