package attach

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/myharness/harness/internal/cache"
)

const (
	MaxTextChars = 12000
	MaxPDFChars  = 24000
	MaxOCRChars  = 12000
	MaxOCRPages  = 6
)

// Preferred Ollama OCR/VLM models in priority order (SOTA open-weights models).
var defaultOllamaOCRModels = []string{
	"glm-ocr",
	"deepseek-ocr",
	"granite-docling",
	"qwen2.5vl",
	"qwen2.5-vl",
	"minicpm-v",
	"llava",
}

// Item describes one resolved @file or dropped-path attachment.
type Item struct {
	DisplayPath string `json:"display_path"`
	AbsPath     string `json:"abs_path"`
	Kind        string `json:"kind"`             // text | pdf | image
	Engine      string `json:"engine,omitempty"` // docling | marker | ollama:<model> | pdftotext | tesseract | native
	Chars       int    `json:"chars,omitempty"`
}

// Resolved holds the enriched prompt plus any native image paths for multimodal backends.
type Resolved struct {
	Prompt string
	Images []string
	Items  []Item
}

// Options configures optional overrides for attachment extraction (useful for tests and env overrides).
type Options struct {
	Engine      string       // HARNESS_OCR_ENGINE: auto | docling | marker | ollama | pdftotext | tesseract | none
	OllamaURL   string       // OLLAMA_HOST (default http://127.0.0.1:11434)
	OllamaModel string       // HARNESS_OCR_MODEL (auto-detected from defaultOllamaOCRModels if empty)
	HTTPClient  *http.Client // optional custom HTTP client (for tests)
}

func defaultOptions() Options {
	engine := strings.ToLower(strings.TrimSpace(os.Getenv("HARNESS_OCR_ENGINE")))
	if engine == "" {
		engine = "auto"
	}
	ollamaURL := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if ollamaURL == "" {
		ollamaURL = "http://127.0.0.1:11434"
	}
	if !strings.HasPrefix(ollamaURL, "http://") && !strings.HasPrefix(ollamaURL, "https://") {
		ollamaURL = "http://" + ollamaURL
	}
	ollamaURL = strings.TrimRight(ollamaURL, "/")
	return Options{
		Engine:      engine,
		OllamaURL:   ollamaURL,
		OllamaModel: strings.TrimSpace(os.Getenv("HARNESS_OCR_MODEL")),
		HTTPClient:  &http.Client{Timeout: 60 * time.Second},
	}
}

// Resolve scans prompt for `@path` mentions (e.g. `@paper/ieee.pdf`, `@fig1.png`, `@main.go`)
// and dragged-and-dropped absolute PDF/image paths, parses PDFs/images using SOTA open-source
// OCR/document engines (Docling, Marker, Ollama glm-ocr/deepseek-ocr/qwen2.5vl, with pdftotext
// and tesseract fallbacks), and inlines structured <attached_file>/<attached_image> blocks.
func Resolve(ctx context.Context, workdir, prompt string) Resolved {
	return ResolveWithOptions(ctx, workdir, prompt, defaultOptions())
}

// ResolveWithOptions is like Resolve with explicit Options (for configuration or testing).
func ResolveWithOptions(ctx context.Context, workdir, prompt string, opts Options) Resolved {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if opts.Engine == "" {
		opts.Engine = "auto"
	}

	candidates := ExtractMentions(prompt)
	candidates = append(candidates, ExtractDroppedMediaPaths(prompt)...)
	if len(candidates) == 0 {
		return Resolved{Prompt: prompt}
	}

	var items []Item
	var images []string
	var blocks []string
	seen := make(map[string]bool)

	var kvCache *cache.Store
	if workdir != "" {
		if st, err := cache.Open(filepath.Join(workdir, ".harness", "harness.db")); err == nil {
			kvCache = st
			defer kvCache.Close()
		}
	}

	for _, raw := range candidates {
		absPath, displayPath, ok := resolvePath(workdir, raw)
		if !ok || seen[absPath] {
			continue
		}
		seen[absPath] = true

		ext := strings.ToLower(filepath.Ext(absPath))
		switch ext {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif":
			images = append(images, absPath)
			ocrText, engine := ExtractImageOCR(ctx, absPath, MaxOCRChars, opts)
			if ocrText != "" {
				items = append(items, Item{
					DisplayPath: displayPath,
					AbsPath:     absPath,
					Kind:        "image",
					Engine:      engine,
					Chars:       len(ocrText),
				})
				blocks = append(blocks, fmt.Sprintf("<attached_image path=%q abs_path=%q ocr_engine=%q>\n%s\n</attached_image>", displayPath, absPath, engine, ocrText))
			} else {
				items = append(items, Item{
					DisplayPath: displayPath,
					AbsPath:     absPath,
					Kind:        "image",
					Engine:      "native",
				})
				blocks = append(blocks, fmt.Sprintf("<attached_image path=%q abs_path=%q />", displayPath, absPath))
			}

		case ".pdf":
			var txt, engine string
			var err error
			fileHash, hashErr := cache.HashFile(absPath)
			if kvCache != nil && hashErr == nil {
				if val, meta, hit := kvCache.Get(ctx, "ocr_pdf", fileHash); hit && len(val) > 0 {
					txt = string(val)
					engine = meta + "+cached"
				}
			}
			if txt == "" {
				txt, engine, err = ExtractPDF(ctx, absPath, MaxPDFChars, opts)
				if err == nil && kvCache != nil && hashErr == nil && txt != "" {
					_ = kvCache.Set(ctx, "ocr_pdf", fileHash, engine, []byte(txt))
				}
			}
			if err != nil {
				blocks = append(blocks, fmt.Sprintf("<attached_file path=%q type=\"pdf\" error=%q />", displayPath, err.Error()))
				items = append(items, Item{DisplayPath: displayPath, AbsPath: absPath, Kind: "pdf", Engine: "error"})
				continue
			}
			items = append(items, Item{
				DisplayPath: displayPath,
				AbsPath:     absPath,
				Kind:        "pdf",
				Engine:      engine,
				Chars:       len(txt),
			})
			blocks = append(blocks, fmt.Sprintf("<attached_file path=%q type=\"pdf\" engine=%q>\n%s\n</attached_file>", displayPath, engine, txt))

		default:
			data, err := os.ReadFile(absPath)
			if err != nil {
				continue
			}
			probe := data
			if len(probe) > 512 {
				probe = probe[:512]
			}
			if bytes.IndexByte(probe, 0) >= 0 {
				continue
			}
			txt := string(data)
			if len(txt) > MaxTextChars {
				txt = txt[:MaxTextChars] + fmt.Sprintf("\n... [truncated %d chars; use view() for more]", len(txt)-MaxTextChars)
			}
			items = append(items, Item{DisplayPath: displayPath, AbsPath: absPath, Kind: "text", Chars: len(txt)})
			blocks = append(blocks, fmt.Sprintf("<attached_file path=%q>\n%s\n</attached_file>", displayPath, txt))
		}
	}

	if len(blocks) == 0 {
		return Resolved{Prompt: prompt}
	}
	enriched := strings.Join(blocks, "\n\n") + "\n\n" + prompt
	return Resolved{
		Prompt: enriched,
		Images: images,
		Items:  items,
	}
}

// ExtractMentions finds `@path` tokens in text while ignoring email addresses (foo@bar.com).
func ExtractMentions(text string) []string {
	var out []string
	n := len(text)
	for i := 0; i < n; i++ {
		if text[i] != '@' {
			continue
		}
		if i > 0 {
			prev := text[i-1]
			if prev != ' ' && prev != '\t' && prev != '\n' && prev != '(' && prev != '[' && prev != '"' && prev != '\'' {
				continue
			}
		}
		j := i + 1
		for j < n && text[j] != ' ' && text[j] != '\t' && text[j] != '\n' && text[j] != '\r' {
			j++
		}
		tok := text[i+1 : j]
		if tok != "" {
			out = append(out, tok)
		}
		i = j
	}
	return out
}

// ExtractDroppedMediaPaths detects absolute paths to PDFs or images pasted/dragged
// directly into the terminal (e.g. `'/Users/.../paper/ieee.pdf'` or `/tmp/fig.png`).
func ExtractDroppedMediaPaths(text string) []string {
	var out []string
	fields := strings.Fields(text)
	for _, f := range fields {
		cand := strings.Trim(f, "'\"`()[]")
		if !strings.HasPrefix(cand, "/") {
			continue
		}
		// Strip trailing sentence punctuation to check extension.
		trimmed := strings.TrimRight(cand, "?,.;:)'\"!")
		ext := strings.ToLower(filepath.Ext(trimmed))
		switch ext {
		case ".pdf", ".png", ".jpg", ".jpeg", ".webp", ".gif":
			out = append(out, trimmed)
		}
	}
	return out
}

func resolvePath(workdir, token string) (absPath, displayPath string, ok bool) {
	cand := strings.Trim(token, "'\"")
	for len(cand) > 0 {
		p := cand
		if !filepath.IsAbs(p) && workdir != "" {
			p = filepath.Join(workdir, p)
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(p)
			if err != nil {
				abs = p
			}
			disp := cand
			if workdir != "" {
				if rel, err := filepath.Rel(workdir, abs); err == nil && !strings.HasPrefix(rel, "..") {
					disp = filepath.ToSlash(rel)
				}
			}
			return abs, disp, true
		}
		last := cand[len(cand)-1]
		if strings.ContainsRune("?,.;:)'\"!", rune(last)) {
			cand = cand[:len(cand)-1]
			continue
		}
		break
	}
	return "", "", false
}

// ExtractPDF converts a PDF into LLM-ready Markdown/text using SOTA open-source engines:
//  1. docling (IBM, MIT) — SOTA layout, 2-column reading order, tables & equations -> Markdown
//  2. marker_single (Marker / Surya) — MPS-accelerated PDF -> Markdown
//  3. Ollama SOTA OCR VLM (glm-ocr / deepseek-ocr / qwen2.5vl) when forced or on scanned PDFs
//  4. pdftotext -layout (Poppler) — fast digital PDF fallback
//  5. tesseract via pdftoppm — offline OCR fallback for scanned PDFs
func ExtractPDF(ctx context.Context, pdfPath string, maxChars int, opts Options) (string, string, error) {
	eng := strings.ToLower(opts.Engine)
	if eng == "none" {
		return "", "none", fmt.Errorf("PDF extraction disabled (HARNESS_OCR_ENGINE=none)")
	}

	// 1. Docling (IBM SOTA open-source document converter)
	if eng == "auto" || eng == "docling" {
		if txt, err := extractPDFDocling(ctx, pdfPath); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "PDF"), "docling", nil
		} else if eng == "docling" {
			return "", "docling", err
		}
	}

	// 2. Marker (Surya MPS SOTA PDF-to-Markdown)
	if eng == "auto" || eng == "marker" {
		if txt, err := extractPDFMarker(ctx, pdfPath); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "PDF"), "marker", nil
		} else if eng == "marker" {
			return "", "marker", err
		}
	}

	// 3. Explicit Ollama SOTA OCR (glm-ocr / deepseek-ocr / qwen2.5vl)
	if eng == "ollama" {
		if txt, model, err := extractPDFOllamaOCR(ctx, pdfPath, opts); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "PDF"), "ollama:" + model, nil
		} else {
			return "", "ollama", err
		}
	}

	// 4. Fast digital PDF extraction via pdftotext (Poppler)
	if eng == "auto" || eng == "pdftotext" {
		if txt, err := extractPDFToText(ctx, pdfPath); err == nil {
			cleaned := strings.TrimSpace(txt)
			// If digital text is rich enough (>= 80 chars), return immediately.
			if len(cleaned) >= 80 || eng == "pdftotext" {
				if len(cleaned) > 0 {
					return trimText(cleaned, maxChars, "PDF"), "pdftotext", nil
				}
			}
		}
	}

	// 5. Scanned PDF fallback: try Ollama SOTA OCR (glm-ocr / deepseek-ocr / qwen2.5vl), then tesseract.
	if eng == "auto" {
		if txt, model, err := extractPDFOllamaOCR(ctx, pdfPath, opts); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "PDF"), "ollama:" + model, nil
		}
	}
	if eng == "auto" || eng == "tesseract" {
		if txt, err := extractPDFTesseract(ctx, pdfPath); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "PDF"), "tesseract", nil
		}
	}

	return "", "", fmt.Errorf("could not extract text from %s (install docling: `uv tool install docling`, or pull `ollama pull glm-ocr`)", filepath.Base(pdfPath))
}

// ExtractImageOCR runs SOTA open-source OCR on an image so both multimodal and text-only
// local models (like local/myharness-sys1) can read screenshots, diagrams, and scans.
func ExtractImageOCR(ctx context.Context, imgPath string, maxChars int, opts Options) (string, string) {
	eng := strings.ToLower(opts.Engine)
	if eng == "none" {
		return "", ""
	}
	if eng == "auto" || eng == "ollama" {
		if model := detectOllamaOCRModel(ctx, opts); model != "" {
			if txt, err := runOllamaImageOCR(ctx, imgPath, model, opts); err == nil && len(strings.TrimSpace(txt)) > 0 {
				return trimText(txt, maxChars, "OCR"), "ollama:" + model
			}
		}
	}
	if eng == "auto" || eng == "tesseract" {
		if txt, err := runTesseractImage(ctx, imgPath); err == nil && len(strings.TrimSpace(txt)) > 0 {
			return trimText(txt, maxChars, "OCR"), "tesseract"
		}
	}
	return "", ""
}

func extractPDFDocling(ctx context.Context, pdfPath string) (string, error) {
	bin, err := exec.LookPath("docling")
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "myharness-docling-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	tctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tctx, bin, "--to", "md", "--output", tmpDir, pdfPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("docling failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return readFirstMarkdown(tmpDir)
}

func extractPDFMarker(ctx context.Context, pdfPath string) (string, error) {
	bin, err := exec.LookPath("marker_single")
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "myharness-marker-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	tctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tctx, bin, pdfPath, "--output_dir", tmpDir, "--output_format", "markdown")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("marker_single failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return readFirstMarkdown(tmpDir)
}

func readFirstMarkdown(dir string) (string, error) {
	var found string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			found = path
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("no markdown output produced in %s", dir)
	}
	data, err := os.ReadFile(found)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func extractPDFToText(ctx context.Context, pdfPath string) (string, error) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", err
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var out bytes.Buffer
	cmd := exec.CommandContext(tctx, bin, "-layout", pdfPath, "-")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

func renderPDFPages(ctx context.Context, pdfPath string, maxPages int) ([]string, func(), error) {
	bin, err := exec.LookPath("pdftoppm")
	if err != nil {
		return nil, func() {}, err
	}
	tmpDir, err := os.MkdirTemp("", "myharness-pdfpages-*")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	prefix := filepath.Join(tmpDir, "page")
	cmd := exec.CommandContext(tctx, bin, "-png", "-r", "150", "-f", "1", "-l", fmt.Sprintf("%d", maxPages), pdfPath, prefix)
	if out, err := cmd.CombinedOutput(); err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("pdftoppm failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	entries, err := filepath.Glob(filepath.Join(tmpDir, "page-*.png"))
	if err != nil || len(entries) == 0 {
		cleanup()
		return nil, func() {}, fmt.Errorf("pdftoppm produced no page images")
	}
	sort.Strings(entries)
	return entries, cleanup, nil
}

func extractPDFOllamaOCR(ctx context.Context, pdfPath string, opts Options) (string, string, error) {
	model := detectOllamaOCRModel(ctx, opts)
	if model == "" {
		return "", "", fmt.Errorf("no SOTA OCR model found in Ollama (run `ollama pull glm-ocr` or `ollama pull deepseek-ocr`)")
	}
	pages, cleanup, err := renderPDFPages(ctx, pdfPath, MaxOCRPages)
	if err != nil {
		return "", model, err
	}
	defer cleanup()

	var sb strings.Builder
	for i, pageImg := range pages {
		txt, err := runOllamaImageOCR(ctx, pageImg, model, opts)
		if err != nil {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		fmt.Fprintf(&sb, "## Page %d\n%s", i+1, strings.TrimSpace(txt))
	}
	if sb.Len() == 0 {
		return "", model, fmt.Errorf("ollama OCR returned empty output")
	}
	return sb.String(), model, nil
}

func extractPDFTesseract(ctx context.Context, pdfPath string) (string, error) {
	if _, err := exec.LookPath("tesseract"); err != nil {
		return "", err
	}
	pages, cleanup, err := renderPDFPages(ctx, pdfPath, MaxOCRPages)
	if err != nil {
		return "", err
	}
	defer cleanup()

	var sb strings.Builder
	for i, pageImg := range pages {
		txt, err := runTesseractImage(ctx, pageImg)
		if err != nil || strings.TrimSpace(txt) == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		fmt.Fprintf(&sb, "## Page %d\n%s", i+1, strings.TrimSpace(txt))
	}
	if sb.Len() == 0 {
		return "", fmt.Errorf("tesseract returned empty output")
	}
	return sb.String(), nil
}

func runTesseractImage(ctx context.Context, imgPath string) (string, error) {
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return "", err
	}
	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var out bytes.Buffer
	cmd := exec.CommandContext(tctx, bin, imgPath, "stdout", "--psm", "3")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// detectOllamaOCRModel probes Ollama's /api/tags with a fast 500ms timeout so offline
// Ollama never adds latency, and selects the highest-priority installed OCR/VLM model.
func detectOllamaOCRModel(ctx context.Context, opts Options) string {
	if opts.OllamaModel != "" {
		return opts.OllamaModel
	}
	if opts.OllamaURL == "" {
		return ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, opts.OllamaURL+"/api/tags", nil)
	if err != nil {
		return ""
	}
	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ""
	}
	for _, pref := range defaultOllamaOCRModels {
		for _, m := range payload.Models {
			lower := strings.ToLower(m.Name)
			if lower == pref || strings.HasPrefix(lower, pref+":") {
				return m.Name
			}
		}
	}
	return ""
}

func runOllamaImageOCR(ctx context.Context, imgPath, model string, opts Options) (string, error) {
	data, err := os.ReadFile(imgPath)
	if err != nil {
		return "", err
	}
	b64 := base64.StdEncoding.EncodeToString(data)

	prompt := "Extract all text, headings, equations, and tables from this image into clean Markdown. Preserve reading order and do not add commentary."
	if strings.Contains(strings.ToLower(model), "deepseek-ocr") {
		prompt = "<|grounding|>Convert the document to markdown."
	}

	body, err := json.Marshal(map[string]any{
		"model":  model,
		"prompt": prompt,
		"images": []string{b64},
		"stream": false,
	})
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, opts.OllamaURL+"/api/generate", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ollama /api/generate returned %d", resp.StatusCode)
	}
	var out struct {
		Response string `json:"response"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Response), nil
}

func trimText(s string, maxChars int, label string) string {
	s = strings.TrimSpace(s)
	if maxChars > 0 && len(s) > maxChars {
		return s[:maxChars] + fmt.Sprintf("\n... [%s truncated: %d more chars omitted]", label, len(s)-maxChars)
	}
	return s
}
