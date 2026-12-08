package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestLocalStoresMetadataBesideTheArchive(t *testing.T) {
	l := &Local{Root: t.TempDir()}
	ctx := context.Background()
	key := "ci/linux-amd64/k1.tar.zst"

	metadata := map[string]string{
		"cache.archive-version": "1",
		"user.repo":             "trim21/test",
	}
	if err := l.Put(ctx, key, strings.NewReader("body"), int64(len("body")), false, metadata); err != nil {
		t.Fatalf("put: %v", err)
	}

	obj, err := l.Head(ctx, key)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if obj.Size != int64(len("body")) || obj.Metadata["user.repo"] != "trim21/test" {
		t.Fatalf("head = %+v", obj)
	}

	objects, err := l.List(ctx, "ci/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(objects) != 1 || objects[0].Key != key {
		t.Fatalf("list = %+v, want only the archive", objects)
	}
}

func TestLocalHidesArchivesWithoutMetadata(t *testing.T) {
	l := &Local{Root: t.TempDir()}
	ctx := context.Background()
	key := "ci/linux-amd64/k1.tar.zst"

	if err := l.Put(ctx, key, strings.NewReader("body"), int64(len("body")), false, nil); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := os.Remove(l.path(key) + metadataSuffix); err != nil {
		t.Fatal(err)
	}

	if _, err := l.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("head = %v, want ErrNotFound", err)
	}

	objects, err := l.List(ctx, "ci/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(objects) != 0 {
		t.Fatalf("list = %+v, want the unfinished entry hidden", objects)
	}
}
