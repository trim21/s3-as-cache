package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/trim21/s3-as-cache/internal/archive"
	"github.com/trim21/s3-as-cache/internal/cachekey"
	"github.com/trim21/s3-as-cache/internal/store"
)

func newSaveCommand(opts Options) *cobra.Command {
	var (
		paths    []string
		metadata []string
	)

	cmd := &cobra.Command{
		Use:     "save",
		Short:   "Archive the paths and upload them under the key",
		Long:    saveDescription,
		Example: "  s3cache save --path ~/.cargo/registry --path target",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			meta, err := parseMetadata(metadata)
			if err != nil {
				return err
			}
			return runSave(cmd.Context(), opts, paths, meta)
		},
	}

	cmd.Flags().StringArrayVar(&paths, "path", nil, "file, directory or glob pattern to cache (repeatable; supports ** and !pattern)")
	cmd.Flags().StringArrayVar(&metadata, "metadata", nil, "extra S3 user metadata as key=value, for debugging (repeatable)")

	return cmd
}

const (
	userMetadataPrefix  = "user."
	cacheMetadataPrefix = "cache."
)

// parseMetadata turns --metadata prefix.key=value pairs into the metadata the
// store attaches to the object. The prefix namespaces the key: "user." is data
// for humans, "cache." is reserved for s3cache itself. Keys are lowercased
// because S3 treats user metadata keys as case insensitive and returns them
// lowercase.
func parseMetadata(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}

	metadata := make(map[string]string, len(values))
	for _, pair := range values {
		key, value, ok := strings.Cut(pair, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok || key == "" {
			return nil, usagef("--metadata %q: want prefix.key=value", pair)
		}
		if !strings.HasPrefix(key, userMetadataPrefix) && !strings.HasPrefix(key, cacheMetadataPrefix) {
			return nil, usagef("--metadata %q: the key must start with %q or %q", pair, userMetadataPrefix, cacheMetadataPrefix)
		}
		if key == userMetadataPrefix || key == cacheMetadataPrefix {
			return nil, usagef("--metadata %q: the key after the prefix must not be empty", pair)
		}
		if key == archive.MetadataVersionKey {
			return nil, usagef("--metadata %q: %s is managed by s3cache", pair, archive.MetadataVersionKey)
		}
		if strings.ContainsAny(key+value, "\x00\n\r") {
			return nil, usagef("--metadata %q must not contain control characters", pair)
		}
		metadata[key] = value
	}
	return metadata, nil
}

// withArchiveVersion stamps the object with the format version, so the next save
// can decide from a HEAD whether the stored archive is still usable.
func withArchiveVersion(metadata map[string]string) map[string]string {
	if metadata == nil {
		metadata = make(map[string]string, 1)
	}
	metadata[archive.MetadataVersionKey] = strconv.Itoa(archive.CurrentVersion)
	return metadata
}

func runSave(ctx context.Context, opts Options, paths []string, metadata map[string]string) error {
	conf, err := loadSaveSettings(newConfig())
	if err != nil {
		return err
	}

	log := newLogger(opts.Stderr, conf.quiet, conf.verbose)
	if len(paths) == 0 {
		return usagef("--path is required")
	}

	keys, err := expandKeys([]string{conf.key})
	if err != nil {
		return usagef("%s: %w", envVarName(optKey), err)
	}
	cacheKey := keys[0]
	if err := validateKey(cacheKey); err != nil {
		return err
	}
	log.debugf("saving under key %q", cacheKey)

	location, err := conf.resolve()
	if err != nil {
		return err
	}
	sess, err := openSession(opts, location, log)
	if err != nil {
		return err
	}

	objectKey := sess.prefix + cachekey.ArchiveKey(cacheKey, sess.comp.Extension())
	overwrite := conf.overwrite
	if !overwrite {
		// Probing before archiving keeps a repeated save from tarring everything
		// for nothing; Put's conditional write stays the atomic backstop.
		switch existing, err := sess.store.Head(ctx, objectKey); {
		case err == nil:
			if archive.SupportedVersion(existing.Metadata) {
				log.infof("cache entry %q already exists, not overwriting", cacheKey)
				return nil
			}
			// An archive from a newer format is unusable to this tool, so replace
			// it instead of keeping a cache entry nobody here can read.
			log.infof("cache entry %q has an unsupported archive version, replacing it", cacheKey)
			overwrite = true
		case !errors.Is(err, store.ErrNotFound):
			return failuref("check cache entry %s: %w", cacheKey, err)
		}
	}

	tmp, err := os.CreateTemp("", "s3cache-*")
	if err != nil {
		return failuref("create temporary archive: %w", err)
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()

	manifest := archive.Manifest{
		Paths:     archive.NormalizePatterns(paths),
		Platform:  conf.platform(),
		CreatedAt: time.Now().UTC(),
	}
	stats, err := archive.Create(tmp, paths, sess.comp, manifest)
	if errors.Is(err, archive.ErrNoFiles) {
		log.infof("no files matched --path, skipping cache save")
		return nil
	}
	if err != nil {
		return failuref("create archive: %w", err)
	}

	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return failuref("inspect temporary archive: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return failuref("rewind temporary archive: %w", err)
	}

	err = sess.store.Put(ctx, objectKey, tmp, size, !overwrite, withArchiveVersion(metadata))
	if errors.Is(err, store.ErrAlreadyExists) {
		log.infof("cache entry %q already exists, not overwriting", cacheKey)
		return nil
	}
	if err != nil {
		return failuref("upload archive for %s: %w", cacheKey, err)
	}

	log.infof("saved %d file(s), %s as %s, archive %s", stats.Files, humanBytes(stats.Bytes), cacheKey, humanBytes(size))
	fmt.Fprintln(opts.Stdout, cacheKey)
	return nil
}
