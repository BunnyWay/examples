package nginxconf

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
)

// The cache key of an object is
//
//	z<zoneID>v<cacheVersion>:<path-and-query>
//
// It leaves out scheme and host on purpose, so every hostname of a zone, over
// HTTP and HTTPS, shares one copy of each object. Bumping the cache version
// changes every key of the zone at once, which is how "purge everything"
// works without touching the disk.
//
// The renderer writes the same format into proxy_cache_key, and the purger
// uses these functions to find files on disk, so they must never drift
// apart (see the tests).

// CacheKeyPrefix returns the part of the key shared by every object of a
// zone at one cache version, e.g. "z3v7:".
func CacheKeyPrefix(zoneID, cacheVersion int64) string {
	return fmt.Sprintf("z%dv%d:", zoneID, cacheVersion)
}

// CacheKey returns the key nginx uses for requestURI (the raw path and query,
// exactly as the client sent it). With ignoreQuery the query string is
// dropped, matching the $minicdn_path map in the generated config.
func CacheKey(zoneID, cacheVersion int64, ignoreQuery bool, requestURI string) string {
	if ignoreQuery {
		requestURI, _, _ = strings.Cut(requestURI, "?")
	}
	return CacheKeyPrefix(zoneID, cacheVersion) + requestURI
}

// CacheFile returns where nginx stores the object with the given key in a
// cache created with levels=1:2: the file is named after the MD5 of the key,
// inside <last hex digit>/<the two digits before it>/.
func CacheFile(cacheDir, key string) string {
	sum := md5.Sum([]byte(key))
	name := hex.EncodeToString(sum[:])
	return filepath.Join(cacheDir, name[31:], name[29:31], name)
}
