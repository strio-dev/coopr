package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadOnlyLocalCacheMissLeavesPathAbsent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent", "cache")
	if _, err := NewLocalReadOnlyStore(t.Context(), root, t.TempDir(), nil); !errors.Is(err, ErrMiss) {
		t.Fatalf("missing cache: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only source created parent: %v", err)
	}
}

func TestReadOnlyLocalCacheReadsWithoutWritingLayout(t *testing.T) {
	record, path := graphFixture(t)
	writer, err := NewLocalStore(t.Context(), t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.PutGraph(t.Context(), record.Root, record, path); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(writer.localRoot, ".coopr-cache.lock")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	reader, err := NewLocalReadOnlyStore(t.Context(), writer.localRoot, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reader.LookupGraph(t.Context(), record.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only source created lock: %v", err)
	}
	if _, err := reader.PutGraph(t.Context(), record.Root, record, path); err == nil {
		t.Fatal("read-only source accepted a write")
	}
}

func TestReadOnlyLocalCacheRespectsExistingWriterLock(t *testing.T) {
	root := t.TempDir()
	writer, err := NewLocalStore(t.Context(), root, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := writer.operationTarget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := NewLocalReadOnlyStore(ctx, root, t.TempDir(), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reader bypassed active writer: %v", err)
	}
	release()
	reader, err := NewLocalReadOnlyStore(t.Context(), root, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	target, unlock, err := reader.operationTarget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := target.Resolve(t.Context(), "missing"); err == nil {
		t.Fatal("unexpected missing tag")
	}
}
