package messageusecase

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// dedupEnv is one set of stores plus the accounts and use cases built over it.
// initDedupTestUsecase hard-wires a single use case and a single account, which
// cannot express "build a second use case over the same blob store" or "store
// into two accounts of one store" — the sharing and retroactivity scenarios.
type dedupEnv struct {
	t         *testing.T
	ctx       context.Context
	db        sqlite.DB
	container repos.Container
	searcher  searcher.Searcher
	blobs     *storememory.Store
	temp      *storememory.Store
	locker    *lockmemory.Locker
	accounts  accountusecase.Account
}

func newDedupEnv(t *testing.T) *dedupEnv {
	t.Helper()

	db, container := testrepos.Sqlite(t)
	return &dedupEnv{
		t:         t,
		ctx:       contextlib.WithLogger(context.Background(), zaptest.NewLogger(t)),
		db:        db,
		container: container,
		searcher:  searchersqlite.New(db, searchersqlite.Cfg{}),
		blobs:     storememory.New(),
		temp:      storememory.New(),
		locker:    lockmemory.New(),
		accounts:  accountusecase.NewAccount(accountusecase.Cfg{}, container, accountusecase.StubAuth{}),
	}
}

// usecase builds a use case over the env's stores with the given configuration.
func (e *dedupEnv) usecase(cfg dedup.Config) Usecase {
	e.t.Helper()

	uc, err := New(Config{Deduplicate: cfg}, e.container, e.searcher, e.blobs, e.temp, e.locker)
	require.NoError(e.t, err)
	return uc
}

func (e *dedupEnv) newAccount(name string) *account.Account {
	e.t.Helper()

	acct, err := e.accounts.Create(e.ctx, name)
	require.NoError(e.t, err)
	return acct
}

func (e *dedupEnv) folders() folderusecase.Folder {
	return folderusecase.New(e.container, e.searcher)
}

// thePart returns the part of msg at path.
func thePart(t *testing.T, msg *message.Msg, path message.Path) *message.Part {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no part at the given path")
	return nil
}

// reloadMessage re-reads msgID from the database, so nothing asserted about it
// comes from the in-memory creation path.
func reloadMessage(t *testing.T, uc Usecase, msgID uuid.UUID) *message.Msg {
	t.Helper()

	msgs, err := uc.repos.Message().GetByIDs(context.Background(), 0, message.PartialMsgFull, msgID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	return &msgs[0]
}

// tryWritePartBody renders the body of msg's part at path, the way a client reads
// the content back, handing the error back so a caller can assert on it.
func tryWritePartBody(uc Usecase, msg *message.Msg, path message.Path) (string, error) {
	var buf bytes.Buffer
	err := uc.WritePart(context.Background(), msg, path, &buf, WriteOptions{
		Specifier: PartMIME | PartBody,
	})
	return buf.String(), err
}

// writePartBody is tryWritePartBody for a read that is expected to succeed.
func writePartBody(t *testing.T, uc Usecase, msg *message.Msg, path message.Path) string {
	t.Helper()

	out, err := tryWritePartBody(uc, msg, path)
	require.NoError(t, err)
	return out
}

// inlineDispositionMessageRaw builds a multipart message whose attachment is
// marked inline rather than attachment, so only a configuration with filtering
// off admits it.
func inlineDispositionMessageRaw(name, body string) string {
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: inline; filename=\"" + name + "\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"
}

// paddedMultipartRootRaw builds a message whose multipart root header is padded
// past the given size, so the root is stored externally as header bytes only.
// It differs from deepMultipartRootRaw in one respect that matters here: its
// subparts are valid, so the message stores successfully and the recorded root
// part can be inspected.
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

// TestDedup_HeaderOnlyContainerKeepsGeneratedName backs "Header-only container
// parts stay under generated names". A container carries no Content-Disposition,
// so it is never an attachment, and the serialized header is all it stores.
//
// Both padding regimes are covered. 9000 bytes is the shape the existing
// failure fixtures use (above InlineMaxPartSize, below DefaultMinSize); 20000 is
// above DefaultMinSize as well, so eligibility alone decides the name and a
// container that wrongly became eligible would move under dedup/ instead of
// merely staying under MinSize. The second regime is what makes the scenario
// falsifiable, the first documents the common shape.
//
// The store assertion is the indirect validation: the container and the
// deduplicated attachment are two distinct objects. A container that became
// eligible would move under dedup/ and the store would hold a single entry.
func TestDedup_HeaderOnlyContainerKeepsGeneratedName(t *testing.T) {
	body := strings.Repeat("d", 20000)

	containers := []struct {
		name      string
		raw       func(pad int) string
		container message.Path
		subpart   message.Path
	}{
		{
			name:      "multipart root",
			raw:       func(pad int) string { return paddedMultipartRootRaw(pad, "a.bin", body) },
			container: message.EmptyPath(),
			subpart:   message.Path{2},
		},
		{
			name:      "rfc822 container",
			raw:       func(pad int) string { return paddedRFC822MessageRaw(pad, "a.bin", body) },
			container: message.Path{2},
			subpart:   message.Path{2, 1},
		},
	}

	for _, c := range containers {
		for _, pad := range []int{9000, 20000} {
			t.Run(fmt.Sprintf("%s pad %d", c.name, pad), func(t *testing.T) {
				env := newDedupEnv(t)
				uc := env.usecase(dedup.DefaultConfig(true))
				acct := env.newAccount("container")

				msg, err := createTestMessageRaw(t, uc, acct, c.raw(pad))
				require.NoError(t, err)

				header := thePart(t, msg, c.container)
				require.NotEmpty(t, header.ExternalBlobID,
					"the padded container header must be stored externally")
				require.NotContains(t, header.ExternalBlobID, dedup.NamePrefix,
					"a container part must keep its generated name")
				require.Contains(t, header.ExternalBlobID, acct.ID.String(),
					"the generated name is derived from the account and part IDs")

				attachment := thePart(t, msg, c.subpart)
				require.True(t, strings.HasPrefix(attachment.ExternalBlobID, dedup.NamePrefix),
					"the attachment below the container must still be deduplicated")

				require.ElementsMatch(t,
					[]string{header.ExternalBlobID, attachment.ExternalBlobID},
					storeNames(env.blobs),
					"the store must hold the generated container and the deduplicated attachment")
			})
		}
	}
}

// TestDedup_PartEligible pins all four branches of partEligible directly. Only
// the "attachment, enabled, AttachmentsOnly" path is otherwise exercised
// end-to-end, so the disabled branch, the filtering-off branch and the
// case-insensitive comparison have no other coverage.
func TestDedup_PartEligible(t *testing.T) {
	uc := newDedupEnv(t).usecase(dedup.Config{})

	disposition := func(v string) *message.Disposition {
		return &message.Disposition{Value: v}
	}

	cases := []struct {
		name string
		cfg  dedup.Config
		data *message.ContentPartData
		want bool
	}{
		{
			name: "disabled rejects an attachment",
			cfg:  dedup.Config{},
			data: &message.ContentPartData{Disposition: disposition("attachment")},
			want: false,
		},
		{
			name: "filtering off admits a part without disposition",
			cfg:  dedup.Config{Enabled: true},
			data: &message.ContentPartData{},
			want: true,
		},
		{
			name: "filtering off admits an inline part",
			cfg:  dedup.Config{Enabled: true},
			data: &message.ContentPartData{Disposition: disposition("inline")},
			want: true,
		},
		{
			name: "uppercase attachment matches case-insensitively",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{Disposition: disposition("ATTACHMENT")},
			want: true,
		},
		{
			name: "inline is rejected when only attachments count",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{Disposition: disposition("inline")},
			want: false,
		},
		{
			name: "no disposition is rejected when only attachments count",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := uc
			candidate.cfg.Deduplicate = tc.cfg
			require.Equal(t, tc.want, candidate.canDeduplicate(tc.data))
		})
	}
}

// TestDedup_FilteringOffDeduplicatesInlinePart backs "Every external part
// qualifies when filtering is off" end to end: it proves the predicate's true
// branch is reachable from the store path, which a bare unit assertion cannot.
func TestDedup_FilteringOffDeduplicatesInlinePart(t *testing.T) {
	env := newDedupEnv(t)
	cfg := dedup.DefaultConfig(true)
	cfg.AttachmentsOnly = false
	uc := env.usecase(cfg)
	acct := env.newAccount("filter_off")
	body := strings.Repeat("i", 20000)

	raw := inlineDispositionMessageRaw("x.bin", body)
	first, err := createTestMessageRaw(t, uc, acct, raw)
	require.NoError(t, err)
	second, err := createTestMessageRaw(t, uc, acct, raw)
	require.NoError(t, err)

	firstPart := externalPart(t, first)
	require.True(t, strings.HasPrefix(firstPart.ExternalBlobID, dedup.NamePrefix),
		"an inline part must be deduplicated when filtering is off")
	require.Contains(t, readBlob(t, env.blobs, firstPart.ExternalBlobID), body)
	require.Equal(t, firstPart.ExternalBlobID, externalPart(t, second).ExternalBlobID,
		"two byte-identical inline parts must share one name")
	require.Equal(t, []string{firstPart.ExternalBlobID}, dedupStoreNames(env.blobs))

	// The same message under the default filter is not deduplicated, which is
	// what makes the assertion above depend on AttachmentsOnly being false.
	filtered := env.usecase(dedup.DefaultConfig(true))
	ignored, err := createTestMessageRaw(t, filtered, acct, raw)
	require.NoError(t, err)
	require.False(t, strings.HasPrefix(externalPart(t, ignored).ExternalBlobID, dedup.NamePrefix),
		"an inline part must keep its generated name when only attachments count")
}

// TestDedup_MinSizeZeroAdmitsSmallExternalPart backs "Minimum size of zero
// admits any external part" at use-case level: a part external only because it
// is above the inline threshold is deduplicated with MinSize zero, and keeps its
// generated name with the default threshold.
func TestDedup_MinSizeZeroAdmitsSmallExternalPart(t *testing.T) {
	// Above defaultInlineMaxPartSize (8 KiB), below DefaultMinSize (16 KiB).
	body := strings.Repeat("s", 9000)

	t.Run("min size zero", func(t *testing.T) {
		env := newDedupEnv(t)
		cfg := dedup.DefaultConfig(true)
		cfg.MinSize = 0
		uc := env.usecase(cfg)

		msg := createTestMessageWithAttachment(t, uc, env.newAccount("min_zero"), "small.bin", body)
		part := externalPart(t, msg)

		require.True(t, strings.HasPrefix(part.ExternalBlobID, dedup.NamePrefix),
			"MinSize zero must admit even this small external part")
		require.Equal(t, []string{part.ExternalBlobID}, dedupStoreNames(env.blobs))
	})

	t.Run("default min size", func(t *testing.T) {
		env := newDedupEnv(t)
		uc := env.usecase(dedup.DefaultConfig(true))

		msg := createTestMessageWithAttachment(t, uc, env.newAccount("min_default"), "small.bin", body)
		part := externalPart(t, msg)

		require.NotContains(t, part.ExternalBlobID, "/",
			"below the default minimum size the name stays private")
		require.Empty(t, dedupStoreNames(env.blobs))
		require.Contains(t, readBlob(t, env.blobs, part.ExternalBlobID), body)
	})
}

// TestDedup_SmallPartStaysInline backs "Small part stays inline": a part below
// the inline threshold is never external, so deduplication must publish nothing
// for it even with MinSize zero.
func TestDedup_SmallPartStaysInline(t *testing.T) {
	env := newDedupEnv(t)
	cfg := dedup.DefaultConfig(true)
	cfg.MinSize = 0
	uc := env.usecase(cfg)

	body := strings.Repeat("t", 100)
	msg := createTestMessageWithAttachment(t, uc, env.newAccount("inline"), "tiny.bin", body)

	for _, p := range msg.Parts {
		require.Empty(t, p.ExternalBlobID,
			"no part of this message is large enough to be stored externally")
	}
	require.Zero(t, env.blobs.Len(), "deduplication must not publish a blob for an inline part")
	require.Empty(t, dedupStoreNames(env.blobs))
}

// TestDedup_UnknownHashRejectedAtConstruction backs "Unknown hash name is
// rejected at construction" at the use-case level: New must fail naming the
// hash and must not hand back a silently defaulted use case.
func TestDedup_UnknownHashRejectedAtConstruction(t *testing.T) {
	env := newDedupEnv(t)

	uc, err := New(
		Config{Deduplicate: dedup.Config{Enabled: true, Hash: "md5"}},
		env.container, env.searcher, env.blobs, env.temp,
		env.locker,
	)
	require.ErrorContains(t, err, "md5")
	require.Equal(t, Usecase{}, uc, "no partially built use case may be returned")
	require.Nil(t, uc.dedup, "a use case without a dedup service must not be usable")
}

// TestDedup_SameAttachmentInTwoAccounts backs "Same attachment in two
// accounts": one blob serves both accounts, and releasing one account's message
// leaves the other account's part readable. This is what the reference counter
// exists for.
func TestDedup_SameAttachmentInTwoAccounts(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	primary := env.newAccount("dedup_primary")
	secondary := env.newAccount("dedup_secondary")
	body := strings.Repeat("a", 20000)
	raw := attachmentMessageRaw("a.txt", body)

	primaryMsg := prepareDanglingMessage(t, uc, primary, raw)
	secondaryMsg := prepareDanglingMessage(t, uc, secondary, raw)

	primaryPart := externalPart(t, primaryMsg)
	secondaryPart := externalPart(t, secondaryMsg)
	require.Equal(t, primaryPart.ExternalBlobID, secondaryPart.ExternalBlobID,
		"accounts sharing a blob store must share byte-identical content")
	require.Equal(t, []string{primaryPart.ExternalBlobID}, dedupStoreNames(env.blobs),
		"the second account must not publish a second copy")
	content := readBlob(t, env.blobs, primaryPart.ExternalBlobID)

	// Release the first account's message through the same path deletion uses.
	deleted, _, _, err := uc.deleteMessagesWithBlobs(env.ctx, []uuid.UUID{primaryMsg.ID})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{primaryMsg.ID}, deleted)

	_, err = env.blobs.Open(env.ctx, secondaryPart.ExternalBlobID)
	require.NoError(t, err,
		"deleting one account's message must not release a blob another account references")
	require.Equal(t, content, readBlob(t, env.blobs, secondaryPart.ExternalBlobID))

	reloaded := reloadMessage(t, uc, secondaryMsg.ID)
	require.Contains(t, writePartBody(t, uc, reloaded, secondaryPart.Path), body,
		"the surviving account's part must still read back")
}

// TestDedup_MessageCopyDoesNotDuplicateBlob backs "Message copy does not
// duplicate the blob": the copy references the same blob and the store still
// holds a single copy.
func TestDedup_MessageCopyDoesNotDuplicateBlob(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("dedup_copy")
	body := strings.Repeat("a", 20000)

	orig := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	origPart := externalPart(t, orig)
	require.True(t, origPart.Deduped)
	require.True(t, origPart.Created)

	_, err := env.folders().Create(env.ctx, acct.ID, "copy", folder.RoleNone, false)
	require.NoError(t, err)

	source, err := uc.repos.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	copyData, err := uc.Copy(env.ctx, acct.ID, folder.Range{}, source.ID, "copy")
	require.NoError(t, err)
	require.Len(t, copyData.TargetEntries, 1)

	copiedPart := externalPart(t, reloadMessage(t, uc, copyData.TargetEntries[0].MsgID))
	require.Equal(t, origPart.ExternalBlobID, copiedPart.ExternalBlobID,
		"the copy must reference the original blob")
	require.Equal(t, []string{origPart.ExternalBlobID}, dedupStoreNames(env.blobs),
		"copying a message must not publish a second blob")
	require.Equal(t, 1, env.blobs.Len(), "the blob store must hold exactly one object")

	// Part.Copy() duplicates the parts, so it is the only place write-time flags
	// could be carried onto a copy. Assert what it does with them.
	inMemoryPart := externalPart(t, orig.Copy(0))
	require.True(t, inMemoryPart.Deduped, "a copy still references shared content")
	// XXX: Part.Copy() carries Created from the source, which contradicts
	// Part.Created's doc comment at internal/domain/message/message.go:142-150:
	// a copy published nothing. It is harmless because no consumer reads either
	// flag off a copied part, and neither is persisted
	// (internal/domain/message/repository/sqlite/dto.go:170-173). This
	// assertion pins today's behaviour so a future fix is a visible test change.
	require.True(t, inMemoryPart.Created,
		"Part.Copy carries the source's Created flag verbatim")

	// The flags are write-time facts and are not persisted, so a copy read back
	// from the database carries neither.
	require.False(t, copiedPart.Deduped)
	require.False(t, copiedPart.Created)
}

// TestDedup_PepperChangeStopsReuse backs "Changing the pepper stops reuse but
// preserves readability": the same content lands under a new name, and the old
// blob still reads back.
func TestDedup_PepperChangeStopsReuse(t *testing.T) {
	env := newDedupEnv(t)
	before := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("dedup_pepper")
	body := strings.Repeat("a", 20000)

	first := createTestMessageWithAttachment(t, before, acct, "a.txt", body)
	oldID := externalPart(t, first).ExternalBlobID
	require.True(t, strings.HasPrefix(oldID, dedup.NamePrefix))
	oldContent := readBlob(t, env.blobs, oldID)

	cfg := dedup.DefaultConfig(true)
	cfg.HashPepper = "OTHER-PEPPER"
	after := env.usecase(cfg)

	second := createTestMessageWithAttachment(t, after, acct, "a.txt", body)
	newID := externalPart(t, second).ExternalBlobID

	require.True(t, strings.HasPrefix(newID, dedup.NamePrefix))
	require.NotEqual(t, oldID, newID, "a different pepper must yield a different name")
	require.ElementsMatch(t, []string{oldID, newID}, dedupStoreNames(env.blobs),
		"the old blob must survive the pepper change")
	require.Equal(t, oldContent, readBlob(t, env.blobs, oldID),
		"the previously stored blob must remain readable under the old name")
	require.NotEmpty(t, readBlob(t, env.blobs, newID))

	// "Remains readable" is a claim about the message, not just about the store:
	// the part row must still name the old blob, and the body must come back
	// through it. A rewrite of the row to the new name would pass the store-level
	// assertions above.
	oldPath := externalPart(t, first).Path
	reloaded := reloadMessage(t, after, first.ID)
	require.Equal(t, oldID, thePart(t, reloaded, oldPath).ExternalBlobID,
		"a pepper change must not rewrite a stored part's name")
	require.Contains(t, writePartBody(t, after, reloaded, oldPath), body,
		"the previously stored blob must still read back through the message")
}

// TestDedup_EnablingLeavesStoredDataUntouched backs both retroactivity
// scenarios: enabling the feature rewrites nothing, and old and new
// representations of the same content coexist.
func TestDedup_EnablingLeavesStoredDataUntouched(t *testing.T) {
	env := newDedupEnv(t)
	acct := env.newAccount("dedup_retro")
	body := strings.Repeat("a", 20000)

	disabled := env.usecase(dedup.Config{})
	legacy := createTestMessageWithAttachment(t, disabled, acct, "a.txt", body)
	legacyPart := externalPart(t, legacy)
	generatedID := legacyPart.ExternalBlobID
	require.NotContains(t, generatedID, "/", "precondition: the legacy name is generated")
	require.Empty(t, dedupStoreNames(env.blobs), "precondition: nothing was deduplicated")

	enabled := env.usecase(dedup.DefaultConfig(true))
	modern := createTestMessageWithAttachment(t, enabled, acct, "a.txt", body)
	hashedID := externalPart(t, modern).ExternalBlobID
	require.True(t, strings.HasPrefix(hashedID, dedup.NamePrefix), "the new write must deduplicate")
	require.NotEqual(t, generatedID, hashedID)

	// The legacy part keeps its name in the database and stays readable.
	stored := thePart(t, reloadMessage(t, enabled, legacy.ID), legacyPart.Path)
	require.Equal(t, generatedID, stored.ExternalBlobID,
		"enabling the feature must not rewrite a stored part's name")

	// Reading the legacy part back through the enabled use case must still work.
	readBack, err := tryWritePartBody(enabled, reloadMessage(t, enabled, legacy.ID), legacyPart.Path)
	require.NoError(t, err,
		"the previously stored blob must still be readable at its generated name")
	require.Contains(t, readBack, body)

	// Both representations coexist.
	require.ElementsMatch(t, []string{generatedID, hashedID}, storeNames(env.blobs))
}
