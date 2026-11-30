package cache

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSQLiteKVCacheGetSetStatsClear(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "harness.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	key := HashBytes([]byte("paper/ieee.pdf"))
	if err := st.Set(ctx, "ocr", key, "docling", []byte("# Paper Title\nAbstract...")); err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	val, meta, ok := st.Get(ctx, "ocr", key)
	if !ok || meta != "docling" || string(val) != "# Paper Title\nAbstract..." {
		t.Fatalf("unexpected Get: ok=%v meta=%q val=%q", ok, meta, string(val))
	}
	// Second hit increments hit counter to 2.
	_, _, _ = st.Get(ctx, "ocr", key)

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats failed: %v", err)
	}
	if stats.TotalEntries != 1 || stats.TotalHits != 2 || stats.ByNamespace["ocr"] != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	n, err := st.Clear(ctx, "ocr")
	if err != nil || n != 1 {
		t.Fatalf("Clear failed: n=%d err=%v", n, err)
	}
	if _, _, ok := st.Get(ctx, "ocr", key); ok {
		t.Fatalf("expected cache miss after Clear")
	}
}

func TestLlamaSlotSaveAndRestore(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var actions []string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			actions = append(actions, r.URL.RawQuery)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"id_slot":0}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	if err := st.SaveLlamaSlot(ctx, "http://mock-llama.local/v1", 0, "repo-abc", "slot-abc.bin", client); err != nil {
		t.Fatalf("SaveLlamaSlot failed: %v", err)
	}
	ok, err := st.RestoreLlamaSlot(ctx, "http://mock-llama.local/v1", 0, "repo-abc", client)
	if err != nil || !ok {
		t.Fatalf("RestoreLlamaSlot failed: ok=%v err=%v", ok, err)
	}
	if len(actions) != 2 || actions[0] != "action=save" || actions[1] != "action=restore" {
		t.Fatalf("unexpected llama-server slot calls: %v", actions)
	}
}
