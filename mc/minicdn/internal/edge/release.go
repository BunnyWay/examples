package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"minicdn/internal/nginxconf"
	"minicdn/internal/store"
)

// A release is one complete, validated nginx configuration in its own
// directory under <CONF_DIR>/releases. <CONF_DIR>/current is a symlink to
// the release nginx serves; switching it is a single atomic rename, so
// nginx never sees a half-written configuration, and the last release
// survives restarts on the persistent volume.

const (
	releaseMetaFile = "release.json"
	keepReleases    = 5
)

// releaseMeta is stored next to each release's nginx.conf. It records what
// the purger needs to compute cache keys for the configuration nginx is
// actually serving.
type releaseMeta struct {
	ConfigVersion int64              `json:"config_version"`
	Zones         map[int64]zoneKeys `json:"zones"`
}

type zoneKeys struct {
	CacheVersion      int64 `json:"cache_version"`
	IgnoreQueryString bool  `json:"ignore_query_string"`
}

func metaFromSnapshot(snap store.Snapshot) releaseMeta {
	m := releaseMeta{ConfigVersion: snap.ConfigVersion, Zones: make(map[int64]zoneKeys)}
	for _, z := range snap.Zones {
		m.Zones[z.ID] = zoneKeys{CacheVersion: z.CacheVersion, IgnoreQueryString: z.IgnoreQueryString}
	}
	return m
}

type releases struct {
	dir string // CONF_DIR
}

func (r releases) currentLink() string { return filepath.Join(r.dir, "current") }

// mainConf is the path nginx is started with. It goes through the symlink,
// so a reload picks up whatever release is current.
func (r releases) mainConf() string { return filepath.Join(r.currentLink(), nginxconf.MainFile) }

// current returns the metadata of the current release, or ok=false if there
// is none yet.
func (r releases) current() (meta releaseMeta, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(r.currentLink(), releaseMetaFile))
	if errors.Is(err, os.ErrNotExist) {
		return releaseMeta{}, false, nil
	}
	if err != nil {
		return releaseMeta{}, false, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return releaseMeta{}, false, fmt.Errorf("read %s: %w", releaseMetaFile, err)
	}
	return meta, true, nil
}

// newDir returns a fresh, not yet existing release directory.
func (r releases) newDir(version int64) string {
	return filepath.Join(r.dir, "releases", fmt.Sprintf("v%d-%d", version, time.Now().UnixNano()))
}

// write creates dir with the rendered files and the metadata.
func (r releases) write(dir string, files []nginxconf.File, meta releaseMeta) error {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	files = append(files, nginxconf.File{Path: releaseMetaFile, Data: metaJSON, Mode: 0o644})
	for _, f := range files {
		path := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, f.Data, os.FileMode(f.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// activate atomically points the current symlink at dir.
func (r releases) activate(dir string) error {
	rel, err := filepath.Rel(r.dir, dir)
	if err != nil {
		return err
	}
	tmp := r.currentLink() + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(rel, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, r.currentLink())
}

// prune deletes all but the newest releases, never the current one, plus
// any directory left behind by a release that failed validation.
func (r releases) prune() error {
	entries, err := os.ReadDir(filepath.Join(r.dir, "releases"))
	if err != nil {
		return err
	}
	current, _ := os.Readlink(r.currentLink())
	var names []string
	for _, e := range entries {
		if e.IsDir() && filepath.Join("releases", e.Name()) != current {
			names = append(names, e.Name())
		}
	}
	// Names are v<version>-<unixnano>; sort by creation time, newest first.
	slices.SortFunc(names, func(a, b string) int {
		return strings.Compare(releaseStamp(b), releaseStamp(a))
	})
	for i, name := range names {
		if i >= keepReleases-1 {
			if err := os.RemoveAll(filepath.Join(r.dir, "releases", name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// releaseStamp returns the zero-padded creation time of a release name.
func releaseStamp(name string) string {
	_, stamp, _ := strings.Cut(name, "-")
	return fmt.Sprintf("%020s", stamp)
}
