package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotatingLogRotatesAndCompresses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.log")
	policy := logRotatePolicy{
		MaxSize:   1024,
		ChunkSize: 256,
		MaxAge:    time.Hour,
		MaxFiles:  100,
		MaxTotal:  10 << 20,
	}
	r, err := newRotatingLog(path, "opencode", policy)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if _, err := fmt.Fprintf(r, "%03d %s\n", i, strings.Repeat("x", 200)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > policy.MaxSize {
		t.Fatalf("active log size %d > %d", st.Size(), policy.MaxSize)
	}

	archives, err := filepath.Glob(filepath.Join(dir, "opencode-*.log.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if len(archives) == 0 {
		t.Fatal("no archives produced")
	}
	for _, name := range archives {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			t.Fatalf("open gzip %s: %v", name, err)
		}
		data, err := io.ReadAll(zr)
		zr.Close()
		f.Close()
		if err != nil {
			t.Fatalf("read gzip %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("empty archive %s", name)
		}
		if len(data) > int(policy.ChunkSize) {
			t.Fatalf("archive %s has %d bytes, chunk limit %d", name, len(data), policy.ChunkSize)
		}
	}
}

func TestRotatingLogCleanupByAge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.log")
	r, err := newRotatingLog(path, "opencode", runtimeLogPolicy)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	old := filepath.Join(dir, "opencode-20000101-000000-01.log.gz")
	newer := filepath.Join(dir, "opencode-29990101-000000-01.log.gz")
	for _, name := range []string{old, newer} {
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-16 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	r.Cleanup()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old archive should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("new archive should remain: %v", err)
	}
}
