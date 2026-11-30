package attach

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExtractMentionsAndResolveTextAndImage(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "paper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "paper", "notes.md"), []byte("# Paper Notes\nUse IEEE template."), 0o644); err != nil {
		t.Fatal(err)
	}
	// Minimal PNG header
	if err := os.WriteFile(filepath.Join(ws, "paper", "fig1.png"), []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0o644); err != nil {
		t.Fatal(err)
	}

	// Emails must be ignored; trailing punctuation on @mentions must be stripped.
	prompt := "Email user@example.com about @paper/notes.md? Also inspect @paper/fig1.png."
	got := ResolveWithOptions(context.Background(), ws, prompt, Options{Engine: "none"})

	if len(got.Items) != 2 {
		t.Fatalf("got %d attached items, want 2: %+v", len(got.Items), got.Items)
	}
	if len(got.Images) != 1 || !strings.HasSuffix(got.Images[0], "paper/fig1.png") {
		t.Fatalf("unexpected images: %v", got.Images)
	}
	if !strings.Contains(got.Prompt, "Use IEEE template.") || !strings.Contains(got.Prompt, "<attached_image") {
		t.Fatalf("unexpected enriched prompt:\n%s", got.Prompt)
	}
}

func TestExtractDroppedMediaPathsAndOllamaOCR(t *testing.T) {
	ws := t.TempDir()
	imgPath := filepath.Join(ws, "slide.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0o644); err != nil {
		t.Fatal(err)
	}

	var sawTags, sawGenerate bool
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/tags":
				sawTags = true
				body := `{"models":[{"name":"llama3.2:latest"},{"name":"glm-ocr:latest"},{"name":"qwen2.5vl:7b"}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			case "/api/generate":
				sawGenerate = true
				var req map[string]any
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &req)
				if req["model"] != "glm-ocr:latest" {
					t.Errorf("expected glm-ocr:latest, got %v", req["model"])
				}
				respBody, _ := json.Marshal(map[string]string{
					"response": "# IEEE Paper Title\nTable 1: Pass@1 vs Cost",
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(respBody)),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	// Simulate macOS Terminal drag-and-drop quoted absolute path without '@'
	prompt := "What changes should I make to '" + imgPath + "'? I want to put it on arXiv."
	got := ResolveWithOptions(context.Background(), ws, prompt, Options{
		Engine:     "ollama",
		OllamaURL:  "http://mock-ollama.local",
		HTTPClient: client,
	})

	if !sawTags || !sawGenerate {
		t.Fatalf("expected Ollama /api/tags and /api/generate calls (tags=%v, gen=%v)", sawTags, sawGenerate)
	}
	if len(got.Items) != 1 || got.Items[0].Engine != "ollama:glm-ocr:latest" {
		t.Fatalf("unexpected items: %+v", got.Items)
	}
	if !strings.Contains(got.Prompt, "Table 1: Pass@1 vs Cost") {
		t.Fatalf("expected OCR markdown in prompt:\n%s", got.Prompt)
	}
	if len(got.Images) != 1 || got.Images[0] != imgPath {
		t.Fatalf("expected native image path preserved alongside OCR: %v", got.Images)
	}
}
