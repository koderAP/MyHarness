package cache

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store is a persistent, content-addressed SQLite KV cache (WAL mode) for:
//   - OCR / PDF-to-Markdown artifacts (keyed by sha256(file_bytes) -> 0ms repeat @paper.pdf)
//   - Repo maps & Merkle snapshots (keyed by workspace tree fingerprint)
//   - Read-only LLM prompt/response memoization (keyed by model + prefix + prompt hash)
//   - Local llama-server KV-cache slot metadata (mapped to binary slot snapshots on disk)
type Store struct {
	db *sql.DB
}

// Stats summarizes cache size and reuse across namespaces.
type Stats struct {
	TotalEntries int64            `json:"total_entries"`
	TotalHits    int64            `json:"total_hits"`
	TotalBytes   int64            `json:"total_bytes"`
	ByNamespace  map[string]int64 `json:"by_namespace"`
}

// Open opens (or creates) the kv_cache table inside the given SQLite DB path.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir cache dir: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS kv_cache (
			namespace   TEXT NOT NULL,
			cache_key   TEXT NOT NULL,
			meta        TEXT NOT NULL DEFAULT '',
			value       BLOB NOT NULL,
			hits        INTEGER NOT NULL DEFAULT 0,
			created_ns  INTEGER NOT NULL,
			last_hit_ns INTEGER NOT NULL,
			PRIMARY KEY (namespace, cache_key)
		);
		CREATE INDEX IF NOT EXISTS idx_kv_cache_ns ON kv_cache(namespace, last_hit_ns);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init kv_cache schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Get retrieves a cached value and increments its hit counter.
func (s *Store) Get(ctx context.Context, namespace, key string) ([]byte, string, bool) {
	if s == nil || s.db == nil {
		return nil, "", false
	}
	var val []byte
	var meta string
	err := s.db.QueryRowContext(ctx,
		`SELECT value, meta FROM kv_cache WHERE namespace = ? AND cache_key = ?`,
		namespace, key,
	).Scan(&val, &meta)
	if err != nil {
		return nil, "", false
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE kv_cache SET hits = hits + 1, last_hit_ns = ? WHERE namespace = ? AND cache_key = ?`,
		time.Now().UnixNano(), namespace, key,
	)
	return val, meta, true
}

// Set stores or updates a value in the persistent SQLite KV cache.
func (s *Store) Set(ctx context.Context, namespace, key, meta string, value []byte) error {
	if s == nil || s.db == nil {
		return nil
	}
	now := time.Now().UnixNano()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO kv_cache (namespace, cache_key, meta, value, hits, created_ns, last_hit_ns)
		VALUES (?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT(namespace, cache_key) DO UPDATE SET
			meta = excluded.meta,
			value = excluded.value,
			last_hit_ns = excluded.last_hit_ns
	`, namespace, key, meta, value, now, now)
	return err
}

// Clear deletes all entries (or only those in a specific namespace if non-empty).
func (s *Store) Clear(ctx context.Context, namespace string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var res sql.Result
	var err error
	if namespace == "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM kv_cache`)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM kv_cache WHERE namespace = ?`, namespace)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Stats returns aggregate entry count, byte size, and hit counts across namespaces.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{ByNamespace: make(map[string]int64)}
	if s == nil || s.db == nil {
		return st, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT namespace, COUNT(*), COALESCE(SUM(hits), 0), COALESCE(SUM(length(value)), 0) FROM kv_cache GROUP BY namespace`,
	)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var ns string
		var cnt, hits, sz int64
		if err := rows.Scan(&ns, &cnt, &hits, &sz); err == nil {
			st.ByNamespace[ns] = cnt
			st.TotalEntries += cnt
			st.TotalHits += hits
			st.TotalBytes += sz
		}
	}
	return st, nil
}

// HashBytes returns a deterministic SHA-256 hex digest for content-addressed cache keys.
func HashBytes(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// HashFile returns the SHA-256 hex digest of a file's contents.
func HashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return HashBytes(data), nil
}

// SaveLlamaSlot asks a running local llama-server to persist its KV-cache slot tensor state
// to disk (via POST /slots/{id}?action=save) and indexes the slot filename in SQLite.
func (s *Store) SaveLlamaSlot(ctx context.Context, baseURL string, slotID int, prefixKey, filename string, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	base := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	url := fmt.Sprintf("%s/slots/%d?action=save", base, slotID)
	body := fmt.Sprintf(`{"filename":%q}`, filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("llama-server slot save returned HTTP %d", resp.StatusCode)
	}
	return s.Set(ctx, "llama_slot", prefixKey, fmt.Sprintf("slot=%d", slotID), []byte(filename))
}

// RestoreLlamaSlot restores a previously saved llama-server KV-cache slot from disk
// so local Sys1 skips re-prefilling long repo prefixes after restarts or repo switches.
func (s *Store) RestoreLlamaSlot(ctx context.Context, baseURL string, slotID int, prefixKey string, client *http.Client) (bool, error) {
	val, _, ok := s.Get(ctx, "llama_slot", prefixKey)
	if !ok || len(val) == 0 {
		return false, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	base := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	url := fmt.Sprintf("%s/slots/%d?action=restore", base, slotID)
	body := fmt.Sprintf(`{"filename":%q}`, string(val))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("llama-server slot restore returned HTTP %d", resp.StatusCode)
	}
	return true, nil
}
