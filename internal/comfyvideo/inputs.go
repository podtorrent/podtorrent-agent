package comfyvideo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// maxInputBytes is the default limit for one reference image or mask.
const maxInputBytes = 20 << 20

// refImage is a reference image or mask from a request, held in memory only
// until it is uploaded to ComfyUI.
type refImage struct {
	data []byte
	ext  string // ".png", ".jpg" or ".webp"
}

var imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}

// decodeRef reads one image from a request field. The node never fetches a
// URL: images come inline as a data: URL, either as a string or as OpenAI's
// {"image_url": "data:..."} object. (The network turns http(s) URLs into data
// URLs before it sends the request.)
func decodeRef(raw json.RawMessage, limit int) (refImage, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		var obj struct {
			ImageURL string `json:"image_url"`
			FileID   string `json:"file_id"`
		}
		if json.Unmarshal(raw, &obj) != nil || (obj.ImageURL == "" && obj.FileID == "") {
			return refImage{}, errors.New("must be a data: URL, or an object with image_url")
		}
		if obj.FileID != "" {
			return refImage{}, errors.New("file_id is not supported; send the image inline")
		}
		s = obj.ImageURL
	}
	head, b64, ok := strings.Cut(s, ",")
	if !ok || !strings.HasPrefix(head, "data:") || !strings.HasSuffix(head, ";base64") {
		return refImage{}, errors.New("must be a base64 data: URL (this node fetches no URLs)")
	}
	if base64.StdEncoding.DecodedLen(len(b64)) > limit+3 {
		return refImage{}, fmt.Errorf("is larger than %d MB", limit>>20)
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return refImage{}, errors.New("is not valid base64")
	}
	if len(data) == 0 || len(data) > limit {
		return refImage{}, fmt.Errorf("must be from 1 byte to %d MB", limit>>20)
	}
	ext, ok := imageTypes[strings.SplitN(httpDetect(data), ";", 2)[0]]
	if !ok {
		return refImage{}, errors.New("must be a PNG, JPEG or WebP image")
	}
	return refImage{data: data, ext: ext}, nil
}

func httpDetect(b []byte) string { return http.DetectContentType(b) }

// refList reads a field that is one image or a list of them.
func refList(raw json.RawMessage, limit, max int) ([]refImage, error) {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		list = []json.RawMessage{raw}
	}
	if len(list) == 0 || len(list) > max {
		return nil, fmt.Errorf("takes 1 to %d images", max)
	}
	out := make([]refImage, 0, len(list))
	for _, r := range list {
		img, err := decodeRef(r, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, nil
}

// upload puts an image into ComfyUI's input folder under a random name and
// returns the name a LoadImage node takes.
func (a *Adapter) upload(ctx context.Context, img refImage) (string, error) {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	name := "podtorrent-" + hex.EncodeToString(b) + img.ext
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("image", name)
	_, _ = fw.Write(img.data)
	_ = mw.WriteField("type", "input")
	_ = mw.WriteField("overwrite", "false")
	_ = mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ComfyURL+"/upload/image", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("POST /upload/image: %s", resp.Status)
	}
	var out struct {
		Name      string `json:"name"`
		Subfolder string `json:"subfolder"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || out.Name == "" {
		return "", errors.New("ComfyUI sent no name for the upload")
	}
	if out.Subfolder != "" {
		return out.Subfolder + "/" + out.Name, nil
	}
	return out.Name, nil
}

// removeInputs deletes uploaded reference images from ComfyUI's input folder,
// when InputDir is set. Reference images are the client's content, so they do
// not outlive their job.
func (a *Adapter) removeInputs(names []string) {
	if a.cfg.InputDir == "" {
		return
	}
	root, _ := filepath.Abs(a.cfg.InputDir)
	for _, n := range names {
		f, _ := filepath.Abs(filepath.Join(root, filepath.FromSlash(n)))
		if rel, err := filepath.Rel(root, f); err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.cfg.Log.Warn("delete reference image", "err", err)
		}
	}
}
