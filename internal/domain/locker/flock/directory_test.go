package flock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func checkDirectory(t *testing.T, got string, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) || filepath.Clean(got) != got || got != want {
		t.Fatalf("directory = %q, want absolute clean %q", got, want)
	}
}

func TestResolveDirectoryUsesSiblingDefault(t *testing.T) {
	got, err := ResolveDirectory("", "/srv/mail/blobs")
	checkDirectory(t, got, err, "/srv/mail/blobs.locks")

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err = ResolveDirectory("", "relative/../blobs")
	checkDirectory(t, got, err, filepath.Join(cwd, "blobs.locks"))
}

func TestResolveDirectoryHonorsOverride(t *testing.T) {
	want := filepath.Join(t.TempDir(), "locks")
	override := filepath.Dir(want) + "/sub/../locks"
	got, err := ResolveDirectory(override, "/srv/mail/blobs")
	checkDirectory(t, got, err, want)

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err = ResolveDirectory("relative/../locks", "/srv/mail/blobs")
	checkDirectory(t, got, err, filepath.Join(cwd, "locks"))
}

func TestResolveDirectoryUsesUserCacheWithoutBlobRoot(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ResolveDirectory("", "")
	checkDirectory(t, got, err, filepath.Join(cache, "maddy-storage", "blob-locks"))
}

func TestResolveDirectoryFallsBackToTempWhenUserCacheUnavailable(t *testing.T) {
	got, err := resolveDirectory("", "", func() (string, error) {
		return "", errors.New("cache unavailable")
	})
	checkDirectory(t, got, err, filepath.Join(os.TempDir(), "maddy-storage-locks"))
}
