package blobtest

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
	"github.com/stretchr/testify/require"
)

func TestResolveBackend(t *testing.T) {
	for _, tc := range []struct {
		name      string
		flagValue string
		envValue  string
		want      string
		wantErr   string
	}{
		{name: "defaults to fs", want: backendFS},
		{name: "env selects s3", envValue: backendS3, want: backendS3},
		{name: "flag fs overrides env s3", flagValue: backendFS, envValue: backendS3, want: backendFS},
		{name: "flag s3 overrides env fs", flagValue: backendS3, envValue: backendFS, want: backendS3},
		{name: "invalid env", envValue: "bogus", wantErr: `unknown blob store "bogus"`},
		{name: "invalid flag", flagValue: "bogus", envValue: backendS3, wantErr: `unknown blob store "bogus"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveBackend(tc.flagValue, tc.envValue)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNewSelection(t *testing.T) {
	t.Run("unset selects filesystem", func(t *testing.T) {
		withSelection(t, "", nil)
		store := New(t)
		require.IsType(t, storefs.Dir{}, store)
		require.Implements(t, (*blob.RenameStore)(nil), store)
		exerciseStore(t, store)
	})

	t.Run("env s3 selects mock s3", func(t *testing.T) {
		env := backendS3
		withSelection(t, "", &env)
		store := New(t)
		require.IsType(t, &stores3.Store{}, store)
		require.NotImplements(t, (*blob.RenameStore)(nil), store,
			"the S3 store must exercise the copy fallback")
		exerciseStore(t, store)
	})

	t.Run("flag fs overrides env s3", func(t *testing.T) {
		env := backendS3
		withSelection(t, backendFS, &env)
		store := New(t)
		require.IsType(t, storefs.Dir{}, store)
		require.Implements(t, (*blob.RenameStore)(nil), store)
	})
}

func TestNewSelectionFlagPrecedence(t *testing.T) {
	if os.Getenv("BLOBTEST_SELECTION_HELPER") != "1" {
		return
	}
	store := New(t)
	switch os.Getenv("BLOBTEST_EXPECT_KIND") {
	case backendFS:
		require.IsType(t, storefs.Dir{}, store)
	case backendS3:
		require.IsType(t, &stores3.Store{}, store)
	default:
		t.Fatalf("unexpected expected kind %q", os.Getenv("BLOBTEST_EXPECT_KIND"))
	}
}

func TestNewSelectionFromEnvAndFlag(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		env    string
		expect string
	}{
		{name: "no flag or env selects fs", expect: backendFS},
		{name: "env s3 selects mock s3", env: backendS3, expect: backendS3},
		{name: "explicit flag fs overrides env s3", args: []string{"-test.blob-store=fs"}, env: backendS3, expect: backendFS},
		{name: "explicit flag s3 selects mock s3", args: []string{"-test.blob-store=s3"}, expect: backendS3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelectionHelper(t, tc.env, tc.args, tc.expect)
			require.NoErrorf(t, err, "helper output: %s", out)
		})
	}
}

func TestNewClientsSharedAndIndependent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		flagValue string
		envValue  *string
	}{
		{name: "filesystem", flagValue: backendFS},
		{name: "mock s3", envValue: ptr(backendS3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSelection(t, tc.flagValue, tc.envValue)
			clients := NewClients(t, 2)
			require.Len(t, clients, 2)

			writeObject(t, clients[0], "shared/object", "shared payload")
			require.Equal(t, "shared payload", readObject(t, clients[1], "shared/object"))

			independent := New(t)
			_, err := independent.Open(context.Background(), "shared/object")
			require.True(t, blob.IsNotFound(err), "independent fixtures must not share objects: %v", err)
		})
	}
}

func TestNewSelectionHelper(t *testing.T) {
	if os.Getenv("BLOBTEST_SELECTION_HELPER") != "1" {
		return
	}
	New(t)
}

func TestNewInvalidSelectionFails(t *testing.T) {
	out, err := runSelectionHelper(t, backendS3, []string{"-test.blob-store=bogus"}, "")
	require.Error(t, err)
	require.Contains(t, string(out), `unknown blob store "bogus"`)
}

func TestNewInvalidEnvSelectionFails(t *testing.T) {
	out, err := runSelectionHelper(t, "bogus", nil, "")
	require.Error(t, err)
	require.Contains(t, string(out), `unknown blob store "bogus"`)
}

func runSelectionHelper(t *testing.T, env string, args []string, expect string) ([]byte, error) {
	t.Helper()

	testName := "^TestNewSelectionHelper$"
	if expect != "" {
		testName = "^TestNewSelectionFlagPrecedence$"
	}
	cmdArgs := append([]string{"-test.run=" + testName}, args...)

	cmd := exec.Command(os.Args[0], cmdArgs...)
	childEnv := []string{}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, envBlobStore+"=") {
			continue
		}
		childEnv = append(childEnv, kv)
	}
	childEnv = append(childEnv, "BLOBTEST_SELECTION_HELPER=1")
	if env != "" {
		childEnv = append(childEnv, envBlobStore+"="+env)
	}
	if expect != "" {
		childEnv = append(childEnv, "BLOBTEST_EXPECT_KIND="+expect)
	}
	cmd.Env = childEnv
	return cmd.CombinedOutput()
}

func withSelection(t *testing.T, flagValue string, envValue *string) {
	t.Helper()
	prevFlag := *flagBlobStore
	*flagBlobStore = flagValue
	t.Cleanup(func() { *flagBlobStore = prevFlag })

	if envValue != nil {
		t.Setenv(envBlobStore, *envValue)
		return
	}
	prevEnv, hadEnv := os.LookupEnv(envBlobStore)
	require.NoError(t, os.Unsetenv(envBlobStore))
	t.Cleanup(func() {
		if hadEnv {
			_ = os.Setenv(envBlobStore, prevEnv)
			return
		}
		_ = os.Unsetenv(envBlobStore)
	})
}

func exerciseStore(t *testing.T, store blob.Store) {
	t.Helper()
	writeObject(t, store, "fixture/object", "payload")
	require.Equal(t, "payload", readObject(t, store, "fixture/object"))

	require.NoError(t, store.Delete(context.Background(), "fixture/object"))
	_, err := store.Open(context.Background(), "fixture/object")
	require.True(t, blob.IsNotFound(err))
}

func writeObject(t *testing.T, store blob.Store, name, content string) {
	t.Helper()
	w, err := store.Create(context.Background(), name)
	require.NoError(t, err)
	_, err = w.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func readObject(t *testing.T, store blob.Store, name string) string {
	t.Helper()
	rc, err := store.Open(context.Background(), name)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()

	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(b)
}

func ptr(v string) *string { return &v }
