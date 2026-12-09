package body

import (
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// onlyExternalPart returns the single part stored as a blob, failing when the
// message has none or more than one.
func onlyExternalPart(t *testing.T, msg *message.Msg) *message.Part {
	t.Helper()

	var found *message.Part
	for i := range msg.Parts {
		if msg.Parts[i].ExternalBlobID == "" {
			continue
		}
		require.Nil(t, found, "expected exactly one external part")
		found = &msg.Parts[i]
	}
	require.NotNil(t, found, "message has no external part")
	return found
}

// paddedMultipartRootRaw builds a message whose multipart root header is padded
// past the given size, so the root is stored externally as header bytes only.
// Its subparts are valid, so the message stores successfully and the recorded
// root part can be inspected.
func paddedMultipartRootRaw(pad int, name, body string) string {
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"X-Pad: " + strings.Repeat("p", pad) + "\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"" + name + "\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"
}

// paddedRFC822MessageRaw builds a message with a message/rfc822 child whose MIME
// header is padded past the given size. Its nested message is a multipart, so
// the container part stores only the two serialized headers and the nested
// subparts are stored separately.
func paddedRFC822MessageRaw(pad int, name, body string) string {
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n" +
		"\r\n" +
		"--outer\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--outer\r\n" +
		"Content-Type: message/rfc822\r\n" +
		"X-Pad: " + strings.Repeat("p", pad) + "\r\n" +
		"\r\n" +
		"From: inner@example.com\r\n" +
		"To: inner@example.com\r\n" +
		"Subject: inner\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=inner\r\n" +
		"\r\n" +
		"--inner\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"" + name + "\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--inner--\r\n" +
		"--outer--\r\n"
}

// TestStagerMinSizeGatesDedup pins where the deduplication size threshold is
// applied. A part above the inline limit but below MinSize is stored externally
// under a private name; lowering MinSize to zero admits it under the shared
// dedup prefix.
func TestStagerMinSizeGatesDedup(t *testing.T) {
	// Above the 8 KiB inline threshold, below dedup.DefaultMinSize (16 KiB).
	body := strings.Repeat("s", 9000)
	raw := multipartRawWithAttachment(body)

	t.Run("min size zero", func(t *testing.T) {
		cfg := dedup.DefaultConfig(true)
		cfg.MinSize = 0
		stager, blobs, _ := newTestStager(t, Config{Deduplicate: cfg}, compress.Config{}, &recordingReleaser{})

		part := onlyExternalPart(t, stageRaw(t, stager, raw))

		require.True(t, strings.HasPrefix(part.ExternalBlobID, dedup.NamePrefix),
			"MinSize zero must admit even this small external part")
		require.Equal(t, []string{part.ExternalBlobID}, dedupNames(blobs))
	})

	t.Run("default min size", func(t *testing.T) {
		cfg := dedup.DefaultConfig(true)
		stager, blobs, _ := newTestStager(t, Config{Deduplicate: cfg}, compress.Config{}, &recordingReleaser{})

		part := onlyExternalPart(t, stageRaw(t, stager, raw))

		require.NotContains(t, part.ExternalBlobID, "/",
			"below the default minimum size the name stays private")
		require.Empty(t, dedupNames(blobs))
		require.Contains(t, readStoreBlob(t, blobs, part.ExternalBlobID), body)
	})
}

// TestStagerSmallPartStaysInline pins that a part below the inline threshold is
// never external, so deduplication publishes nothing for it even with MinSize
// zero.
func TestStagerSmallPartStaysInline(t *testing.T) {
	cfg := dedup.DefaultConfig(true)
	cfg.MinSize = 0
	stager, blobs, _ := newTestStager(t, Config{Deduplicate: cfg}, compress.Config{}, &recordingReleaser{})

	msg := stageRaw(t, stager, multipartRawWithAttachment(strings.Repeat("t", 100)))

	for _, p := range msg.Parts {
		require.Empty(t, p.ExternalBlobID,
			"no part of this message is large enough to be stored externally")
	}
	require.Zero(t, blobs.Len(), "deduplication must not publish a blob for an inline part")
	require.Empty(t, dedupNames(blobs))
}

// TestStagerDedupPreservesNestedPartMetadata pins that deduplication changes
// only the blob placement: every part keeps its path and Content data, and the
// parts it publishes are flagged Deduped and Created under the dedup prefix.
func TestStagerDedupPreservesNestedPartMetadata(t *testing.T) {
	body := strings.Repeat("line\r\n", 4000)
	for _, tc := range []struct{ name, raw string }{
		{"rfc822", paddedRFC822MessageRaw(20000, "x.bin", body)},
		{"multipart", paddedMultipartRootRaw(20000, "x.bin", body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dedup.DefaultConfig(true)
			cfg.AttachmentsOnly = false

			plainStager, _, _ := newTestStager(t, Config{}, compress.Config{}, &recordingReleaser{})
			dedupStager, _, _ := newTestStager(t, Config{Deduplicate: cfg}, compress.Config{}, &recordingReleaser{})

			want := stageRaw(t, plainStager, tc.raw)
			got := stageRaw(t, dedupStager, tc.raw)

			require.Len(t, got.Parts, len(want.Parts))
			external := 0
			for i, part := range got.Parts {
				require.Equal(t, want.Parts[i].Path, part.Path)
				require.Equal(t, want.Parts[i].Content, part.Content)
				if part.ExternalBlobID != "" {
					external++
					require.True(t, part.Deduped)
					require.True(t, part.Created)
					require.True(t, strings.HasPrefix(part.ExternalBlobID, dedup.NamePrefix))
				}
			}
			require.Equal(t, 2, external)
		})
	}
}
