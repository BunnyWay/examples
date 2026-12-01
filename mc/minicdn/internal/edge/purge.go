package edge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"minicdn/internal/nginxconf"
	"minicdn/internal/store"
)

// purgeBatch is how many purge log entries are fetched and applied at once.
// All prefix purges of a batch share one walk of the cache directory.
const purgeBatch = 200

// purgeState is the ID of the last applied purge, kept in a small file on
// the config volume so a restarted node does not re-apply (or miss) purges.
type purgeState struct {
	path string
}

// load returns the last applied purge ID, or ok=false for a new node.
func (s purgeState) load() (id int64, ok bool, err error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	id, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

func (s purgeState) save(id int64) error {
	return writeFileAtomic(s.path, []byte(strconv.FormatInt(id, 10)+"\n"))
}

// purgeView is what the purger needs from the configuration nginx is
// serving right now.
type purgeView struct {
	zones map[int64]zoneKeys
	// horizon is the newest purge ID whose effects are contained in the
	// applied configuration. A purge-all only bumps the zone's cache version,
	// so it counts as applied once that bump is live in nginx.
	horizon int64
}

// purgePlan is the result of planning one batch of the purge log.
type purgePlan struct {
	files    []string // cache files of URL purges
	prefixes []string // cache key prefixes of prefix purges
	lastID   int64    // ID to record once files and prefixes are deleted
	blocked  bool     // stopped at a purge-all that is not live yet
}

// planPurges decides what to delete for purges (ordered by ID). A purge for
// a zone that is not configured (disabled or deleted) has nothing in the
// cache under a live key and is simply skipped.
func planPurges(purges []store.Purge, view purgeView, cacheDir string) purgePlan {
	var plan purgePlan
	for _, p := range purges {
		if p.Kind == store.PurgeAll && p.ID > view.horizon {
			plan.blocked = true
			break
		}
		z, ok := view.zones[p.ZoneID]
		if ok {
			switch p.Kind {
			case store.PurgeURL:
				key := nginxconf.CacheKey(p.ZoneID, z.CacheVersion, z.IgnoreQueryString, p.Pattern)
				plan.files = append(plan.files, nginxconf.CacheFile(cacheDir, key))
			case store.PurgePrefix:
				plan.prefixes = append(plan.prefixes, nginxconf.CacheKeyPrefix(p.ZoneID, z.CacheVersion)+p.Pattern)
			case store.PurgeAll:
				// The new cache version makes the old objects unreachable;
				// nginx evicts them through inactive= and max_size=.
			}
		}
		plan.lastID = p.ID
	}
	return plan
}

// removeCacheFile deletes one cache file. nginx notices the missing file on
// the next request for it and treats it as a miss.
func removeCacheFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// purgePrefixes walks the cache and deletes every object whose key starts
// with one of prefixes. It returns how many files it deleted. nginx keeps
// adding and evicting files meanwhile, so files that vanish mid-walk are
// expected and ignored.
func purgePrefixes(ctx context.Context, cacheDir string, prefixes []string) (int, error) {
	deleted := 0
	buf := make([]byte, cacheHeaderRead)
	err := filepath.WalkDir(cacheDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() || !isCacheFileName(d.Name()) {
			return nil
		}
		key, err := readCacheKey(path, buf)
		if err != nil {
			return nil // vanished, or a file being written
		}
		for _, p := range prefixes {
			if strings.HasPrefix(key, p) {
				if removeCacheFile(path) == nil {
					deleted++
				}
				break
			}
		}
		return nil
	})
	return deleted, err
}

// cacheHeaderRead bounds how much of each cache file is read. nginx stores a
// small binary header, then "\nKEY: <key>\n", then the response headers.
// Purge patterns are at most 2 KiB, so 4 KiB always covers the key far
// enough to compare it with a prefix.
const cacheHeaderRead = 4096

var keyMarker = []byte("\nKEY: ")

// readCacheKey returns the cache key stored in an nginx cache file. A key
// longer than the bytes read is returned truncated, which is enough for
// prefix comparison.
func readCacheKey(path string, buf []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	data := buf[:n]
	i := bytes.Index(data, keyMarker)
	if i < 0 {
		return "", errors.New("no cache key")
	}
	key := data[i+len(keyMarker):]
	if j := bytes.IndexByte(key, '\n'); j >= 0 {
		key = key[:j]
	}
	return string(key), nil
}

// isCacheFileName reports whether name looks like a finished cache file
// (32 hex digits). Temporary files have a numeric suffix and are skipped.
func isCacheFileName(name string) bool {
	if len(name) != 32 {
		return false
	}
	for _, c := range []byte(name) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// writeFileAtomic replaces path with data, so a crash never leaves a
// half-written file behind.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
