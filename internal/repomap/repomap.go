package repomap

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// DefaultMaxChars keeps the repo map compact (~750-850 tokens) so it fits comfortably
// inside an 8K KV window (e.g. MyHarness-Sys1-1.7B-GRPO) while staying 100% prefix-cached.
const DefaultMaxChars = 3200

// FileEntry holds extracted top-level symbols for a single source file.
type FileEntry struct {
	Path    string
	Symbols []string
}

// Generate scans root and builds a compact, deterministic symbol map within maxChars.
// Go files are parsed with go/ast (zero CGO); Python/TS/JS/Rust files use lightweight regexes.
func Generate(root string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}

	var entries []FileEntry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".harness", "node_modules", "vendor", "bin", "models", "dist", "build", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		ext := strings.ToLower(filepath.Ext(d.Name()))
		var syms []string
		switch ext {
		case ".go":
			syms = extractGoSymbols(path)
		case ".py":
			syms = extractRegexSymbols(path, pySymbolRe)
		case ".ts", ".tsx", ".js", ".jsx":
			syms = extractRegexSymbols(path, tsSymbolRe)
		case ".rs":
			syms = extractRegexSymbols(path, rsSymbolRe)
		default:
			return nil
		}
		if len(syms) > 0 {
			entries = append(entries, FileEntry{Path: rel, Symbols: syms})
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})

	var b strings.Builder
	b.WriteString("Repository Map (key files & symbols):\n")
	for _, e := range entries {
		line := fmt.Sprintf("- %s: %s\n", e.Path, strings.Join(e.Symbols, ", "))
		if b.Len()+len(line) > maxChars {
			b.WriteString("... (repo map truncated to token budget)\n")
			break
		}
		b.WriteString(line)
	}
	return strings.TrimSpace(b.String()), nil
}

func extractGoSymbols(path string) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.IsExported() {
					add("type " + ts.Name.Name)
				}
			}
		case *ast.FuncDecl:
			if !d.Name.IsExported() && d.Name.Name != "main" {
				continue
			}
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv := exprName(d.Recv.List[0].Type)
				if recv != "" {
					add(recv + "." + d.Name.Name + "()")
					continue
				}
			}
			add(d.Name.Name + "()")
		}
	}
	if len(out) > 12 {
		out = append(out[:12], fmt.Sprintf("+%d more", len(out)-12))
	}
	return out
}

func exprName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return exprName(t.X)
	case *ast.IndexExpr:
		return exprName(t.X)
	}
	return ""
}

var (
	pySymbolRe = regexp.MustCompile(`(?m)^(?:class|def|async def)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	tsSymbolRe = regexp.MustCompile(`(?m)^export\s+(?:async\s+)?(?:function|class|interface|type|const)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	rsSymbolRe = regexp.MustCompile(`(?m)^pub\s+(?:async\s+)?(?:fn|struct|enum|trait)\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

func extractRegexSymbols(path string, re *regexp.Regexp) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	matches := re.FindAllSubmatch(data, 16)
	var out []string
	seen := make(map[string]bool)
	for _, m := range matches {
		if len(m) >= 2 {
			name := string(m[1])
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}
