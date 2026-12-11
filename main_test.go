package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gen2brain/avif"
	"github.com/gen2brain/webp"
	xdraw "golang.org/x/image/draw"
)

func pngImage(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setup(t *testing.T) (*server, string, http.Handler) {
	t.Helper()
	data := t.TempDir()
	s, err := newServer(data, defaultThumbnailCacheLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.images.Close(); s.data.Close() })
	return s, filepath.Join(data, "images"), s.routes()
}

func form(t *testing.T, filename string, raw []byte, extras bool) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	f, err := w.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(raw); err != nil {
		t.Fatal(err)
	}
	if extras {
		if err := w.WriteField("source_url", "https://example.com"); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	return &body, w.FormDataContentType()
}

func post(t *testing.T, h http.Handler, filename string, raw []byte, extras bool) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := form(t, filename, raw, extras)
	r := httptest.NewRequest("POST", "/api/posts", body)
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestUploadAndDirectDrop(t *testing.T) {
	_, images, h := setup(t)
	wantCSP := strings.Join([]string{
		"default-src 'self'",
		"connect-src 'self' " + twitterImageOrigin,
		"base-uri 'none'",
		"object-src 'none'",
		"frame-ancestors 'none'",
	}, "; ")
	if w := get(t, h, "/"); w.Header().Get("Content-Security-Policy") != wantCSP {
		t.Fatalf("gallery CSP: %q, want %q", w.Header().Get("Content-Security-Policy"), wantCSP)
	}
	raw := pngImage(t)
	w := post(t, h, "valid.png", raw, false)
	if w.Code != 201 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	var uploaded struct {
		Item item `json:"item"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.Item.Name == "valid.png" || uploaded.Item.Width != 2 || uploaded.Item.Height != 3 || uploaded.Item.URL == "" {
		t.Fatalf("unexpected upload metadata: %+v", uploaded.Item)
	}
	if w := get(t, h, uploaded.Item.URL); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), raw) {
		t.Fatalf("uploaded image not served: %d", w.Code)
	}
	if w := get(t, h, "/health"); w.Code != 200 {
		t.Fatalf("storage health: %d", w.Code)
	}
	manual := filepath.Join(images, "my photo.png")
	if err := os.WriteFile(manual, raw, 0600); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(time.Hour)
	if err := os.Chtimes(manual, newer, newer); err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Items []item `json:"items"`
	}
	result := get(t, h, "/api/posts")
	if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &listing) != nil {
		t.Fatalf("listing: %d %s", result.Code, result.Body.String())
	}
	if len(listing.Items) != 2 || listing.Items[0].Name != "my photo.png" || listing.Items[1].Name != uploaded.Item.Name || listing.Items[0].URL != "/images/my%20photo.png" || listing.Items[0].Format != "png" {
		t.Fatalf("direct drop/order: %+v", listing.Items)
	}
	if thumb := get(t, h, "/thumbs/my%20photo.png"); thumb.Code != 200 || thumb.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("escaped thumbnail: %d", thumb.Code)
	}
	if w := get(t, h, "/posts/my%20photo.png"); w.Code != 200 || !strings.Contains(w.Body.String(), "id=\"back\"") {
		t.Fatalf("detail/back: %d", w.Code)
	}
	if w := get(t, h, "/manifest.json"); w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), `"display": "standalone"`) {
		t.Fatalf("home screen manifest: %d", w.Code)
	}
	if w := get(t, h, "/icon.png"); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("home screen icon: %d", w.Code)
	}
	if w := get(t, h, "/"); w.Code != 200 || !strings.Contains(w.Body.String(), `rel="apple-touch-icon" sizes="180x180" href="/apple-touch-icon.png"`) {
		t.Fatalf("Apple touch icon link: %d", w.Code)
	}
	w = get(t, h, "/apple-touch-icon.png")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("Apple touch icon: %d", w.Code)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(w.Body.Bytes())); err != nil || config.Width != 180 || config.Height != 180 {
		t.Fatalf("invalid Apple touch icon size: %+v, %v", config, err)
	}
}

func TestListRefreshesChangedFiles(t *testing.T) {
	_, images, h := setup(t)
	name := filepath.Join(images, "changed.png")
	if err := os.WriteFile(name, pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	list := func() []item {
		t.Helper()
		var result struct {
			Items []item `json:"items"`
		}
		response := get(t, h, "/api/posts")
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil {
			t.Fatalf("list: %d %s", response.Code, response.Body.String())
		}
		return result.Items
	}
	if items := list(); len(items) != 1 || items[0].Width != 2 {
		t.Fatalf("initial: %+v", items)
	}
	if items := list(); len(items) != 1 || items[0].Width != 2 {
		t.Fatalf("cached: %+v", items)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 1))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(name, changed, changed); err != nil {
		t.Fatal(err)
	}
	if items := list(); len(items) != 1 || items[0].Width != 4 || items[0].Height != 1 {
		t.Fatalf("modified: %+v", items)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if items := list(); len(items) != 0 {
		t.Fatalf("removed: %+v", items)
	}
}

func TestListCaching(t *testing.T) {
	_, images, h := setup(t)
	if err := os.WriteFile(filepath.Join(images, "listed.png"), pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	plain := get(t, h, "/api/posts")
	etag := plain.Header().Get("ETag")
	if plain.Code != http.StatusOK || etag == "" || plain.Header().Get("Cache-Control") != "no-cache" || plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("listing headers: %d %v", plain.Code, plain.Header())
	}
	var listing struct {
		Items []item `json:"items"`
	}
	if err := json.Unmarshal(plain.Body.Bytes(), &listing); err != nil || len(listing.Items) != 1 {
		t.Fatalf("listing: %d %v", len(listing.Items), err)
	}
	fetch := func(withRequest func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/posts", nil)
		withRequest(r)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	conditional := fetch(func(r *http.Request) { r.Header.Set("If-None-Match", etag) })
	if conditional.Code != http.StatusNotModified || conditional.Body.Len() != 0 {
		t.Fatalf("conditional listing: %d %d", conditional.Code, conditional.Body.Len())
	}
	compressed := fetch(func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") })
	if compressed.Code != http.StatusOK || compressed.Header().Get("Content-Encoding") != "gzip" || compressed.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("compressed listing: %d %v", compressed.Code, compressed.Header())
	}
	reader, err := gzip.NewReader(compressed.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(decoded, plain.Body.Bytes()) {
		t.Fatalf("compressed listing differs: %v", err)
	}
	refused := fetch(func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip;q=0") })
	if refused.Code != http.StatusOK || refused.Header().Get("Content-Encoding") != "" {
		t.Fatalf("gzip refused but encoded: %d %v", refused.Code, refused.Header())
	}
	post(t, h, "second.png", pngImage(t), false)
	if updated := get(t, h, "/api/posts"); updated.Header().Get("ETag") == etag {
		t.Fatal("stale listing ETag")
	}
}

func TestDedupe(t *testing.T) {
	s, images, h := setup(t)
	raw := pngImage(t)
	for _, name := range []string{"first.png", "duplicate.png", ".upload-in-progress"} {
		if err := os.WriteFile(filepath.Join(images, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("first.png", filepath.Join(images, "alias.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(images, "invalid.txt"), []byte("not an image"), 0600); err != nil {
		t.Fatal(err)
	}
	response := post(t, h, "again.png", raw, false)
	if response.Code != 201 {
		t.Fatalf("upload: %d", response.Code)
	}
	var uploaded struct {
		Item item `json:"item"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	unique, err := os.ReadFile(filepath.Join("testdata", "source.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(images, "unique.jpg"), unique, 0600); err != nil {
		t.Fatal(err)
	}
	removed, err := dedupe(s.images, s.data)
	if err != nil || removed != 2 {
		t.Fatalf("dedupe: removed=%d err=%v", removed, err)
	}
	for _, name := range []string{".upload-in-progress", "alias.png", "invalid.txt", "unique.jpg"} {
		if _, err := os.Lstat(filepath.Join(images, name)); err != nil {
			t.Fatalf("removed %s: %v", name, err)
		}
	}
	kept := 0
	for _, name := range []string{"first.png", "duplicate.png", uploaded.Item.Name} {
		if _, err := os.Lstat(filepath.Join(images, name)); err == nil {
			kept++
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if kept != 1 {
		t.Fatalf("retained %d copies, want 1", kept)
	}
	if removed, err := dedupe(s.images, s.data); err != nil || removed != 0 {
		t.Fatalf("second pass: removed=%d err=%v", removed, err)
	}
}

func TestSimilarDedupe(t *testing.T) {
	t.Setenv(similarDedupeSetting, "true")
	s, images, _ := setup(t)
	original := image.NewNRGBA(image.Rect(0, 0, 117, 208))
	for y := range original.Bounds().Dy() {
		for x := range original.Bounds().Dx() {
			original.SetNRGBA(x, y, color.NRGBA{R: uint8(x*7 + y*3), G: uint8(x*2 + y*5), B: uint8(x*11 + y), A: 255})
		}
	}
	var jpegBytes, pngBytes, resizedBytes, differentBytes bytes.Buffer
	if err := jpeg.Encode(&jpegBytes, original, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	converted, err := jpeg.Decode(bytes.NewReader(jpegBytes.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&pngBytes, converted); err != nil {
		t.Fatal(err)
	}
	resized := image.NewNRGBA(image.Rect(0, 0, 115, 204))
	xdraw.ApproxBiLinear.Scale(resized, resized.Bounds(), converted, converted.Bounds(), xdraw.Src, nil)
	if err := png.Encode(&resizedBytes, resized); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&differentBytes, image.NewNRGBA(image.Rect(0, 0, 117, 208))); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"a.jpg":         jpegBytes.Bytes(),
		"b.png":         pngBytes.Bytes(),
		"different.png": differentBytes.Bytes(),
		"resized.png":   resizedBytes.Bytes(),
	} {
		if err := os.WriteFile(filepath.Join(images, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := lockTags(s.data)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveTags(map[string][]string{"a.jpg": {"original"}, "b.png": {"converted"}}); err != nil {
		lock.Close()
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	removed, err := dedupe(s.images, s.data)
	if err != nil || removed != 2 {
		t.Fatalf("similar dedupe: removed=%d err=%v", removed, err)
	}
	entries, err := os.ReadDir(images)
	if err != nil || len(entries) != 2 || entries[0].Name() != "b.png" || entries[1].Name() != "different.png" {
		t.Fatalf("unexpected survivors: %v %v", entries, err)
	}
	tags, err := readTags(s.data)
	if err != nil || len(tags) != 1 || len(tags["b.png"]) != 2 {
		t.Fatalf("similar tags were not merged: %+v %v", tags, err)
	}
}

func TestDuplicatePreference(t *testing.T) {
	dir := t.TempDir()
	stat := func(name string, modified time.Time) os.FileInfo {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	old := stat("old", time.Unix(1000, 0))
	new := stat("new", time.Unix(2000, 0))
	for i, format := range []string{"png", "avif", "webp", "jpeg", "gif"} {
		if got := formatPriority(format); got != 5-i {
			t.Fatalf("formatPriority(%q) = %d", format, got)
		}
	}
	for _, tc := range []struct {
		name        string
		left, right duplicate
	}{
		{"pixels", duplicate{name: "z", format: "gif", width: 101, height: 100, stat: new}, duplicate{name: "a", format: "png", width: 100, height: 100, stat: old}},
		{"format", duplicate{name: "z", format: "png", width: 100, height: 100, stat: new}, duplicate{name: "a", format: "avif", width: 100, height: 100, stat: old}},
		{"oldest", duplicate{name: "z", format: "png", width: 100, height: 100, stat: old}, duplicate{name: "a", format: "png", width: 100, height: 100, stat: new}},
		{"filename", duplicate{name: "a", format: "png", width: 100, height: 100, stat: old}, duplicate{name: "z", format: "png", width: 100, height: 100, stat: old}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !preferDuplicate(tc.left, tc.right) || preferDuplicate(tc.right, tc.left) {
				t.Fatalf("unexpected order: %+v %+v", tc.left, tc.right)
			}
		})
	}
}

func TestSimilarDedupeSkipsAnimationCapableFormats(t *testing.T) {
	t.Setenv(similarDedupeSetting, "true")
	s, images, _ := setup(t)
	for _, name := range []string{"source.png", "source.gif", "source.webp", "source.avif", "two.gif", "two.webp", "two.avif"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := dedupe(s.images, s.data); err != nil || removed != 0 {
		t.Fatalf("animation dedupe: removed=%d err=%v", removed, err)
	}
}

func TestDedupeConfig(t *testing.T) {
	settings := []string{similarDedupeSetting, pHashDistanceSetting, dHashDistanceSetting, ssimSetting}
	for _, setting := range settings {
		t.Setenv(setting, "restore")
		if err := os.Unsetenv(setting); err != nil {
			t.Fatal(err)
		}
	}
	config, err := dedupeConfigFromEnv()
	if err != nil || config.similar || config.pHashMaxDistance != 4 || config.dHashMaxDistance != 4 || config.ssimMin != 0.90 {
		t.Fatalf("defaults: %+v %v", config, err)
	}
	t.Setenv(similarDedupeSetting, "true")
	t.Setenv(pHashDistanceSetting, "2")
	t.Setenv(dHashDistanceSetting, "3")
	t.Setenv(ssimSetting, "0.95")
	config, err = dedupeConfigFromEnv()
	if err != nil || !config.similar || config.pHashMaxDistance != 2 || config.dHashMaxDistance != 3 || config.ssimMin != 0.95 {
		t.Fatalf("configured: %+v %v", config, err)
	}
	for setting, invalid := range map[string]string{
		similarDedupeSetting: "sometimes",
		pHashDistanceSetting: "65",
		dHashDistanceSetting: "-1",
		ssimSetting:          "NaN",
	} {
		t.Run(setting, func(t *testing.T) {
			t.Setenv(setting, invalid)
			if _, err := dedupeConfigFromEnv(); err == nil {
				t.Fatal("invalid setting accepted")
			}
		})
	}
}

func TestExtensionlessShortcutUpload(t *testing.T) {
	for _, tc := range []struct {
		fixture, ext, mime string
		width, height      int
	}{
		{"source.jpg", ".jpg", "image/jpeg", 4, 2},
		{"source.avif", ".avif", "image/avif", 4, 2},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			_, images, h := setup(t)
			raw, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			for _, bad := range []struct {
				name string
				want int
			}{
				{"../Image", 400}, {"", 400},
			} {
				if response := post(t, h, bad.name, raw, false); response.Code != bad.want {
					t.Fatalf("unsafe filename %q: %d, want %d", bad.name, response.Code, bad.want)
				}
			}
			response := post(t, h, "Image", raw, false)
			if response.Code != 201 {
				t.Fatalf("extensionless upload: %d %s", response.Code, response.Body.String())
			}
			var reply struct {
				Item item `json:"item"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(reply.Item.Name, tc.ext) || reply.Item.Width != tc.width || reply.Item.Height != tc.height {
				t.Fatalf("saved name/dimensions: %+v", reply.Item)
			}
			original := get(t, h, reply.Item.URL)
			if original.Code != 200 || original.Header().Get("Content-Type") != tc.mime || !bytes.Equal(original.Body.Bytes(), raw) {
				t.Fatalf("original bytes/MIME: %d %s", original.Code, original.Header().Get("Content-Type"))
			}
			entries, err := os.ReadDir(images)
			if err != nil || len(entries) != 1 || entries[0].Name() != reply.Item.Name {
				t.Fatalf("unexpected persisted files: %v %v", entries, err)
			}
		})
	}
}

func TestFormats(t *testing.T) {
	for _, tc := range []struct {
		file   string
		width  int
		height int
		mime   string
	}{
		{"source.jpg", 4, 2, "image/jpeg"},
		{"source.png", 4, 2, "image/png"},
		{"source.gif", 4, 2, "image/gif"},
		{"source.webp", 4, 2, "image/webp"},
		{"source.avif", 4, 2, "image/avif"},
		{"two.gif", 4, 2, "image/gif"},
		{"two.webp", 4, 2, "image/webp"},
		{"two.avif", 4, 2, "image/avif"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			_, images, h := setup(t)
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			uploaded := post(t, h, tc.file, raw, false)
			if uploaded.Code != 201 {
				t.Fatalf("upload: %d %s", uploaded.Code, uploaded.Body.String())
			}
			var reply struct {
				Item item `json:"item"`
			}
			if err := json.Unmarshal(uploaded.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if reply.Item.Width != tc.width || reply.Item.Height != tc.height || reply.Item.Format != strings.TrimPrefix(tc.mime, "image/") {
				t.Fatalf("uploaded dimensions: %dx%d, want %dx%d", reply.Item.Width, reply.Item.Height, tc.width, tc.height)
			}
			if result := get(t, h, reply.Item.URL); result.Code != 200 || result.Header().Get("Content-Type") != tc.mime || !bytes.Equal(result.Body.Bytes(), raw) {
				t.Fatalf("uploaded original: %d, %s", result.Code, result.Header().Get("Content-Type"))
			}
			if err := os.WriteFile(filepath.Join(images, tc.file), raw, 0600); err != nil {
				t.Fatal(err)
			}
			var listing struct {
				Items []item `json:"items"`
			}
			if err := json.Unmarshal(get(t, h, "/api/posts").Body.Bytes(), &listing); err != nil {
				t.Fatal(err)
			}
			if len(listing.Items) != 2 {
				t.Fatalf("direct drop omitted: %+v", listing.Items)
			}
			if result := get(t, h, "/images/"+tc.file); result.Code != 200 || result.Header().Get("Content-Type") != tc.mime || !bytes.Equal(result.Body.Bytes(), raw) {
				t.Fatalf("direct original: %d, %s", result.Code, result.Header().Get("Content-Type"))
			}
			if result := get(t, h, "/posts/"+tc.file); result.Code != 200 {
				t.Fatalf("detail: %d", result.Code)
			}
		})
	}
}

func TestUploadRejectsBrokenFormats(t *testing.T) {
	_, _, h := setup(t)
	for _, file := range []string{"source.jpg", "source.png", "source.gif", "source.webp", "source.avif"} {
		t.Run(file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", file))
			if err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string][]byte{
				"broken-" + file: raw[:len(raw)/2],
				"fake-" + file:   []byte("GIF89a"),
			} {
				if result := post(t, h, name, content, false); result.Code != 422 {
					t.Fatalf("invalid upload %s accepted: %d", name, result.Code)
				}
			}
		})
	}
}

func TestPreviewPreservesOriginals(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mime          string
		width, height int
	}{
		{"source.avif", "image/avif", 4, 2},
		{"two.avif", "image/avif", 4, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, images, h := setup(t)
			raw, err := os.ReadFile(filepath.Join("testdata", tc.name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(images, tc.name), raw, 0600); err != nil {
				t.Fatal(err)
			}
			upload := post(t, h, tc.name, raw, false)
			if upload.Code != 201 {
				t.Fatalf("upload: %d", upload.Code)
			}
			var response struct {
				Item item `json:"item"`
			}
			if err := json.Unmarshal(upload.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			for _, original := range []string{"/images/" + tc.name, response.Item.URL} {
				native := get(t, h, original)
				if native.Code != 200 || native.Header().Get("Content-Type") != tc.mime || !bytes.Equal(native.Body.Bytes(), raw) {
					t.Fatalf("original changed: %s, %d %s", original, native.Code, native.Header().Get("Content-Type"))
				}
				preview := get(t, h, strings.Replace(original, "/images/", "/preview/", 1))
				if preview.Code != 200 || preview.Header().Get("Content-Type") != "image/jpeg" || preview.Header().Get("X-Content-Type-Options") != "nosniff" || preview.Header().Get("Content-Security-Policy") != "sandbox" {
					t.Fatalf("preview headers: %s, %d %s", original, preview.Code, preview.Header().Get("Content-Type"))
				}
				decoded, err := jpeg.Decode(bytes.NewReader(preview.Body.Bytes()))
				if err != nil || decoded.Bounds().Dx() != tc.width || decoded.Bounds().Dy() != tc.height {
					t.Fatalf("preview decode: %s, %v", original, err)
				}
			}
			entries, err := os.ReadDir(images)
			if err != nil || len(entries) != 2 {
				t.Fatalf("preview persisted derivative: %d %v", len(entries), err)
			}
		})
	}
	_, images, h := setup(t)
	for _, file := range []string{"source.jpg", "source.png", "two.gif", "two.webp"} {
		raw, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, file), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if response := get(t, h, "/preview/"+file); response.Code != 404 {
			t.Fatalf("unnecessary re-encoding: %s, %d", file, response.Code)
		}
	}
}

func TestThumbnailsPreserveOriginals(t *testing.T) {
	_, images, h := setup(t)
	for _, name := range []string{"source.jpg", "source.png", "two.gif", "two.webp", "source.avif"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(name, ".jpg") && !strings.HasSuffix(name, ".png") {
			if result := get(t, h, "/thumbs/"+name); result.Code != 404 {
				t.Fatalf("animated format was flattened: %s, %d", name, result.Code)
			}
			continue
		}
		for range 2 {
			response := get(t, h, "/thumbs/"+name)
			if response.Code != 200 || response.Header().Get("Content-Type") != "image/webp" || response.Header().Get("Cache-Control") != "private, max-age=604800" || response.Header().Get("Content-Security-Policy") != "sandbox" {
				t.Fatalf("%s: thumbnail headers: %d %v", name, response.Code, response.Header())
			}
			config, err := webp.DecodeConfig(bytes.NewReader(response.Body.Bytes()))
			if err != nil || config.Width != 4 || config.Height != 2 {
				t.Fatalf("%s: invalid thumbnail: %+v %v", name, config, err)
			}
		}
		if response := get(t, h, "/images/"+name); !bytes.Equal(response.Body.Bytes(), raw) {
			t.Fatalf("%s: original changed", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "two.webp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(images, "misnamed.jpg"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if result := get(t, h, "/thumbs/misnamed.jpg"); result.Code != 404 {
		t.Fatalf("misnamed animation flattened: %d", result.Code)
	}
	var listing struct {
		Items []item `json:"items"`
	}
	if err := json.Unmarshal(get(t, h, "/api/posts").Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range listing.Items {
		if entry.Name == "misnamed.jpg" {
			if entry.Format != "webp" {
				t.Fatalf("format inferred from filename: %s", entry.Format)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("misnamed image missing from gallery")
	}
	if entries, err := os.ReadDir(filepath.Dir(images)); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected persisted thumbnails: %d %v", len(entries), err)
	}
}

func TestDerivedImageCaching(t *testing.T) {
	_, images, h := setup(t)
	path := filepath.Join(images, "cached.png")
	if err := os.WriteFile(path, pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	thumbnail := get(t, h, "/thumbs/cached.png")
	etag := thumbnail.Header().Get("ETag")
	if thumbnail.Code != http.StatusOK || etag == "" || thumbnail.Header().Get("Cache-Control") != "private, max-age=604800" {
		t.Fatalf("thumbnail headers: %d %v", thumbnail.Code, thumbnail.Header())
	}
	r := httptest.NewRequest("GET", "/thumbs/cached.png", nil)
	r.Header.Set("If-None-Match", etag)
	revalidated := httptest.NewRecorder()
	h.ServeHTTP(revalidated, r)
	if revalidated.Code != http.StatusNotModified || revalidated.Body.Len() != 0 {
		t.Fatalf("conditional thumbnail: %d %d", revalidated.Code, revalidated.Body.Len())
	}
	original := get(t, h, "/images/cached.png")
	if original.Code != http.StatusOK || original.Header().Get("Cache-Control") != "private, max-age=604800" {
		t.Fatalf("original headers: %d %v", original.Code, original.Header())
	}
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if updated := get(t, h, "/thumbs/cached.png"); updated.Header().Get("ETag") == etag {
		t.Fatal("stale thumbnail ETag")
	}
}

func TestThumbnailResizeAndInvalidation(t *testing.T) {
	s, images, h := setup(t)
	var large bytes.Buffer
	if err := png.Encode(&large, image.NewRGBA(image.Rect(0, 0, 2048, 1024))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(images, "changing.png")
	if err := os.WriteFile(path, large.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	first := get(t, h, "/thumbs/changing.png")
	if first.Code != 200 {
		t.Fatalf("first thumbnail: %d", first.Code)
	}
	if config, err := webp.DecodeConfig(bytes.NewReader(first.Body.Bytes())); err != nil || config.Width != 1024 || config.Height != 512 {
		t.Fatalf("resized dimensions: %+v %v", config, err)
	}
	if err := os.WriteFile(path, pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	second := get(t, h, "/thumbs/changing.png")
	if config, err := webp.DecodeConfig(bytes.NewReader(second.Body.Bytes())); err != nil || config.Width != 2 || config.Height != 3 || bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) {
		t.Fatalf("stale thumbnail: %+v %v", config, err)
	}
	decoded, err := webp.Decode(bytes.NewReader(second.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, alpha := decoded.At(1, 1).RGBA(); alpha != 0 {
		t.Fatalf("transparent PNG thumbnail lost alpha: %d", alpha)
	}
	if s.thumbBytes != len(second.Body.Bytes()) {
		t.Fatalf("cache size %d, want %d", s.thumbBytes, len(second.Body.Bytes()))
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if response := get(t, h, "/thumbs/changing.png"); response.Code != 404 {
		t.Fatalf("deleted image served from thumbnail cache: %d", response.Code)
	}
}

func TestThumbnailCacheStats(t *testing.T) {
	_, images, h := setup(t)
	if err := os.WriteFile(filepath.Join(images, "cached.png"), pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	readStats := func() thumbnailCacheStats {
		t.Helper()
		response := get(t, h, "/debug/thumbnail-cache")
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" || response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("stats response: %d %v", response.Code, response.Header())
		}
		var stats thumbnailCacheStats
		if err := json.Unmarshal(response.Body.Bytes(), &stats); err != nil {
			t.Fatal(err)
		}
		return stats
	}
	if stats := readStats(); stats.Since.IsZero() || stats.Lookups != 0 || stats.HitRate != nil || stats.CacheEntries != 0 || stats.Generated != 0 {
		t.Fatalf("initial stats: %+v", stats)
	}
	for range 2 {
		if response := get(t, h, "/thumbs/cached.png"); response.Code != http.StatusOK {
			t.Fatalf("thumbnail: %d", response.Code)
		}
	}
	stats := readStats()
	if stats.Lookups != 2 || stats.Hits != 1 || stats.Misses != 1 || stats.HitRate == nil || *stats.HitRate != 0.5 || stats.Generated != 1 || stats.CacheEntries != 1 || stats.CacheBytes == 0 || stats.CacheLimitBytes != defaultThumbnailCacheLimit {
		t.Fatalf("unexpected thumbnail stats: %+v", stats)
	}
}

func TestThumbnailCacheLimit(t *testing.T) {
	const setting = "SALADBOORU_THUMB_CACHE_MIB"
	t.Setenv(setting, "1")
	if err := os.Unsetenv(setting); err != nil {
		t.Fatal(err)
	}
	defaultLimit, err := thumbnailCacheLimit()
	if err != nil || defaultLimit != 64<<20 {
		t.Fatalf("default cache limit: %d %v", defaultLimit, err)
	}
	for _, tc := range []struct {
		setting string
		limit   int
		invalid bool
	}{
		{"0", 0, false},
		{"4", 4 << 20, false},
		{"", 0, true},
		{"-1", 0, true},
		{"abc", 0, true},
		{strings.Repeat("9", 32), 0, true},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			t.Setenv(setting, tc.setting)
			limit, err := thumbnailCacheLimit()
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid cache limit accepted")
				}
				return
			}
			if err != nil || limit != tc.limit {
				t.Fatalf("cache limit %d, want %d: %v", limit, tc.limit, err)
			}
			if tc.limit == 0 {
				data := t.TempDir()
				s, err := newServer(data, limit)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.images.Close(); s.data.Close() })
				h := s.routes()
				images := filepath.Join(data, "images")
				if err := os.WriteFile(filepath.Join(images, "uncached.png"), pngImage(t), 0600); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if response := get(t, h, "/thumbs/uncached.png"); response.Code != 200 {
						t.Fatalf("disabled cache broke thumbnail: %d", response.Code)
					}
				}
				if s.thumbBytes != 0 || len(s.thumbCache) != 0 {
					t.Fatal("cache disabled but retained thumbnails")
				}
				var stats thumbnailCacheStats
				if response := get(t, h, "/debug/thumbnail-cache"); response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &stats) != nil {
					t.Fatalf("thumbnail stats: %d %s", response.Code, response.Body.String())
				}
				if stats.Lookups != 2 || stats.Misses != 2 || stats.Generated != 2 || stats.HitRate == nil || *stats.HitRate != 0 || stats.CacheEntries != 0 {
					t.Fatalf("unexpected uncached stats: %+v", stats)
				}
			}
		})
	}
}

func TestCanceledThumbnailDoesNotFillCache(t *testing.T) {
	s, images, h := setup(t)
	if err := os.WriteFile(filepath.Join(images, "canceled.png"), pngImage(t), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest("GET", "/thumbs/canceled.png", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	if w.Body.Len() != 0 || s.thumbBytes != 0 || len(s.thumbCache) != 0 {
		t.Fatal("canceled request generated a thumbnail")
	}
	if response := get(t, h, "/thumbs/canceled.png"); response.Code != 200 {
		t.Fatalf("live request failed after cancellation: %d", response.Code)
	}
}

func TestAnimatedFixturesHaveTwoFrames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decode func(*bytes.Reader) (int, error)
	}{
		{"two.gif", func(r *bytes.Reader) (int, error) {
			g, err := gif.DecodeAll(r)
			if err != nil {
				return 0, err
			}
			return len(g.Image), nil
		}},
		{"two.webp", func(r *bytes.Reader) (int, error) {
			w, err := webp.DecodeAll(r)
			if err != nil {
				return 0, err
			}
			return len(w.Image), nil
		}},
		{"two.avif", func(r *bytes.Reader) (int, error) {
			a, err := avif.DecodeAll(r)
			if err != nil {
				return 0, err
			}
			return len(a.Image), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.name))
			if err != nil {
				t.Fatal(err)
			}
			frames, err := tc.decode(bytes.NewReader(raw))
			if err != nil || frames != 2 {
				t.Fatalf("frames: %d: %v", frames, err)
			}
		})
	}
}

func TestRejectBadUploads(t *testing.T) {
	_, images, h := setup(t)
	raw := pngImage(t)
	for _, tc := range []struct {
		name  string
		file  string
		data  []byte
		extra bool
		want  int
	}{
		{"html", "x.html", []byte("<svg onload=alert(1)></svg>"), false, 422},
		{"truncated", "x.png", raw[:len(raw)/2], false, 422},
		{"extra field", "x.png", raw, true, 400},
		{"traversal filename", "../escape.png", raw, false, 400},
		{"large invalid file", "big.png", bytes.Repeat([]byte("x"), (12<<20)+1), false, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := post(t, h, tc.file, tc.data, tc.extra); w.Code != tc.want {
				t.Fatalf("got %d, want %d", w.Code, tc.want)
			}
		})
	}
	entries, err := os.ReadDir(images)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed uploads left files: %v, %v", entries, err)
	}
	r := httptest.NewRequest("POST", "/api/posts", strings.NewReader(`{"url":"https://example.com"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 415 {
		t.Fatalf("URL import accepted: %d", w.Code)
	}
}

func TestOnlySafeDirectFiles(t *testing.T) {
	s, images, h := setup(t)
	raw := pngImage(t)
	outside := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outside, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"good.png": raw, "fake.png": []byte("<html>bad</html>"), ".upload-hidden.png": raw,
	} {
		if err := os.WriteFile(filepath.Join(images, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(images, "escape.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("good.png", filepath.Join(images, "alias.png")); err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Items []item `json:"items"`
	}
	if err := json.Unmarshal(get(t, h, "/api/posts").Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Items) != 1 || listing.Items[0].Name != "good.png" {
		t.Fatalf("unsafe files listed: %+v", listing.Items)
	}
	for _, path := range []string{"/images/escape.png", "/images/alias.png", "/images/fake.png", "/images/..%2Foutside.png", "/thumbs/escape.png", "/thumbs/alias.png", "/thumbs/fake.png", "/thumbs/..%2Foutside.png"} {
		if result := get(t, h, path); result.Code == 200 {
			t.Fatalf("unsafe path served: %s", path)
		}
	}
	if _, _, _, err := s.openImage("../outside.png"); err == nil {
		t.Fatal("traversal opened")
	}
	if err := s.images.Close(); err != nil {
		t.Fatal(err)
	}
	if w := get(t, h, "/health"); w.Code != 503 {
		t.Fatalf("closed storage was healthy: %d", w.Code)
	}
}

func TestStartupRejectsSymlinkImageDirectory(t *testing.T) {
	data := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(data, "images")); err != nil {
		t.Fatal(err)
	}
	if _, err := newServer(data, defaultThumbnailCacheLimit); err == nil {
		t.Fatal("symlink image directory accepted")
	}
}

func BenchmarkList(b *testing.B) {
	data := b.TempDir()
	s, err := newServer(data, defaultThumbnailCacheLimit)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.images.Close(); s.data.Close() })
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 256, 256))); err != nil {
		b.Fatal(err)
	}
	for i := range 99 {
		name := filepath.Join(data, "images", fmt.Sprintf("%03d.png", i))
		if err := os.WriteFile(name, buf.Bytes(), 0600); err != nil {
			b.Fatal(err)
		}
	}
	s.list(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/posts", nil))
	b.ResetTimer()
	for range b.N {
		w := httptest.NewRecorder()
		s.list(w, httptest.NewRequest("GET", "/api/posts", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("list: %d", w.Code)
		}
	}
}
