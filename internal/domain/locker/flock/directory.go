package flock

import (
	"os"
	"path/filepath"
)

// ResolveDirectory chooses an absolute lock directory for a blob store.
func ResolveDirectory(configured, blobRoot string) (string, error) {
	return resolveDirectory(configured, blobRoot, os.UserCacheDir)
}

func resolveDirectory(configured, blobRoot string, userCacheDir func() (string, error)) (string, error) {
	if configured != "" {
		return filepath.Abs(configured)
	}
	if blobRoot != "" {
		root, err := filepath.Abs(blobRoot)
		if err != nil {
			return "", err
		}
		return root + ".locks", nil
	}

	cache, err := userCacheDir()
	if err != nil {
		return filepath.Abs(filepath.Join(os.TempDir(), "maddy-storage-locks"))
	}
	return filepath.Abs(filepath.Join(cache, "maddy-storage", "blob-locks"))
}
