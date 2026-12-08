package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// metadataSuffix is appended to the archive path for the JSON sidecar that
// holds object metadata: a plain directory has no user metadata of its own.
const metadataSuffix = ".json"

// Local keeps archives in a directory. It mirrors the S3 layout so the cache
// logic can be exercised without a bucket.
type Local struct {
	Root string
}

func (l *Local) path(key string) string {
	return filepath.Join(l.Root, filepath.FromSlash(key))
}

func (l *Local) List(_ context.Context, prefix string) ([]Object, error) {
	root := l.Root
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	var objects []Object
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		// The sidecar is the evidence a cache entry finished writing; hide both
		// it and any archive that never got one.
		if strings.HasSuffix(key, metadataSuffix) {
			return nil
		}
		if _, err := os.Stat(p + metadataSuffix); err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		objects = append(objects, Object{Key: key, Size: info.Size(), LastModified: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

func (l *Local) Head(_ context.Context, key string) (Object, error) {
	p := l.path(key)
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	metadata, err := readLocalMetadata(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	return Object{Key: key, Size: info.Size(), LastModified: info.ModTime(), Metadata: metadata}, nil
}

func (l *Local) Get(_ context.Context, key string) (io.ReadCloser, error) {
	f, err := os.Open(l.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Put writes the archive and then its metadata sidecar, so the sidecar only
// exists once the entry is complete.
func (l *Local) Put(_ context.Context, key string, body io.Reader, _ int64, ifAbsent bool, metadata map[string]string) error {
	p := l.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}

	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if ifAbsent {
		flags = os.O_CREATE | os.O_WRONLY | os.O_EXCL
	}
	f, err := os.OpenFile(p, flags, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return ErrAlreadyExists
	}
	if err != nil {
		return err
	}

	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		os.Remove(p)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return writeLocalMetadata(p, metadata)
}

func writeLocalMetadata(objectPath string, metadata map[string]string) error {
	if metadata == nil {
		metadata = map[string]string{}
	}
	body, err := json.Marshal(metadata)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(objectPath), ".metadata-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), objectPath+metadataSuffix)
}

func readLocalMetadata(objectPath string) (map[string]string, error) {
	body, err := os.ReadFile(objectPath + metadataSuffix)
	if err != nil {
		return nil, err
	}
	var metadata map[string]string
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, err
	}
	return metadata, nil
}
