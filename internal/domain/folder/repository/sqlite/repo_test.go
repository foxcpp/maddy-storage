package foldersqlite_test

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	db   sqlcommon.DB
	rc   repos.Container
	d    fixtureDialect
	repo folder.Repo
	imap folder.IMAPRepo
	acct *account.Account
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	db, rc := testrepos.New(t)

	d := dialectFor(t, db) // "sqlite" or "postgres", from testrepos.DBImplementation()
	f := &fixture{
		t:    t,
		ctx:  ctx,
		db:   db,
		rc:   rc,
		d:    d,
		repo: rc.Folder(),
		imap: rc.IMAPFolder(),
	}
	f.acct = f.newAccount("test")

	return f
}

func (f *fixture) newAccount(name string) *account.Account {
	f.t.Helper()

	acct, err := account.NewAccount(name)
	require.NoError(f.t, err)
	require.NoError(f.t, f.rc.Account().Create(f.ctx, acct))

	return acct
}

// mkFolder creates a folder under parent (nil for root) and returns it as
// stored.
func (f *fixture) mkFolder(acct *account.Account, parent *folder.Folder, name string) *folder.Folder {
	f.t.Helper()

	fld, err := folder.NewFolder(parent, acct.ID, name, folder.RoleNone)
	require.NoError(f.t, err)
	require.NoError(f.t, f.repo.Create(f.ctx, fld))

	got, err := f.repo.GetByID(f.ctx, fld.ID)
	require.NoError(f.t, err)

	return got
}

func (f *fixture) mkMessage(modSeq uint64) uuid.UUID {
	f.t.Helper()

	return f.d.MKMessage(f.t, f.ctx, modSeq, 0)
}

func (f *fixture) setMessageModSeq(id uuid.UUID, modSeq uint64) {
	f.t.Helper()

	f.d.SetMessageModSeq(f.t, f.ctx, id, modSeq)
}

func (f *fixture) addFlag(msgID uuid.UUID, flag string) {
	f.t.Helper()

	f.d.AddFlag(f.t, f.ctx, msgID, flag)
}

// mkEntries creates n entries with UIDs and modseqs 1..n, each pointing to
// its own message. Returns message IDs, indexed by UID-1.
func (f *fixture) mkEntries(fld *folder.Folder, n int) []uuid.UUID {
	f.t.Helper()

	ids := make([]uuid.UUID, n)
	ents := make([]folder.Entry, n)
	for i := range ids {
		ids[i] = f.mkMessage(uint64(i + 1))
		ents[i] = folder.NewEntry(fld.ID, ids[i], uint32(i+1), folder.ModSeq(i+1), time.Now())
	}
	require.NoError(f.t, f.repo.CreateEntry(f.ctx, ents...))

	return ids
}

// mkEntry stores a message and links it into fld with the given UID and modseq.
// Unlike mkEntries, the modseq is not tied to the UID, so tests can check that
// a lower modseq does not lower a counter.
func (f *fixture) mkEntry(fld *folder.Folder, uid uint32, modSeq folder.ModSeq) folder.Entry {
	f.t.Helper()

	ent := folder.NewEntry(fld.ID, f.mkMessage(uint64(modSeq)), uid, modSeq, time.Now())
	require.NoError(f.t, f.repo.CreateEntry(f.ctx, ent))

	return ent
}

// mkIMAPFolder creates a folder together with its imap_folders row. mkFolder
// alone does not create it; the folder use case does that as a separate step,
// and the entry writers raise highest_modseq on it.
func (f *fixture) mkIMAPFolder(name string) *folder.Folder {
	f.t.Helper()

	fld := f.mkFolder(f.acct, nil, name)
	_, err := f.imap.CreateIMAPFolders(f.ctx, fld.ID)
	require.NoError(f.t, err)

	return fld
}

func (f *fixture) highestModSeq(fld *folder.Folder) folder.ModSeq {
	f.t.Helper()

	got, err := f.imap.GetIMAPFolder(f.ctx, fld.ID)
	require.NoError(f.t, err)

	return got.HighestModSeq
}

// allPaths lists paths of all folders of the default account, sorted.
func (f *fixture) allPaths() []string {
	f.t.Helper()

	all, err := f.repo.GetByAccount(f.ctx, f.acct.ID, folder.Filter{}, folder.OrderByName)
	require.NoError(f.t, err)

	res := paths(all)
	sort.Strings(res)
	return res
}

func paths(fs []folder.Folder) []string {
	res := make([]string, len(fs))
	for i, f := range fs {
		res[i] = f.Path
	}
	return res
}

func uids(es []folder.Entry) []uint32 {
	res := make([]uint32, len(es))
	for i, e := range es {
		res[i] = e.IMAPUID
	}
	return res
}

func requireErrIs[T error](t *testing.T, err error, want T) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, want)
	require.Equal(t, want.Error(), err.Error())
}

func TestFolder_CreateGet(t *testing.T) {
	f := newFixture(t)

	root := f.mkFolder(f.acct, nil, "root")

	fld, err := folder.NewFolder(root, f.acct.ID, "child", folder.RoleArchive)
	require.NoError(t, err)
	fld.Subscribed = true
	fld.SortOrder = 7
	fld.Metadata_ = metadata.New()
	fld.Metadata_.Set("k", "v")
	require.NoError(t, f.repo.Create(f.ctx, fld))

	for name, get := range map[string]func() (*folder.Folder, error){
		"GetByID":   func() (*folder.Folder, error) { return f.repo.GetByID(f.ctx, fld.ID) },
		"GetByPath": func() (*folder.Folder, error) { return f.repo.GetByPath(f.ctx, f.acct.ID, "root/child") },
	} {
		t.Run(name, func(t *testing.T) {
			got, err := get()
			require.NoError(t, err)

			require.Equal(t, fld.ID, got.ID)
			require.Equal(t, root.ID, got.ParentID)
			require.Equal(t, f.acct.ID, got.AccountID)
			require.Equal(t, "child", got.Name)
			require.Equal(t, "root/child", got.Path)
			require.Equal(t, folder.RoleArchive, got.Role)
			require.True(t, got.Subscribed)
			require.Equal(t, uint(7), got.SortOrder)
			require.Equal(t, fld.Metadata_, got.Metadata_)
			require.WithinDuration(t, fld.CreatedAt, got.CreatedAt, time.Millisecond)
			require.WithinDuration(t, fld.UpdatedAt, got.UpdatedAt, time.Millisecond)
			require.Equal(t, got.UpdatedAt, got.InitialUpdatedAt)
		})
	}

	t.Run("root has no parent and no role", func(t *testing.T) {
		require.False(t, root.HasParent())
		require.Equal(t, folder.RoleNone, root.Role)
		require.False(t, root.Subscribed)
	})
}

func TestFolder_GetNotFound(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.GetByID(f.ctx, uuid.NewV7())
	require.ErrorIs(t, err, folder.ErrNotFound)

	_, err = f.repo.GetByPath(f.ctx, f.acct.ID, "nope")
	require.ErrorIs(t, err, folder.ErrNotFound)

	f.mkFolder(f.acct, nil, "exists")
	other := f.newAccount("other")
	_, err = f.repo.GetByPath(f.ctx, other.ID, "exists")
	require.ErrorIs(t, err, folder.ErrNotFound, "path lookup must be scoped to account")
}

func TestFolder_CreateErrors(t *testing.T) {
	f := newFixture(t)

	root := f.mkFolder(f.acct, nil, "root")

	t.Run("duplicate path", func(t *testing.T) {
		dup, err := folder.NewFolder(nil, f.acct.ID, "root", folder.RoleNone)
		require.NoError(t, err)
		require.ErrorIs(t, f.repo.Create(f.ctx, dup), folder.ErrAlreadyExists)
	})

	t.Run("same path in another account is fine", func(t *testing.T) {
		other := f.newAccount("other")
		f.mkFolder(other, nil, "root")
	})

	t.Run("missing account", func(t *testing.T) {
		orphan, err := folder.NewFolder(nil, uuid.NewV7(), "x", folder.RoleNone)
		require.NoError(t, err)
		requireErrIs(t, f.repo.Create(f.ctx, orphan), storeerrors.LogicError{Text: "user account does not exist"})
	})

	t.Run("missing parent", func(t *testing.T) {
		missing := *root
		missing.ID = uuid.NewV7()
		child, err := folder.NewFolder(&missing, f.acct.ID, "x", folder.RoleNone)
		require.NoError(t, err)
		requireErrIs(t, f.repo.Create(f.ctx, child), storeerrors.LogicError{Text: "parent folder does not exist"})
	})
}

func TestFolder_Update(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, "a")

	fld.SetSubscribed(true)
	fld.SetRole(folder.RoleJunk)
	require.NoError(t, f.repo.Update(f.ctx, fld))

	got, err := f.repo.GetByID(f.ctx, fld.ID)
	require.NoError(t, err)
	require.True(t, got.Subscribed)
	require.Equal(t, folder.RoleJunk, got.Role)

	t.Run("clear role and unsubscribe", func(t *testing.T) {
		got.SetSubscribed(false)
		got.SetRole(folder.RoleNone)
		require.NoError(t, f.repo.Update(f.ctx, got))

		again, err := f.repo.GetByID(f.ctx, fld.ID)
		require.NoError(t, err)
		require.False(t, again.Subscribed)
		require.Equal(t, folder.RoleNone, again.Role)
	})

	t.Run("stale snapshot", func(t *testing.T) {
		stale := *got
		stale.InitialUpdatedAt = got.InitialUpdatedAt.Add(-time.Hour)
		require.ErrorIs(t, f.repo.Update(f.ctx, &stale), folder.ErrNotFound)
	})

	t.Run("missing", func(t *testing.T) {
		ghost := *got
		ghost.ID = uuid.NewV7()
		require.ErrorIs(t, f.repo.Update(f.ctx, &ghost), folder.ErrNotFound)
	})
}

func TestFolder_Delete(t *testing.T) {
	f := newFixture(t)

	parent := f.mkFolder(f.acct, nil, "p")
	child := f.mkFolder(f.acct, parent, "c")

	require.ErrorIs(t, f.repo.Delete(f.ctx, parent.ID), folder.ErrHasChildren)

	require.NoError(t, f.repo.Delete(f.ctx, child.ID))
	_, err := f.repo.GetByID(f.ctx, child.ID)
	require.ErrorIs(t, err, folder.ErrNotFound)

	require.NoError(t, f.repo.Delete(f.ctx, parent.ID))

	require.NoError(t, f.repo.Delete(f.ctx, uuid.NewV7()), "deleting missing folder is not an error")
}

// nolint:goconst // Lots of repeated strings in folder names
func TestFolder_GetByAccount(t *testing.T) {
	f := newFixture(t)

	inbox := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	time.Sleep(2 * time.Millisecond) // space-out writes a bit so CreatedAt sorting stays deterministic with reduced precision
	work := f.mkFolder(f.acct, nil, "Work")
	time.Sleep(2 * time.Millisecond)
	f.mkFolder(f.acct, work, "Proj_100%")
	time.Sleep(2 * time.Millisecond)
	archive := f.mkFolder(f.acct, work, "archive")

	inbox.SetRole(folder.RoleInbox)
	inbox.SetSubscribed(true)
	require.NoError(t, f.repo.Update(f.ctx, inbox))

	archive.SetRole(folder.RoleArchive)
	require.NoError(t, f.repo.Update(f.ctx, archive))

	other := f.newAccount("other")
	f.mkFolder(other, nil, "Foreign")

	re := regexp.MustCompile

	cases := []struct {
		name   string
		filter folder.Filter
		order  folder.Order
		want   []string
	}{
		// Ordering is by folder name (folder.FolderINBOX < "Proj_100%" < "Work" < "archive"), not path.
		{"all by name", folder.Filter{}, folder.OrderByName,
			[]string{folder.FolderINBOX, "Work/Proj_100%", "Work", "Work/archive"}},
		{"all by name desc", folder.Filter{}, folder.OrderByNameDesc,
			[]string{"Work/archive", "Work", "Work/Proj_100%", folder.FolderINBOX}},
		{"all by created", folder.Filter{}, folder.OrderByCreatedAt,
			[]string{folder.FolderINBOX, "Work", "Work/Proj_100%", "Work/archive"}},
		{"all by created desc", folder.Filter{}, folder.OrderByCreatedAtDesc,
			[]string{"Work/archive", "Work/Proj_100%", "Work", folder.FolderINBOX}},
		// All sort orders are equal (Update does not persist it), falls back to name.
		{"all by sort order", folder.Filter{}, folder.OrderBySortOrder,
			[]string{folder.FolderINBOX, "Work/Proj_100%", "Work", "Work/archive"}},
		{"name contains", folder.Filter{NameContains: new("roj_1")}, folder.OrderByName,
			[]string{"Work/Proj_100%"}},
		{"name contains escapes percent", folder.Filter{NameContains: new("0%")}, folder.OrderByName,
			[]string{"Work/Proj_100%"}},
		{"name contains percent no match", folder.Filter{NameContains: new("%rk")}, folder.OrderByName,
			nil},
		{"exact path", folder.Filter{Path: new("Work")}, folder.OrderByName,
			[]string{"Work"}},
		{"path prefix", folder.Filter{PathPrefix: new("Work/")}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work/archive"}},
		{"parent id", folder.Filter{ParentID: &work.ID}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work/archive"}},
		{"parent path", folder.Filter{ParentPath: new("Work")}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work/archive"}},
		{"subscribed", folder.Filter{Subscribed: new(true)}, folder.OrderByName,
			[]string{folder.FolderINBOX}},
		{"not subscribed", folder.Filter{Subscribed: new(false)}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work", "Work/archive"}},
		{"has role", folder.Filter{HasRole: new(true)}, folder.OrderByName,
			[]string{folder.FolderINBOX, "Work/archive"}},
		{"no role", folder.Filter{HasRole: new(false)}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work"}},
		{"role", folder.Filter{Role: new(folder.RoleArchive)}, folder.OrderByName,
			[]string{"Work/archive"}},
		{"regex prefix", folder.Filter{PathRegex: []*regexp.Regexp{re(`^Work/.*$`)}}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work/archive"}},
		// XXX: Unanchored patterns (e.g. `ive$`) are not covered: the literal prefix
		// of the regexp is applied as a path prefix in SQL, so they match nothing.
		// Callers only pass anchored patterns.
		{"regex anchored literal", folder.Filter{PathRegex: []*regexp.Regexp{re(`^Work$`)}}, folder.OrderByName,
			[]string{"Work"}},
		{"regex with filter", folder.Filter{PathRegex: []*regexp.Regexp{re(`^Work`)}, HasRole: new(true)}, folder.OrderByName,
			[]string{"Work/archive"}},
		{"several regexes, no duplicates", folder.Filter{PathRegex: []*regexp.Regexp{re(`^Work`), re(`^Work/`), re(`^INBOX$`)}}, folder.OrderByName,
			[]string{"Work/Proj_100%", "Work", "Work/archive", folder.FolderINBOX}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := f.repo.GetByAccount(f.ctx, f.acct.ID, c.filter, c.order)
			require.NoError(t, err)
			if c.want == nil {
				require.Empty(t, got)
			} else {
				require.Equal(t, c.want, paths(got))
			}

			cnt, err := f.repo.CountByAccount(f.ctx, f.acct.ID, c.filter)
			require.NoError(t, err)
			require.Equal(t, len(c.want), cnt)
		})
	}

	t.Run("returns all fields", func(t *testing.T) {
		got, err := f.repo.GetByAccount(f.ctx, f.acct.ID, folder.Filter{Path: new("Work/archive")}, folder.OrderByName)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, archive.ID, got[0].ID)
		require.Equal(t, work.ID, got[0].ParentID)
		require.Equal(t, folder.RoleArchive, got[0].Role)
	})

	t.Run("other account is isolated", func(t *testing.T) {
		got, err := f.repo.GetByAccount(f.ctx, other.ID, folder.Filter{}, folder.OrderByName)
		require.NoError(t, err)
		require.Equal(t, []string{"Foreign"}, paths(got))
	})
}

func TestFolder_RenameMove(t *testing.T) {
	f := newFixture(t)

	a := f.mkFolder(f.acct, nil, "a")
	b := f.mkFolder(f.acct, a, "b")
	c := f.mkFolder(f.acct, b, "c")
	dst := f.mkFolder(f.acct, nil, "dst")

	other := f.newAccount("other")
	foreign := f.mkFolder(other, nil, "a")
	foreignChild := f.mkFolder(other, foreign, "b")

	sorted := func(rs []folder.RenamedFolder) []folder.RenamedFolder {
		sort.Slice(rs, func(i, j int) bool { return rs[i].OldPath < rs[j].OldPath })
		return rs
	}

	t.Run("rename root with subtree", func(t *testing.T) {
		got, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "a", "z")
		require.NoError(t, err)

		require.Equal(t, []folder.RenamedFolder{
			{ID: a.ID, OldPath: "a", NewPath: "z"},
			{ID: b.ID, OldPath: "a/b", NewPath: "z/b"},
			{ID: c.ID, OldPath: "a/b/c", NewPath: "z/b/c"},
		}, sorted(got))

		require.Equal(t, []string{"dst", "z", "z/b", "z/b/c"}, f.allPaths())
	})

	t.Run("other account untouched", func(t *testing.T) {
		got, err := f.repo.GetByID(f.ctx, foreign.ID)
		require.NoError(t, err)
		require.Equal(t, "a", got.Path)

		got, err = f.repo.GetByID(f.ctx, foreignChild.ID)
		require.NoError(t, err)
		require.Equal(t, "a/b", got.Path)
	})

	t.Run("move under another parent", func(t *testing.T) {
		z, err := f.repo.GetByPath(f.ctx, f.acct.ID, "z")
		require.NoError(t, err)

		got, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, dst, "z", "moved")
		require.NoError(t, err)
		require.Len(t, got, 3)
		require.Equal(t, []folder.RenamedFolder{
			{ID: z.ID, OldPath: "z", NewPath: "dst/moved"},
		}, []folder.RenamedFolder{sorted(got)[0]})

		moved, err := f.repo.GetByID(f.ctx, z.ID)
		require.NoError(t, err)
		require.Equal(t, dst.ID, moved.ParentID)
		require.Equal(t, "moved", moved.Name)

		require.Equal(t, []string{"dst", "dst/moved", "dst/moved/b", "dst/moved/b/c"}, f.allPaths())
	})

	t.Run("move back to root from non-root parent", func(t *testing.T) {
		moved, err := f.repo.GetByPath(f.ctx, f.acct.ID, "dst/moved")
		require.NoError(t, err)

		got, err := f.repo.RenameMove(f.ctx, f.acct.ID, dst, nil, "moved", "root-again")
		require.NoError(t, err)
		require.Len(t, got, 3)

		back, err := f.repo.GetByID(f.ctx, moved.ID)
		require.NoError(t, err)
		require.False(t, back.HasParent())
		require.Equal(t, "root-again", back.Path)
	})

	t.Run("missing", func(t *testing.T) {
		_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "nope", "x")
		require.ErrorIs(t, err, folder.ErrNotFound)
	})

	t.Run("target exists", func(t *testing.T) {
		_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "dst", "root-again")
		require.ErrorIs(t, err, folder.ErrAlreadyExists)
	})

	t.Run("missing target parent", func(t *testing.T) {
		ghost := *dst
		ghost.ID = uuid.NewV7()
		_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, &ghost, "dst", "x")
		requireErrIs(t, err, storeerrors.NotExistsError{Text: "parent folder does not exist"})
	})
}

// TestSubtreeMatchesCaseVariant pins the ILIKE requirement (design D5): a
// subtree rename issued for "Work" must also rewrite descendants whose stored
// path differs only in case.
//
// Two root folders "Work" and "work" coexist because the uniqueness constraint
// is on (parent_id, name) and parent_id is NULL for both -- NULLs are distinct
// in both backends. The rename matches Work/% and, on SQLite (case-insensitive
// LIKE) and on PostgreSQL (ILIKE), also reaches work/other and work/other/leaf.
//
// Exactly five rows move, not the whole "work" branch: the case-variant ROOT
// "work" is a sibling of "Work" (its path is "work", which "Work/%" does not
// match) and is intentionally left behind, while its two descendants match the
// prefix. The grandchildren on both sides ("Work/Sub/Deep" and
// "work/other/leaf") make a direct-children-only rewrite fail rather than pass
// by accident.
func TestSubtreeMatchesCaseVariant(t *testing.T) {
	f := newFixture(t)

	work := f.mkFolder(f.acct, nil, "Work")
	sub := f.mkFolder(f.acct, work, "Sub") // "Work/Sub"
	f.mkFolder(f.acct, sub, "Deep")        // "Work/Sub/Deep"

	lower := f.mkFolder(f.acct, nil, "work") // case-variant root
	other := f.mkFolder(f.acct, lower, "other")
	f.mkFolder(f.acct, other, "leaf") // "work/other/leaf", grandchild of the variant

	// RenameMove("Work", "Renamed") must move the Work branch and the
	// case-variant branch's descendants; the "work" root itself is a sibling
	// and stays put.
	_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "Work", "Renamed")
	require.NoError(t, err)

	got, err := f.repo.GetByAccount(f.ctx, f.acct.ID, folder.Filter{PathPrefix: new("Renamed")}, folder.OrderByName)
	require.NoError(t, err)
	require.Len(t, got, 5, "a subtree move must reach descendants whose stored path differs only in case")
}

func TestFolder_RenameMove_LikeWildcardsInPath(t *testing.T) {
	f := newFixture(t)

	f.mkFolder(f.acct, f.mkFolder(f.acct, nil, "100%"), "child")
	// "100%" LIKE-pattern would match this one if '%' wasn't escaped.
	f.mkFolder(f.acct, f.mkFolder(f.acct, nil, "1000"), "child")

	_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "100%", "pct")
	require.NoError(t, err)

	require.Equal(t, []string{"1000", "1000/child", "pct", "pct/child"}, f.allPaths())
}

// LIKE wildcards in folder names must not match unrelated folders.
func TestFolder_RenameMove_UnderscoreIsNotWildcard(t *testing.T) {
	f := newFixture(t)

	f.mkFolder(f.acct, f.mkFolder(f.acct, nil, "a_b"), "child")
	f.mkFolder(f.acct, f.mkFolder(f.acct, nil, "aXb"), "child")

	_, err := f.repo.RenameMove(f.ctx, f.acct.ID, nil, nil, "a_b", "q")
	require.NoError(t, err)

	require.Equal(t, []string{"aXb", "aXb/child", "q", "q/child"}, f.allPaths())
}

func TestFolder_GetByAccount_UnderscoreIsNotWildcard(t *testing.T) {
	f := newFixture(t)

	f.mkFolder(f.acct, nil, "a_b")
	f.mkFolder(f.acct, nil, "aXb")

	got, err := f.repo.GetByAccount(f.ctx, f.acct.ID, folder.Filter{NameContains: new("a_b")}, folder.OrderByName)
	require.NoError(t, err)
	require.Equal(t, []string{"a_b"}, paths(got))

	got, err = f.repo.GetByAccount(f.ctx, f.acct.ID, folder.Filter{PathPrefix: new("a_")}, folder.OrderByName)
	require.NoError(t, err)
	require.Equal(t, []string{"a_b"}, paths(got))
}

func TestFolder_DeleteTree(t *testing.T) {
	f := newFixture(t)

	a := f.mkFolder(f.acct, nil, "a")
	f.mkFolder(f.acct, nil, "ab") // shares prefix with "a" but is not in its tree
	f.mkFolder(f.acct, nil, "keep")

	other := f.newAccount("other")
	foreign := f.mkFolder(other, nil, "a")
	foreignChild := f.mkFolder(other, foreign, "b")

	got, err := f.repo.DeleteTree(f.ctx, f.acct.ID, "a")
	require.NoError(t, err)
	require.Equal(t, []folder.DeletedFolder{{ID: a.ID, Path: "a"}}, got)

	require.Equal(t, []string{"ab", "keep"}, f.allPaths())

	t.Run("other account untouched", func(t *testing.T) {
		_, err := f.repo.GetByID(f.ctx, foreign.ID)
		require.NoError(t, err)
		_, err = f.repo.GetByID(f.ctx, foreignChild.ID)
		require.NoError(t, err)
	})

	t.Run("missing root deletes nothing", func(t *testing.T) {
		got, err := f.repo.DeleteTree(f.ctx, f.acct.ID, "nope")
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

func TestFolder_DeleteTree_WithChildren(t *testing.T) {
	f := newFixture(t)

	a := f.mkFolder(f.acct, nil, "a")
	b := f.mkFolder(f.acct, a, "b")
	c := f.mkFolder(f.acct, b, "c")

	got, err := f.repo.DeleteTree(f.ctx, f.acct.ID, "a")
	require.NoError(t, err)

	sort.Slice(got, func(i, j int) bool { return got[i].Path < got[j].Path })
	require.Equal(t, []folder.DeletedFolder{
		{ID: a.ID, Path: "a"},
		{ID: b.ID, Path: "a/b"},
		{ID: c.ID, Path: "a/b/c"},
	}, got)
	require.Empty(t, f.allPaths())
}

func TestFolder_Tx(t *testing.T) {
	f := newFixture(t)

	errRollback := storeerrors.LogicError{Text: "rollback"}

	err := f.repo.Tx(f.ctx, false, func(tx folder.Repo) error {
		fld, err := folder.NewFolder(nil, f.acct.ID, "tx", folder.RoleNone)
		require.NoError(t, err)
		require.NoError(t, tx.Create(f.ctx, fld))

		got, err := tx.GetByPath(f.ctx, f.acct.ID, "tx")
		require.NoError(t, err, "tx must see own writes")
		require.Equal(t, fld.ID, got.ID)

		return errRollback
	})
	require.ErrorIs(t, err, errRollback)

	_, err = f.repo.GetByPath(f.ctx, f.acct.ID, "tx")
	require.ErrorIs(t, err, folder.ErrNotFound, "rolled back")

	err = f.repo.Tx(f.ctx, false, func(tx folder.Repo) error {
		fld, err := folder.NewFolder(nil, f.acct.ID, "tx", folder.RoleNone)
		require.NoError(t, err)
		return tx.Create(f.ctx, fld)
	})
	require.NoError(t, err)

	_, err = f.repo.GetByPath(f.ctx, f.acct.ID, "tx")
	require.NoError(t, err, "committed")
}

func TestEntry_CreateAndGetByRange(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	other := f.mkFolder(f.acct, nil, "Other")
	ids := f.mkEntries(fld, 6)
	f.mkEntries(other, 2)

	t.Run("fields", func(t *testing.T) {
		got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{Values: []uint32{3}}, false)
		require.NoError(t, err)
		require.Len(t, got, 1)

		require.Equal(t, fld.ID, got[0].FolderID)
		require.Equal(t, ids[2], got[0].MsgID)
		require.Equal(t, uint32(3), got[0].IMAPUID)
		require.Equal(t, folder.ModSeq(3), got[0].ModSeq)
		require.Equal(t, folder.ModSeq(3), got[0].CreatedAtModSeq)
		require.Zero(t, got[0].SeqNum)
		require.False(t, got[0].CreatedAt.IsZero())
		require.True(t, got[0].DeletedAt.IsZero())
	})

	cases := []struct {
		name string
		rng  folder.Range
		want []uint32
	}{
		{"values", folder.Range{Values: []uint32{5, 1}}, []uint32{1, 5}},
		{"interval", folder.Range{Intervals: []folder.NumInterval{{Since: 2, Until: 4}}}, []uint32{2, 3, 4}},
		{"values and intervals", folder.Range{
			Values:    []uint32{1},
			Intervals: []folder.NumInterval{{Since: 5, Until: 6}},
		}, []uint32{1, 5, 6}},
		{"several intervals", folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 2}, {Since: 4, Until: 4}}}, []uint32{1, 2, 4}},
		{"no match", folder.Range{Values: []uint32{99}}, nil},
		{"other folder not leaked", folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 100}}}, []uint32{1, 2, 3, 4, 5, 6}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, c.rng, false)
			require.NoError(t, err)
			if c.want == nil {
				require.Empty(t, got)
			} else {
				require.Equal(t, c.want, uids(got))
			}

			cnt, err := f.repo.CountEntryByRange(f.ctx, fld.ID, c.rng)
			require.NoError(t, err)
			require.Equal(t, len(c.want), cnt)
		})
	}

	t.Run("dangling folder", func(t *testing.T) {
		err := f.repo.CreateEntry(f.ctx, folder.NewEntry(uuid.NewV7(), ids[0], 1, 1, time.Now()))
		require.ErrorIs(t, err, folder.ErrDanglingEntry)
	})

	t.Run("dangling message", func(t *testing.T) {
		err := f.repo.CreateEntry(f.ctx, folder.NewEntry(fld.ID, uuid.NewV7(), 77, 1, time.Now()))
		require.ErrorIs(t, err, folder.ErrDanglingEntry)
	})
}

func TestEntry_GetByRange_SeqNum(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	f.mkEntries(fld, 5)

	// Expunge UID 2 at modseq 10: sequence numbers at modseq >= 10 shift.
	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{f.entryMsg(fld, 2)}, 10)
	require.NoError(t, err)

	t.Run("returnSeq at the latest state", func(t *testing.T) {
		got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{
			Intervals: []folder.NumInterval{{Since: 1, Until: 100}},
			At:        &folder.ModSeqState{CreatesAt: 10},
		}, true)
		require.NoError(t, err)
		require.Equal(t, []uint32{1, 3, 4, 5}, uids(got))
		seqs := make([]uint32, len(got))
		for i, e := range got {
			seqs[i] = e.SeqNum
		}
		require.Equal(t, []uint32{1, 2, 3, 4}, seqs)
	})

	t.Run("seqnum range", func(t *testing.T) {
		got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{
			Intervals: []folder.NumInterval{{Since: 2, Until: 3}},
			SeqNum:    true,
			At:        &folder.ModSeqState{CreatesAt: 10},
		}, false)
		require.NoError(t, err)
		require.Equal(t, []uint32{3, 4}, uids(got))

		cnt, err := f.repo.CountEntryByRange(f.ctx, fld.ID, folder.Range{
			Intervals: []folder.NumInterval{{Since: 2, Until: 3}},
			SeqNum:    true,
			At:        &folder.ModSeqState{CreatesAt: 10},
		})
		require.NoError(t, err)
		require.Equal(t, 2, cnt)
	})

	t.Run("seqnum values", func(t *testing.T) {
		got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{
			Values: []uint32{1, 4},
			SeqNum: true,
			At:     &folder.ModSeqState{CreatesAt: 10},
		}, true)
		require.NoError(t, err)
		require.Equal(t, []uint32{1, 5}, uids(got))
	})

	t.Run("requires At", func(t *testing.T) {
		require.Panics(t, func() {
			_, _ = f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{
				Values: []uint32{1},
				SeqNum: true,
			}, false)
		})
	})
}

// entryMsg returns the message ID of the entry with the given UID.
func (f *fixture) entryMsg(fld *folder.Folder, uid uint32) uuid.UUID {
	f.t.Helper()

	got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{Values: []uint32{uid}}, false)
	require.NoError(f.t, err)
	require.Len(f.t, got, 1)

	return got[0].MsgID
}

func TestEntry_GetByRange_AtSnapshot(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	f.mkEntries(fld, 4) // UIDs 1..4 created at modseq 1..4

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{f.entryMsg(fld, 1)}, 6)
	require.NoError(t, err)

	all := folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 100}}}

	cases := []struct {
		name string
		at   *folder.ModSeqState
		want []uint32
	}{
		{"no snapshot hides deleted", nil, []uint32{2, 3, 4}},
		{"before deletion sees it, before later creates", &folder.ModSeqState{CreatesAt: 3}, []uint32{1, 2, 3}},
		{name: "after deletion", at: &folder.ModSeqState{CreatesAt: 6}, want: []uint32{2, 3, 4}},
		{"deletes snapshot lags", &folder.ModSeqState{CreatesAt: 6, DeletesAt: 5}, []uint32{1, 2, 3, 4}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := all
			r.At = c.at

			got, err := f.repo.GetEntryByRange(f.ctx, fld.ID, r, false)
			require.NoError(t, err)
			require.Equal(t, c.want, uids(got))

			cnt, err := f.repo.CountEntryByRange(f.ctx, fld.ID, r)
			require.NoError(t, err)
			require.Equal(t, len(c.want), cnt)
		})
	}
}

func TestEntry_GetByIDs(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 4)

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, ids[3:], 9)
	require.NoError(t, err)

	got, err := f.repo.GetEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ids[0], ids[2], ids[3], uuid.NewV7()})
	require.NoError(t, err)

	sort.Slice(got, func(i, j int) bool { return got[i].IMAPUID < got[j].IMAPUID })
	require.Equal(t, []uint32{1, 3}, uids(got), "deleted and unknown are skipped")
	require.Equal(t, ids[0], got[0].MsgID)
}

func TestEntry_DeleteByIDs(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 4)

	got, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ids[1], ids[2], uuid.NewV7()}, 20)
	require.NoError(t, err)

	sort.Slice(got, func(i, j int) bool { return got[i].IMAPUID < got[j].IMAPUID })
	require.Equal(t, []uint32{2, 3}, uids(got))
	for _, e := range got {
		require.Equal(t, fld.ID, e.FolderID)
		require.Equal(t, folder.ModSeq(20), e.DeletedAtModSeq)
		require.False(t, e.DeletedAt.IsZero())
	}

	left, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 9}}}, false)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 4}, uids(left))

	t.Run("already deleted are skipped", func(t *testing.T) {
		got, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ids[1]}, 21)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

func TestEntry_DeleteByRange(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	f.mkEntries(fld, 5)

	got, err := f.repo.DeleteEntryByRange(f.ctx, fld.ID, folder.Range{
		Intervals: []folder.NumInterval{{Since: 2, Until: 3}},
		Values:    []uint32{5},
	}, false, 0)
	require.NoError(t, err)
	require.Equal(t, []uint32{2, 3, 5}, func() []uint32 {
		u := uids(got)
		slices.Sort(u)
		return u
	}())

	left, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 9}}}, false)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 4}, uids(left))
}

func TestEntry_ReplaceEntries(t *testing.T) {
	f := newFixture(t)

	src := f.mkFolder(f.acct, nil, "src")
	dst := f.mkFolder(f.acct, nil, "dst")
	ids := f.mkEntries(src, 3)

	old, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Values: []uint32{1, 2}}, false)
	require.NoError(t, err)

	moved := make([]folder.Entry, len(old))
	for i, e := range old {
		moved[i] = folder.NewEntry(dst.ID, e.MsgID, uint32(10+i), 30, time.Now())
	}
	require.NoError(t, f.repo.ReplaceEntries(f.ctx, old, moved, 30))

	left, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 9}}}, false)
	require.NoError(t, err)
	require.Equal(t, []uint32{3}, uids(left))

	got, err := f.repo.GetEntryByRange(f.ctx, dst.ID, folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 99}}}, false)
	require.NoError(t, err)
	require.Equal(t, []uint32{10, 11}, uids(got))
	require.Equal(t, ids[0], got[0].MsgID)

	deleted, err := f.repo.DeletedEntries(f.ctx, src.ID, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, uids(deleted))
	for _, e := range deleted {
		require.Equal(t, folder.ModSeq(30), e.DeletedAtModSeq, "tombstone carries the move modseq")
	}

	t.Run("rolls back as a whole", func(t *testing.T) {
		before, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Values: []uint32{3}}, false)
		require.NoError(t, err)
		require.Len(t, before, 1)

		bad := folder.NewEntry(uuid.NewV7(), before[0].MsgID, 1, 31, time.Now()) // dangling folder
		err = f.repo.ReplaceEntries(f.ctx, before, []folder.Entry{bad}, 31)
		require.Error(t, err)

		after, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Values: []uint32{3}}, false)
		require.NoError(t, err)
		require.Len(t, after, 1, "old entry must not be tombstoned when the new one fails")
	})
}

func TestEntry_TouchEntries(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 3) // modseq 1, 2, 3

	got, err := f.repo.TouchEntries(f.ctx, fld.ID, []uuid.UUID{ids[0], ids[2]}, 2)
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]folder.ModSeq{
		ids[0]: 2, // raised
		ids[2]: 3, // never lowered
	}, got)

	ents, err := f.repo.GetEntryByRange(f.ctx, fld.ID, folder.Range{Intervals: []folder.NumInterval{{Since: 1, Until: 9}}}, false)
	require.NoError(t, err)
	require.Equal(t, folder.ModSeq(2), ents[0].ModSeq)
	require.Equal(t, folder.ModSeq(2), ents[1].ModSeq, "untouched")
	require.Equal(t, folder.ModSeq(3), ents[2].ModSeq)

	empty, err := f.repo.TouchEntries(f.ctx, fld.ID, nil, 5)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestEntry_HighestModSeqRaisedByCreateEntry(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)

	f.mkEntry(fld, 1, 4)

	require.Equal(t, folder.ModSeq(4), f.highestModSeq(fld))
}

func TestEntry_HighestModSeqRaisedForEveryFolderOfABatch(t *testing.T) {
	f := newFixture(t)
	a := f.mkIMAPFolder(folder.FolderINBOX)
	b := f.mkIMAPFolder("Archive")
	c := f.mkIMAPFolder("Other")

	ents := []folder.Entry{
		folder.NewEntry(a.ID, f.mkMessage(3), 1, 3, time.Now()),
		folder.NewEntry(b.ID, f.mkMessage(8), 1, 8, time.Now()),
		folder.NewEntry(c.ID, f.mkMessage(10), 1, 10, time.Now()),
	}
	require.NoError(t, f.repo.CreateEntry(f.ctx, ents...))

	// A batch is one operation under one allocated modseq in every real caller,
	// so the writers use a single max for the whole batch. That is a sound upper
	// bound: each folder must be at least its own entry's modseq, and the batch's
	// highest modseq is the floor for all of them.
	for i, fld := range []*folder.Folder{a, b, c} {
		got := f.highestModSeq(fld)
		require.GreaterOrEqual(t, got, ents[i].ModSeq, "folder %d must be at least its entry's modseq", i)
		require.Equal(t, folder.ModSeq(10), got, "the batch max floors every folder")
	}
}

func TestEntry_HighestModSeqNeverLowered(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)

	f.mkEntry(fld, 1, 9)
	f.mkEntry(fld, 2, 5)

	require.Equal(t, folder.ModSeq(9), f.highestModSeq(fld))
}

func TestEntry_HighestModSeqRaisedByExpunge(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)
	ent := f.mkEntry(fld, 1, 9)

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ent.MsgID}, 10)
	require.NoError(t, err)

	require.Equal(t, folder.ModSeq(10), f.highestModSeq(fld))
}

// An expunge that affects nothing must not advance HIGHESTMODSEQ: the client
// would re-fetch and learn nothing.
func TestEntry_HighestModSeqUnchangedByNoOpExpunge(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)
	ent := f.mkEntry(fld, 1, 9)

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ent.MsgID}, 10)
	require.NoError(t, err)

	got, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, []uuid.UUID{ent.MsgID, uuid.NewV7()}, 20)
	require.NoError(t, err)
	require.Empty(t, got)

	require.Equal(t, folder.ModSeq(10), f.highestModSeq(fld))

	t.Run("range", func(t *testing.T) {
		got, err := f.repo.DeleteEntryByRange(f.ctx, fld.ID, folder.Range{Values: []uint32{1}}, false, 21)
		require.NoError(t, err)
		require.Empty(t, got)

		got, err = f.repo.DeleteEntryByRange(f.ctx, fld.ID, folder.Range{Values: []uint32{99}}, false, 22)
		require.NoError(t, err)
		require.Empty(t, got)

		require.Equal(t, folder.ModSeq(10), f.highestModSeq(fld))
	})
}

func TestEntry_HighestModSeqRaisedByDeleteEntryByRange(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)
	f.mkEntry(fld, 1, 4)
	f.mkEntry(fld, 2, 5)

	got, err := f.repo.DeleteEntryByRange(f.ctx, fld.ID, folder.Range{Values: []uint32{1}}, false, 7)
	require.NoError(t, err)
	require.Len(t, got, 1)

	require.Equal(t, folder.ModSeq(7), f.highestModSeq(fld))
}

func TestEntry_HighestModSeqRaisedByTouchEntries(t *testing.T) {
	f := newFixture(t)
	fld := f.mkIMAPFolder(folder.FolderINBOX)
	ent := f.mkEntry(fld, 1, 4)

	touched, err := f.repo.TouchEntries(f.ctx, fld.ID, []uuid.UUID{ent.MsgID}, 6)
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]folder.ModSeq{ent.MsgID: 6}, touched)

	require.Equal(t, folder.ModSeq(6), f.highestModSeq(fld))

	t.Run("lower modseq does not lower", func(t *testing.T) {
		_, err := f.repo.TouchEntries(f.ctx, fld.ID, []uuid.UUID{ent.MsgID}, 5)
		require.NoError(t, err)

		require.Equal(t, folder.ModSeq(6), f.highestModSeq(fld))
	})
}

// ReplaceEntries is MOVE: the source folder's entries are tombstoned and the
// target folder receives new ones under the same modseq, so both counters move.
func TestEntry_HighestModSeqRaisedByReplaceEntries(t *testing.T) {
	f := newFixture(t)
	src := f.mkIMAPFolder("src")
	dst := f.mkIMAPFolder("dst")
	f.mkEntry(src, 1, 4)

	old, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Values: []uint32{1}}, false)
	require.NoError(t, err)
	require.Len(t, old, 1)

	moved := []folder.Entry{folder.NewEntry(dst.ID, old[0].MsgID, 1, 9, time.Now())}
	require.NoError(t, f.repo.ReplaceEntries(f.ctx, old, moved, 9))

	require.Equal(t, folder.ModSeq(9), f.highestModSeq(src))
	require.Equal(t, folder.ModSeq(9), f.highestModSeq(dst))
}

// A replace whose old entries are already tombstoned (or which tombstones
// nothing) must not advance the source counter; only the insert matters.
func TestEntry_HighestModSeqUnchangedByNoOpTombstone(t *testing.T) {
	f := newFixture(t)
	src := f.mkIMAPFolder("src")
	dst := f.mkIMAPFolder("dst")
	f.mkEntry(src, 1, 4)

	old, err := f.repo.GetEntryByRange(f.ctx, src.ID, folder.Range{Values: []uint32{1}}, false)
	require.NoError(t, err)
	require.Len(t, old, 1)

	require.NoError(t, f.repo.ReplaceEntries(f.ctx, old, nil, 6))
	require.Equal(t, folder.ModSeq(6), f.highestModSeq(src))

	// old[0] is already tombstoned from the call above, so this replace affects
	// no row in src; only dst gets a new entry.
	again := []folder.Entry{folder.NewEntry(dst.ID, old[0].MsgID, 1, 8, time.Now())}
	require.NoError(t, f.repo.ReplaceEntries(f.ctx, old, again, 8))

	require.Equal(t, folder.ModSeq(6), f.highestModSeq(src))
	require.Equal(t, folder.ModSeq(8), f.highestModSeq(dst))
}

func TestEntry_DeletedEntries(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 4)

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, ids[:3], 9)
	require.NoError(t, err)

	got, err := f.repo.DeletedEntries(f.ctx, fld.ID, time.Now().Add(time.Hour), 2)
	require.NoError(t, err)
	require.Len(t, got, 2, "limit")
	for _, e := range got {
		require.False(t, e.DeletedAt.IsZero())
	}

	all, err := f.repo.DeletedEntries(f.ctx, fld.ID, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, all, 3)

	none, err := f.repo.DeletedEntries(f.ctx, fld.ID, time.Now().Add(-time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, none, "only tombstones older than the threshold")
}

// TestEntry_PurgeDeletedEntries covers the permanent removal of expired
// tombstones that the cleanup sweep performs. It must remove exactly the rows
// matching folder, UID and cutoff, and report the rows it removed so the caller
// can decide message ownership from the same decision.
func TestEntry_PurgeDeletedEntries(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	other := f.mkFolder(f.acct, nil, "other")
	ids := f.mkEntries(fld, 4)
	otherIDs := f.mkEntries(other, 1)

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, ids[:3], 9)
	require.NoError(t, err)
	_, err = f.repo.DeleteEntryByIDs(f.ctx, other.ID, otherIDs, 9)
	require.NoError(t, err)

	old, err := f.repo.DeletedEntries(f.ctx, fld.ID, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, old, 3)

	// Move one tombstone past the retention while leaving the rest fresh.
	f.d.BackdateEntryDeletedAt(f.t, f.ctx, fld.ID, old[0].IMAPUID, time.Now().Add(-2*time.Hour))

	cutoff := time.Now().Add(-time.Hour)
	got, err := f.repo.PurgeDeletedEntries(f.ctx, fld.ID, []uint32{old[0].IMAPUID, old[1].IMAPUID}, cutoff)
	require.NoError(t, err)
	require.Len(t, got, 1, "only the expired tombstone is purged")
	require.Equal(t, old[0].IMAPUID, got[0].IMAPUID)
	require.Equal(t, fld.ID, got[0].FolderID)
	require.Equal(t, ids[0], got[0].MsgID)

	left, err := f.repo.DeletedEntries(f.ctx, fld.ID, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []uint32{old[1].IMAPUID, old[2].IMAPUID}, uids(left),
		"fresh tombstones must be preserved")

	otherLeft, err := f.repo.DeletedEntries(f.ctx, other.ID, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, otherLeft, 1, "another folder's tombstones must not be touched")

	purged, err := f.repo.PurgeDeletedEntries(f.ctx, fld.ID, []uint32{old[0].IMAPUID}, cutoff)
	require.NoError(t, err)
	require.Empty(t, purged, "a purged entry is gone for good")

	empty, err := f.repo.PurgeDeletedEntries(f.ctx, fld.ID, nil, cutoff)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestEntry_UsedFlags(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 3)

	f.addFlag(ids[0], `\Seen`)
	f.addFlag(ids[1], `\Seen`)
	f.addFlag(ids[1], "$custom")
	f.addFlag(ids[2], "$deleted-only")

	_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, ids[2:], 9)
	require.NoError(t, err)

	got, err := f.repo.UsedFlags(f.ctx, fld.ID, &folder.ModSeqState{CreatesAt: 3})
	require.NoError(t, err)

	set := map[string]struct{}{}
	for _, fl := range got {
		set[fl] = struct{}{}
	}
	require.Equal(t, map[string]struct{}{`\Seen`: {}, "$custom": {}}, set)
}

func TestIMAP_Folders(t *testing.T) {
	f := newFixture(t)

	a := f.mkFolder(f.acct, nil, "a")
	b := f.mkFolder(f.acct, nil, "b")

	created, err := f.imap.CreateIMAPFolders(f.ctx, a.ID, b.ID)
	require.NoError(t, err)
	require.Len(t, created, 2)
	require.Equal(t, a.ID, created[0].ID)
	require.Equal(t, uint32(1), created[0].UIDNext)
	require.NotZero(t, created[0].UIDValidity)

	got, err := f.imap.GetIMAPFolder(f.ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, created[0], got)

	many, err := f.imap.GetIMAPFolders(f.ctx, []uuid.UUID{a.ID, b.ID, uuid.NewV7()})
	require.NoError(t, err)
	require.ElementsMatch(t, created, many)

	_, err = f.imap.GetIMAPFolder(f.ctx, uuid.NewV7())
	require.ErrorIs(t, err, folder.ErrNotFound)

	t.Run("NextUID", func(t *testing.T) {
		got, err := f.imap.NextUID(f.ctx, a.ID, 3)
		require.NoError(t, err)
		require.Equal(t, []uint32{1, 2, 3}, got)

		got, err = f.imap.NextUID(f.ctx, a.ID, 1)
		require.NoError(t, err)
		require.Equal(t, []uint32{4}, got)

		info, err := f.imap.GetIMAPFolder(f.ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, uint32(5), info.UIDNext)

		other, err := f.imap.GetIMAPFolder(f.ctx, b.ID)
		require.NoError(t, err)
		require.Equal(t, uint32(1), other.UIDNext, "counters are per folder")

		require.Panics(t, func() { _, _ = f.imap.NextUID(f.ctx, a.ID, 0) })
	})

	t.Run("NextUID missing folder", func(t *testing.T) {
		_, err := f.imap.NextUID(f.ctx, uuid.NewV7(), 1)
		require.ErrorIs(t, err, folder.ErrNotFound)
	})
}

func TestIMAP_ModSeq(t *testing.T) {
	f := newFixture(t)
	other := f.newAccount("other")

	got, err := f.imap.LastModSeq(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Zero(t, got, "no changes yet")

	for want := folder.ModSeq(1); want <= 3; want++ {
		got, err := f.imap.NextModSeq(f.ctx, f.acct.ID)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	got, err = f.imap.LastModSeq(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, folder.ModSeq(3), got)

	got, err = f.imap.LastModSeq(f.ctx, other.ID)
	require.NoError(t, err)
	require.Zero(t, got, "counters are per account")
}

func TestWatcher_Sync(t *testing.T) {
	f := newFixture(t)
	w := f.d.NewWatcher(time.Millisecond, 10)

	fld := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	ids := f.mkEntries(fld, 4) // entry/message modseq 1..4

	byUID := func(chs []folder.EntryChange) map[uint32]folder.EntryChange {
		m := map[uint32]folder.EntryChange{}
		for _, c := range chs {
			switch {
			case c.New != nil:
				m[c.New.IMAPUID] = c
			case c.Deleted != nil:
				m[c.Deleted.IMAPUID] = c
			case c.Updated != nil:
				m[c.Updated.IMAPUID] = c
			}
		}
		return m
	}

	t.Run("none", func(t *testing.T) {
		got, err := w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{}, folder.ChangeNone)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("new", func(t *testing.T) {
		got, err := w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{CreatesAt: 2, DeletesAt: 2}, folder.ChangeNewMessage)
		require.NoError(t, err)
		require.Len(t, got, 2)

		require.NotNil(t, got[0].New)
		require.Equal(t, uint32(3), got[0].New.IMAPUID)
		// SeqNum is only computed for Deleted entries: the IMAP layer ignores it
		// for new messages (the seqnum of an entry created after the client's
		// snapshot is wrong until the same batch's EXPUNGEs are applied) and
		// recomputes it for FETCH results.
		require.Zero(t, got[0].New.SeqNum)
		require.Equal(t, ids[2], got[0].New.MsgID)
		require.Equal(t, folder.ModSeq(3), got[0].At)

		require.NotNil(t, got[1].New)
		require.Equal(t, uint32(4), got[1].New.IMAPUID)
		require.Zero(t, got[1].New.SeqNum)
	})

	t.Run("deleted", func(t *testing.T) {
		_, err := f.repo.DeleteEntryByIDs(f.ctx, fld.ID, ids[1:2], 7)
		require.NoError(t, err)

		got, err := w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{CreatesAt: 4, DeletesAt: 4}, folder.ChangeMessageDeleted)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.NotNil(t, got[0].Deleted)
		require.Equal(t, uint32(2), got[0].Deleted.IMAPUID)
		// Ranked among all entries visible at `since` (UIDs 1-4), not among
		// the deleted subset.
		require.Equal(t, uint32(2), got[0].Deleted.SeqNum)
		require.Equal(t, folder.ModSeq(7), got[0].At)
		require.False(t, got[0].Deleted.DeletedAt.IsZero())

		got, err = w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{CreatesAt: 4, DeletesAt: 7}, folder.ChangeMessageDeleted)
		require.NoError(t, err)
		require.Empty(t, got, "already seen at deletesSince")
	})

	t.Run("updated", func(t *testing.T) {
		f.setMessageModSeq(ids[0], 9)

		// UpdatesAt is the flag-update cursor: only message modseqs above it are
		// reported.
		got, err := w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{CreatesAt: 8, UpdatesAt: 8, DeletesAt: 8}, folder.ChangeMessageUpdated)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.NotNil(t, got[0].Updated)
		require.Equal(t, uint32(1), got[0].Updated.IMAPUID)
		require.Equal(t, folder.ModSeq(9), got[0].At)
	})

	t.Run("all types", func(t *testing.T) {
		got, err := w.Sync(f.ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{}, folder.ChangeAllMessage)
		require.NoError(t, err)

		m := byUID(got)
		require.Contains(t, m, uint32(1))
		// Relative to since=0 every live entry was created after the snapshot,
		// so UID 1 is New even though its message was flag-updated later
		// (entry and message modseqs differ). It must not be reported as
		// Updated: the client has never been told it exists.
		require.NotNil(t, m[1].New)
		require.Nil(t, m[1].Updated)
		require.NotNil(t, m[3].New)
		require.NotNil(t, m[4].New)
	})

	t.Run("other folders are not reported", func(t *testing.T) {
		got, err := w.Sync(f.ctx, []uuid.UUID{uuid.NewV7()}, folder.ModSeqState{}, folder.ChangeAllMessage)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("Wait returns pending changes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
		defer cancel()

		got, err := w.Wait(ctx, []uuid.UUID{fld.ID}, folder.ModSeqState{CreatesAt: 8, UpdatesAt: 8, DeletesAt: 8}, folder.ChangeMessageUpdated)
		require.NoError(t, err)
		require.Len(t, got, 1)
	})
}

// TestWatcher_Sync_ExpungeSeqNums_PerFolder covers seqnum partitioning across
// folders in fillExpungeSeqNums: each folder's EXPUNGE positions must be ranked
// within that folder, so a deletion in a folder with a wider uid range must not
// shift or swallow the smaller folder's position.
func TestWatcher_Sync_ExpungeSeqNums_PerFolder(t *testing.T) {
	f := newFixture(t)
	w := f.d.NewWatcher(time.Millisecond, 100)

	// Both folders share UID numbering starting at 1; the other folder holds
	// the entries with the largest uids and also the largest set.
	small := f.mkFolder(f.acct, nil, folder.FolderINBOX)
	smallIDs := f.mkEntries(small, 4)

	big := f.mkFolder(f.acct, nil, "Archive")
	bigIDs := f.mkEntries(big, 8)

	// Delete UIDs 2 and 4 in the 4-entry folder and UID 7 in the 8-entry
	// folder. Two deletions in one folder are essential: with a single one the
	// uid bound equals its own position, so an over-truncating bound (one that
	// cut input below the highest deleted uid) would still yield the right
	// answer. With two, any lost prefix row shifts UID 4's rank to 3, or drops
	// it from the result and leaves SeqNum zero.
	_, err := f.repo.DeleteEntryByIDs(f.ctx, small.ID, []uuid.UUID{smallIDs[1], smallIDs[3]}, 20)
	require.NoError(t, err)
	_, err = f.repo.DeleteEntryByIDs(f.ctx, big.ID, bigIDs[6:7], 21)
	require.NoError(t, err)

	got, err := w.Sync(f.ctx, []uuid.UUID{small.ID, big.ID},
		folder.ModSeqState{CreatesAt: 8, DeletesAt: 8}, folder.ChangeMessageDeleted)
	require.NoError(t, err)
	require.Len(t, got, 3)

	seqs := map[uuid.UUID]map[uint32]uint32{}
	for _, ch := range got {
		require.NotNil(t, ch.Deleted)
		if seqs[ch.Deleted.FolderID] == nil {
			seqs[ch.Deleted.FolderID] = map[uint32]uint32{}
		}
		seqs[ch.Deleted.FolderID][ch.Deleted.IMAPUID] = ch.Deleted.SeqNum
	}
	require.Equal(t, map[uint32]uint32{2: 2, 4: 4}, seqs[small.ID], "ranked within its own folder")
	require.Equal(t, map[uint32]uint32{7: 7}, seqs[big.ID], "ranked within its own folder")
}

// mkMessageSized creates a message with a known total_size (bytes).
func (f *fixture) mkMessageSized(modSeq uint64, totalSize int64) uuid.UUID {
	f.t.Helper()

	return f.d.MKMessage(f.t, f.ctx, modSeq, totalSize)
}

func TestEntryTotals(t *testing.T) {
	f := newFixture(t)

	inbox := f.mkFolder(f.acct, nil, "INBOX")
	other := f.mkFolder(f.acct, nil, "Other")

	t.Run("empty folders total zero", func(t *testing.T) {
		count, size, err := f.repo.EntryTotals(f.ctx, []uuid.UUID{inbox.ID})
		require.NoError(t, err)
		require.Equal(t, uint32(0), count)
		require.Equal(t, uint64(0), size)
	})

	t.Run("no folder ids total zero", func(t *testing.T) {
		count, size, err := f.repo.EntryTotals(f.ctx, nil)
		require.NoError(t, err)
		require.Equal(t, uint32(0), count)
		require.Equal(t, uint64(0), size)
	})

	// Two messages in INBOX (100 + 250) and one in Other (400).
	msgs := []uuid.UUID{
		f.mkMessageSized(1, 100),
		f.mkMessageSized(2, 250),
		f.mkMessageSized(3, 400),
	}
	require.NoError(t, f.repo.CreateEntry(f.ctx,
		folder.NewEntry(inbox.ID, msgs[0], 1, 1, time.Now()),
		folder.NewEntry(inbox.ID, msgs[1], 2, 2, time.Now()),
		folder.NewEntry(other.ID, msgs[2], 1, 3, time.Now()),
	))

	t.Run("counts live entries and sums sizes", func(t *testing.T) {
		count, size, err := f.repo.EntryTotals(f.ctx, []uuid.UUID{inbox.ID})
		require.NoError(t, err)
		require.Equal(t, uint32(2), count)
		require.Equal(t, uint64(350), size)

		count, size, err = f.repo.EntryTotals(f.ctx, []uuid.UUID{inbox.ID, other.ID})
		require.NoError(t, err)
		require.Equal(t, uint32(3), count)
		require.Equal(t, uint64(750), size)
	})

	t.Run("soft-deleted entries are excluded", func(t *testing.T) {
		_, err := f.repo.DeleteEntryByIDs(f.ctx, inbox.ID, []uuid.UUID{msgs[1]}, 10)
		require.NoError(t, err)

		count, size, err := f.repo.EntryTotals(f.ctx, []uuid.UUID{inbox.ID})
		require.NoError(t, err)
		require.Equal(t, uint32(1), count)
		require.Equal(t, uint64(100), size, "the deleted message's size is no longer counted")
	})

	t.Run("unknown folder id is zero, not an error", func(t *testing.T) {
		count, size, err := f.repo.EntryTotals(f.ctx, []uuid.UUID{uuid.NewV7()})
		require.NoError(t, err)
		require.Equal(t, uint32(0), count)
		require.Equal(t, uint64(0), size)
	})
}

// TestEntry_HighestModSeqRolledBackByTx pins that a transaction which allocates
// a modseq and then rolls back leaves no trace: neither the account counter nor
// the folder high-water mark advances, and the entry insert is gone too. A
// client that saw the rolled-back number would otherwise hold a cursor nothing
// will ever match.
//
// The invalidation is PostgreSQL's to provide: the allocation and the counter
// bump both go through the caller's sqlcommon.Tx, so the rollback takes them
// together (design D1). This test is what stops a future caller from allocating
// a modseq outside the transaction that commits the change it orders.
func TestEntry_HighestModSeqRolledBackByTx(t *testing.T) {
	f := newFixture(t)
	errRollback := storeerrors.LogicError{Text: "rollback"}

	fld := f.mkIMAPFolder(folder.FolderINBOX)
	msgID := f.mkMessage(1)

	before := f.highestModSeq(fld)
	acctBefore, err := f.imap.LastModSeq(f.ctx, f.acct.ID)
	require.NoError(t, err)

	err = f.rc.Tx(f.ctx, nil, func(ctx context.Context, r repos.Repos) error {
		modSeq, err := r.IMAPFolder().NextModSeq(ctx, f.acct.ID)
		require.NoError(t, err)

		// The allocation is visible to its own transaction, otherwise the test
		// would pass for the wrong reason.
		visible, err := r.IMAPFolder().LastModSeq(ctx, f.acct.ID)
		require.NoError(t, err)
		require.Equal(t, modSeq, visible, "the allocation is visible inside its own transaction")

		require.NoError(t, r.Folder().CreateEntry(ctx, folder.NewEntry(fld.ID, msgID, 1, modSeq, time.Now())))
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)

	require.Equal(t, before, f.highestModSeq(fld),
		"the folder counter must not advance for a rolled-back change")
	acctAfter, err := f.imap.LastModSeq(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, acctBefore, acctAfter,
		"the account modseq must not advance for a rolled-back change")

	entries, err := f.repo.GetEntryByIDs(f.ctx, fld.ID, []uuid.UUID{msgID})
	require.NoError(t, err)
	require.Empty(t, entries, "the entry insert must be rolled back")
}

// TestEntry_HighestModSeqReusedAfterRollback pins the other half of the same
// scenario: after a rolled-back allocation, the next committed change gets a
// number at least as high as the one the rolled-back change would have taken.
// Reusing the freed number is fine; going backwards is not, because a client
// already holding a higher HIGHESTMODSEQ would stop seeing changes.
func TestEntry_HighestModSeqReusedAfterRollback(t *testing.T) {
	f := newFixture(t)
	errRollback := storeerrors.LogicError{Text: "rollback"}

	start, err := f.imap.LastModSeq(f.ctx, f.acct.ID)
	require.NoError(t, err)

	err = f.rc.Tx(f.ctx, nil, func(ctx context.Context, r repos.Repos) error {
		_, err := r.IMAPFolder().NextModSeq(ctx, f.acct.ID)
		require.NoError(t, err)
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)

	var committed folder.ModSeq
	err = f.rc.Tx(f.ctx, nil, func(ctx context.Context, r repos.Repos) error {
		committed, err = r.IMAPFolder().NextModSeq(ctx, f.acct.ID)
		return err
	})
	require.NoError(t, err)

	require.GreaterOrEqual(t, committed, start+1,
		"a committed allocation must reuse or exceed the freed number, never skip backwards")
}
