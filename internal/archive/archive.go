// Package archive packs cache paths into a compressed tar stream and unpacks it
// back onto the filesystem.
package archive

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
)

// ErrNoFiles means no path pattern matched anything, so there is nothing worth
// storing.
var ErrNoFiles = errors.New("no files matched cache paths")

// manifestName holds the archive's own metadata as the first entry. Restores skip
// it, so it never lands on the filesystem. The "./" prefix is deliberate: cached
// entries are absolute paths without their leading slash, so no cached file can
// ever produce this exact name.
const manifestName = "./.s3cache.json"

// ErrMissingManifest means the archive does not start with a manifest entry, so
// it was not written by this tool.
var ErrMissingManifest = errors.New("archive does not start with a manifest")

// ErrUnsupportedVersion means the archive was written by a newer format than
// this tool understands. The CLI treats it as a cache miss: the archive is
// ignored on restore and replaced by the next save.
var ErrUnsupportedVersion = errors.New("unsupported archive version")

// CurrentVersion is the format version this tool writes. Archives from before
// the version field existed decode as 0 and are still readable.
const CurrentVersion = 1

// MetadataVersionKey is the object metadata key holding CurrentVersion, so a
// save can tell from a HEAD whether the stored archive is still readable.
const MetadataVersionKey = "cache.archive-version"

// SupportedVersion reports whether object metadata describes an archive this
// tool can read. Objects without the key predate it and are readable.
func SupportedVersion(metadata map[string]string) bool {
	raw, ok := metadata[MetadataVersionKey]
	if !ok {
		return true
	}
	version, err := strconv.Atoi(raw)
	if err != nil {
		return false
	}
	return version <= CurrentVersion
}

// Manifest describes what an archive contains.
type Manifest struct {
	Version     int       `json:"version"`
	Paths       []string  `json:"paths"`
	Compression string    `json:"compression"`
	Platform    string    `json:"platform,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Stats summarises an archive operation.
type Stats struct {
	Files int
	Bytes int64
}

type entry struct {
	path     string
	name     string
	info     fs.FileInfo
	link     string
	hardlink bool
}

// Create writes a compressed tar stream of patterns to w, prefixed with the
// archive manifest. Patterns are files, directories or globs, resolved relative
// to the working directory; a pattern prefixed with "!" excludes matching paths.
func Create(w io.Writer, patterns []string, compression Compression, manifest Manifest) (Stats, error) {
	entries, err := collect(patterns)
	if err != nil {
		return Stats{}, err
	}

	var stats Stats
	for _, e := range entries {
		if !e.info.Mode().IsRegular() {
			continue
		}
		stats.Files++
		// A hardlink is an extra name for bytes already counted under the first.
		if !e.hardlink {
			stats.Bytes += e.info.Size()
		}
	}
	if stats.Files == 0 {
		return Stats{}, ErrNoFiles
	}

	zw, err := compression.newWriter(w)
	if err != nil {
		return Stats{}, err
	}
	tw := tar.NewWriter(zw)

	// Keep the metadata honest about the stream it is written into.
	manifest.Compression = string(compression)
	if err := writeManifest(tw, manifest); err != nil {
		return Stats{}, err
	}

	for _, e := range entries {
		header, err := tar.FileInfoHeader(e.info, e.link)
		if err != nil {
			return Stats{}, fmt.Errorf("describe %s: %w", e.path, err)
		}
		header.Name = e.name
		if e.hardlink {
			// The first name carries the content; every further name is a link
			// to it, so the bytes are stored once.
			header.Typeflag = tar.TypeLink
			header.Size = 0
			header.Linkname = e.link
		}
		if err := tw.WriteHeader(header); err != nil {
			return Stats{}, err
		}
		if e.hardlink || !e.info.Mode().IsRegular() {
			continue
		}
		if err := writeFile(tw, e.path); err != nil {
			return Stats{}, err
		}
	}

	if err := tw.Close(); err != nil {
		return Stats{}, err
	}
	if err := zw.Close(); err != nil {
		return Stats{}, err
	}

	return stats, nil
}

func writeFile(w io.Writer, name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.Copy(w, f)
	return err
}

// Extract unpacks a compressed tar stream into root. Entries are stored relative
// to the filesystem root, so a normal restore uses "/". The stream must start
// with the manifest entry.
func Extract(r io.Reader, compression Compression, root string) (Stats, Manifest, error) {
	zr, err := compression.newReader(r)
	if err != nil {
		return Stats{}, Manifest{}, err
	}
	defer zr.Close()

	var (
		stats     Stats
		manifest  Manifest
		seenFirst bool
	)
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode

	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, manifest, err
		}

		if !seenFirst {
			seenFirst = true
			if header.Name != manifestName {
				return stats, manifest, fmt.Errorf("%w: first entry is %q", ErrMissingManifest, header.Name)
			}
			if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
				return stats, manifest, fmt.Errorf("read archive manifest: %w", err)
			}
			if manifest.Version > CurrentVersion {
				return stats, manifest, fmt.Errorf("%w: archive is version %d, this tool reads up to %d",
					ErrUnsupportedVersion, manifest.Version, CurrentVersion)
			}
			continue
		}

		// Cleaning against the root drops any ".." segments, so extracted paths
		// can never escape root.
		name := strings.TrimPrefix(path.Clean("/"+header.Name), "/")
		if name == "" {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(name))
		mode := header.FileInfo().Mode().Perm()

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return stats, manifest, err
			}
			dirs = append(dirs, dirMode{path: target, mode: mode})
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, manifest, err
			}
			// Drop whatever is there first: an existing symlink would redirect the
			// write, and a read-only file would refuse truncation.
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return stats, manifest, err
			}
			written, err := extractFile(tr, target, mode)
			if err != nil {
				return stats, manifest, err
			}
			stats.Files++
			stats.Bytes += written
			_ = os.Chtimes(target, header.ModTime, header.ModTime)
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, manifest, err
			}
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return stats, manifest, err
			}
			if err := os.Symlink(header.Linkname, target); err != nil {
				return stats, manifest, err
			}
		case tar.TypeLink:
			linkTarget := strings.TrimPrefix(path.Clean("/"+header.Linkname), "/")
			if linkTarget == "" {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, manifest, err
			}
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return stats, manifest, err
			}
			if err := os.Link(filepath.Join(root, filepath.FromSlash(linkTarget)), target); err != nil {
				return stats, manifest, err
			}
			stats.Files++
		}
	}

	// Directories are created writable so their contents can land, then get the
	// permissions they were archived with.
	if !seenFirst {
		return stats, manifest, ErrMissingManifest
	}

	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return stats, manifest, err
		}
	}

	return stats, manifest, nil
}

func writeManifest(tw *tar.Writer, manifest Manifest) error {
	manifest.Version = CurrentVersion

	body, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')

	header := &tar.Header{
		Name:     manifestName,
		Mode:     0o644,
		Size:     int64(len(body)),
		ModTime:  manifest.CreatedAt,
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = tw.Write(body)
	return err
}

func extractFile(r io.Reader, target string, mode fs.FileMode) (int64, error) {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	written, err := io.Copy(f, r)
	if err != nil {
		f.Close()
		return written, err
	}
	return written, f.Close()
}

func collect(patterns []string) ([]entry, error) {
	roots, excludes, err := expandPatterns(patterns)
	if err != nil {
		return nil, err
	}

	var entries []entry
	hardlinks := make(map[inodeKey]string)
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if excluded(excludes, p) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}

			info, err := d.Info()
			if err != nil {
				return err
			}

			e := entry{path: p, name: entryName(p), info: info}
			switch {
			case info.Mode().IsRegular():
				if key, ok := hardlinkKey(info); ok {
					if target, seen := hardlinks[key]; seen {
						e.link, e.hardlink = target, true
					} else {
						hardlinks[key] = e.name
					}
				}
			case info.Mode()&fs.ModeSymlink != 0:
				if e.link, err = os.Readlink(p); err != nil {
					return err
				}
			case !info.IsDir():
				return nil
			}
			entries = append(entries, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	return entries, nil
}

// NormalizePatterns rewrites path patterns into the absolute form used both for
// archiving and for the cache version fingerprint, so "/tmp/x" and "/tmp/x/"
// describe the same cache.
func NormalizePatterns(patterns []string) []string {
	out := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			continue
		}

		negated := false
		if rest, ok := strings.CutPrefix(pattern, "!"); ok {
			negated = true
			if pattern = strings.TrimSpace(rest); pattern == "" {
				continue
			}
		}

		if abs, err := filepath.Abs(expandHome(pattern)); err == nil {
			pattern = abs
		}
		if negated {
			pattern = "!" + pattern
		}
		out = append(out, pattern)
	}
	return out
}

func expandPatterns(patterns []string) ([]string, []string, error) {
	var roots, excludes []string
	seen := make(map[string]struct{})

	for _, raw := range patterns {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			continue
		}

		if negated, ok := strings.CutPrefix(pattern, "!"); ok {
			negated = strings.TrimSpace(negated)
			if negated == "" {
				continue
			}
			abs, err := filepath.Abs(expandHome(negated))
			if err != nil {
				return nil, nil, err
			}
			excludes = append(excludes, abs)
			continue
		}

		abs, err := filepath.Abs(expandHome(pattern))
		if err != nil {
			return nil, nil, err
		}

		if !hasMeta(abs) {
			if _, err := os.Lstat(abs); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, nil, err
			}
			if _, ok := seen[abs]; !ok {
				seen[abs] = struct{}{}
				roots = append(roots, abs)
			}
			continue
		}

		matches, err := doublestar.FilepathGlob(abs)
		if err != nil {
			return nil, nil, fmt.Errorf("expand path pattern %q: %w", raw, err)
		}
		for _, m := range matches {
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				roots = append(roots, m)
			}
		}
	}

	sort.Strings(roots)
	return dropNested(roots), excludes, nil
}

// dropNested removes paths already covered by a parent path, so nothing is
// archived twice.
func dropNested(paths []string) []string {
	var out []string
	for _, p := range paths {
		nested := false
		for _, parent := range out {
			if strings.HasPrefix(p, parent+string(filepath.Separator)) {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, p)
		}
	}
	return out
}

func excluded(excludes []string, p string) bool {
	target := filepath.ToSlash(p)
	for _, pattern := range excludes {
		if ok, err := doublestar.Match(filepath.ToSlash(pattern), target); err == nil && ok {
			return true
		}
	}
	return false
}

func entryName(p string) string {
	return strings.TrimPrefix(filepath.ToSlash(p), "/")
}

func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	return filepath.Join(home, p[2:])
}

func hasMeta(p string) bool {
	return strings.ContainsAny(p, "*?[{")
}
