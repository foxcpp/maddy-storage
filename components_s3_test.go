package maddystorage_test

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"

	maddystorage "github.com/foxcpp/maddy-storage"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
	"github.com/foxcpp/maddy-storage/internal/pkg/blobtest/s3mock"
	"github.com/stretchr/testify/require"
)

func TestBlobSentinelAliases(t *testing.T) {
	require.Same(t, blob.ErrPublicationUnknown, maddystorage.ErrBlobPublicationUnknown)
	require.Same(t, blob.ErrExists, maddystorage.ErrBlobExists)
	require.True(t, errors.Is(maddystorage.ErrBlobPublicationUnknown, blob.ErrPublicationUnknown))
	require.True(t, errors.Is(blob.ErrPublicationUnknown, maddystorage.ErrBlobPublicationUnknown))
	require.True(t, errors.Is(maddystorage.ErrBlobExists, blob.ErrExists))
	require.True(t, errors.Is(blob.ErrExists, maddystorage.ErrBlobExists))
}

func TestNewS3StoreValidation(t *testing.T) {
	cfg := s3mock.New(t)

	_, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{})
	require.Error(t, err, "empty config must be rejected")

	lost := maddystorage.S3StoreConfig{}
	lost.Endpoint = cfg.Endpoint
	lost.Bucket = cfg.Bucket
	lost.CredsType = "bogus"
	_, err = maddystorage.NewS3Store(lost)
	require.Error(t, err, "unknown credential provider must be rejected")

	missingEndpoint := maddystorage.S3StoreConfig{
		Bucket:    cfg.Bucket,
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
		CredsType: maddystorage.S3CredsAccessKey,
	}
	_, err = maddystorage.NewS3Store(missingEndpoint)
	require.Error(t, err, "endpoint is required")

	missingSecret := maddystorage.S3StoreConfig{
		Endpoint:  cfg.Endpoint,
		Bucket:    cfg.Bucket,
		AccessKey: cfg.AccessKey,
		CredsType: maddystorage.S3CredsAccessKey,
	}
	_, err = maddystorage.NewS3Store(missingSecret)
	require.Error(t, err, "static credentials need a secret key")
}

func TestNewS3StoreConfigForwarding(t *testing.T) {
	cfg := s3mock.New(t)

	// Default creds type uses static access key.
	store, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{
		Endpoint:  cfg.Endpoint,
		Secure:    false,
		Region:    cfg.Region,
		Bucket:    cfg.Bucket,
		Prefix:    "forwarded/",
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
	})
	require.NoError(t, err)
	require.NotNil(t, store)

	ctx := context.Background()
	w, err := store.Create(ctx, "obj")
	require.NoError(t, err)
	_, err = io.WriteString(w, "forwarded-payload")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	r, err := store.Open(ctx, "obj")
	require.NoError(t, err)
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "forwarded-payload", string(b))

	// A store configured directly with the same prefix sees the object at the
	// prefixed key, proving the root config forwarded the prefix.
	observer, err := stores3.New(stores3.Config{
		Endpoint:  cfg.Endpoint,
		Region:    cfg.Region,
		Bucket:    cfg.Bucket,
		Prefix:    "forwarded/",
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
		CredsType: stores3.CredsTypeAccessKey,
	})
	require.NoError(t, err)
	r, err = observer.Open(ctx, "obj")
	require.NoError(t, err, "object must live under the forwarded prefix")
	b, err = io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "forwarded-payload", string(b))

	require.NoError(t, store.Delete(ctx, "obj"))
	_, err = store.Open(ctx, "obj")
	require.True(t, blob.IsNotFound(err))

	// Explicit access-key provider behaves the same.
	store, err = maddystorage.NewS3Store(maddystorage.S3StoreConfig{
		Endpoint:  cfg.Endpoint,
		Bucket:    cfg.Bucket,
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
		CredsType: maddystorage.S3CredsAccessKey,
	})
	require.NoError(t, err)
	require.NotNil(t, store)
}

func TestNewS3StoreCredentialProviders(t *testing.T) {
	cfg := s3mock.New(t)

	for _, creds := range []string{
		maddystorage.S3CredsAccessKey,
		maddystorage.S3CredsFileAWS,
		maddystorage.S3CredsFileMinio,
		maddystorage.S3CredsIAM,
	} {
		t.Run(creds, func(t *testing.T) {
			store, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{
				Endpoint:  cfg.Endpoint,
				Bucket:    cfg.Bucket,
				AccessKey: cfg.AccessKey,
				SecretKey: cfg.SecretKey,
				CredsType: creds,
			})
			require.NoError(t, err)
			require.NotNil(t, store)
		})
	}

	// Real wire use via the AWS credentials file provider, without touching
	// the host environment.
	t.Run("file_aws reads configured file", func(t *testing.T) {
		dir := t.TempDir()
		credsFile := dir + "/credentials"
		require.NoError(t, os.WriteFile(credsFile, []byte("[default]\naws_access_key_id = "+cfg.AccessKey+"\naws_secret_access_key = "+cfg.SecretKey+"\n"), 0600))
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsFile)
		t.Setenv("AWS_CONFIG_FILE", dir+"/missing-config")
		t.Setenv("AWS_PROFILE", "default")

		store, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{
			Endpoint:  cfg.Endpoint,
			Bucket:    cfg.Bucket,
			CredsType: maddystorage.S3CredsFileAWS,
		})
		require.NoError(t, err)

		ctx := context.Background()
		w, err := store.Create(ctx, "from-aws-file")
		require.NoError(t, err)
		_, err = io.WriteString(w, "ok")
		require.NoError(t, err)
		require.NoError(t, w.Close())
	})

	t.Run("file_minio reads configured file", func(t *testing.T) {
		dir := t.TempDir()
		configFile := dir + "/config.json"
		content := `{"version":"10","aliases":{"s3":{"url":"http://example","accessKey":"` + cfg.AccessKey + `","secretKey":"` + cfg.SecretKey + `","api":"s3v4"}}}`
		require.NoError(t, os.WriteFile(configFile, []byte(content), 0600))
		t.Setenv("MINIO_SHARED_CREDENTIALS_FILE", configFile)
		t.Setenv("MINIO_ALIAS", "s3")

		store, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{
			Endpoint:  cfg.Endpoint,
			Bucket:    cfg.Bucket,
			CredsType: maddystorage.S3CredsFileMinio,
		})
		require.NoError(t, err)

		ctx := context.Background()
		w, err := store.Create(ctx, "from-minio-file")
		require.NoError(t, err)
		_, err = io.WriteString(w, "ok")
		require.NoError(t, err)
		require.NoError(t, w.Close())
	})
}
