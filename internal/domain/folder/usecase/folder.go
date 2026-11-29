package folderusecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

type repoProvider interface {
	Folder() folder.Repo
	IMAPFolder() folder.IMAPRepo
	ChangeLog() changelog.Repo
	Quota() quota.Repo
	repos.HasTx
}

type Folder struct {
	repos    repoProvider
	searcher searcher.Searcher
}

func New(repos repoProvider, searcher searcher.Searcher) Folder {
	return Folder{
		repos:    repos,
		searcher: searcher,
	}
}

type ListOpts struct {
	Filter           folder.Filter
	DescendantFilter *folder.Filter

	ReturnNamespace bool

	CheckChildren bool

	CountMsgs       bool
	CountDeleted    bool
	CountUnseen     bool
	CountSize       bool
	ReturnMaxModSeq bool // account modseq
	ReturnIMAPMeta  bool // UIDNEXT, UIDVALIDITY

	SortAsTree bool
}

type FolderData struct {
	Folder             folder.Folder
	IMAP               folder.IMAPFolder
	MatchingDescendant []folder.Folder
	Namespace          folder.Namespace

	HasChildren bool

	Msgs uint32
	Size int64

	DeletedMsgs uint32
	DeletedSize int64

	UnseenMsgs uint32

	MaxModSeq folder.ModSeq
}

func (f Folder) GetByRole(ctx context.Context, accountID uuid.UUID, role folder.Role, fallbackName string) (*folder.Folder, error) {
	roleFolder, err := f.repos.Folder().GetByAccount(ctx, accountID, folder.Filter{
		Role: &role,
	}, folder.OrderByName)
	if err != nil || len(roleFolder) == 0 {
		if err != nil && !errors.Is(err, folder.ErrNotFound) {
			return nil, fmt.Errorf("GetByRole %s: %w", role, err)
		}

		fallback, err := f.repos.Folder().GetByPath(ctx, accountID, fallbackName)
		if err != nil {
			if errors.Is(err, folder.ErrNotFound) {
				return nil, fmt.Errorf("GetByRole %s: fallback GetByPath %s: %w", role, fallbackName, err)
			}
			return nil, fmt.Errorf("GetByRole %s: %w", role, err)
		}
		return fallback, nil
	}

	return &roleFolder[0], nil
}

// matchingDescendants fetches all folders matching the filter using a single
// query and groups them by the path of each of their ancestors, so that the
// result for a folder is descendants[folder.Path].
func (f Folder) matchingDescendants(ctx context.Context, accountID uuid.UUID, filter *folder.Filter, order folder.Order) (map[string][]folder.Folder, error) {
	if filter.PathPrefix != nil {
		panic("PathPrefix not supported for descendant filtering")
	}

	matching, err := f.repos.Folder().GetByAccount(ctx, accountID, *filter, order)
	if err != nil {
		return nil, err
	}

	descendants := make(map[string][]folder.Folder)
	for _, d := range matching {
		for i := 0; i < len(d.Path); i++ {
			if d.Path[i] == folder.PathSeparator[0] {
				ancestor := d.Path[:i]
				descendants[ancestor] = append(descendants[ancestor], d)
			}
		}
	}

	return descendants, nil
}

func (f Folder) List(ctx context.Context, accountID uuid.UUID, opts *ListOpts, order folder.Order) ([]FolderData, error) {
	foundRoots, err := f.repos.Folder().GetByAccount(ctx, accountID, opts.Filter, order)
	if err != nil {
		return nil, err
	}
	if len(foundRoots) == 0 {
		return nil, nil
	}

	var hasChildren map[uuid.UUID]struct{}
	if opts.CheckChildren {
		hasChildren = make(map[uuid.UUID]struct{}, len(foundRoots))
		for _, fold := range foundRoots {
			hasChildren[fold.ParentID] = struct{}{}
		}
	}

	var imapByID map[uuid.UUID]folder.IMAPFolder
	if opts.ReturnIMAPMeta {
		ids := make([]uuid.UUID, len(foundRoots))
		for i, fold := range foundRoots {
			ids[i] = fold.ID
		}
		folders, err := f.repos.IMAPFolder().GetIMAPFolders(ctx, ids)
		if err != nil {
			return nil, fmt.Errorf("get imap folder: %w", err)
		}
		imapByID = make(map[uuid.UUID]folder.IMAPFolder, len(folders))
		for _, f := range folders {
			imapByID[f.ID] = f
		}
	}

	var folderStats, unseenStats, deletedStats searcher.SearchResult
	if opts.CountMsgs || opts.CountDeleted || opts.CountUnseen || opts.CountSize {
		rootIDs := make([]uuid.UUID, len(foundRoots))
		for i, fold := range foundRoots {
			rootIDs[i] = fold.ID
		}

		var err error
		folderStats, err = f.searcher.Search(ctx, accountID, &searcher.Cond{
			FolderIDs: rootIDs,
		}, searcher.Opts{
			ReturnCount:     opts.CountMsgs,
			ReturnTotalSize: opts.CountSize,
			GroupByFolder:   true,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to fetch folder stats: %w", err)
		}

		if opts.CountUnseen {
			unseenStats, err = f.searcher.Search(ctx, accountID, &searcher.Cond{
				FolderIDs: rootIDs,
				NoFlag:    []string{"\\Seen"},
			}, searcher.Opts{
				ReturnCount:   true,
				GroupByFolder: true,
			})
			if err != nil {
				return nil, fmt.Errorf("failed to fetch unseen stats: %w", err)
			}
		}
		if opts.CountDeleted {
			deletedStats, err = f.searcher.Search(ctx, accountID, &searcher.Cond{
				FolderIDs: rootIDs,
				Flag:      []string{"\\Deleted"},
			}, searcher.Opts{
				ReturnCount:     true,
				ReturnTotalSize: true,
				GroupByFolder:   true,
			})
			if err != nil {
				return nil, fmt.Errorf("failed to fetch unseen stats: %w", err)
			}
		}
	}

	var descendants map[string][]folder.Folder
	if opts.DescendantFilter != nil {
		descendants, err = f.matchingDescendants(ctx, accountID, opts.DescendantFilter, order)
		if err != nil {
			return nil, err
		}
	}

	dataList := make([]FolderData, len(foundRoots))
	for i, fold := range foundRoots {
		data := FolderData{
			Folder: fold,
		}

		if descendants != nil {
			data.MatchingDescendant = descendants[fold.Path]
		}

		if opts.CheckChildren {
			if _, ok := hasChildren[fold.ID]; ok {
				data.HasChildren = true
			} else {
				// TODO: Consider caching here as it is rather expensive to check every time.
				cnt, err := f.repos.Folder().CountByAccount(ctx, accountID, folder.Filter{
					ParentID: &fold.ID,
				})
				if err != nil {
					return nil, err
				}
				data.HasChildren = cnt != 0
			}
		}

		if opts.CountMsgs {
			data.Msgs = folderStats.ByFolder[fold.ID].Count
		}
		if opts.CountDeleted {
			data.DeletedMsgs = deletedStats.ByFolder[fold.ID].Count
			data.DeletedSize = deletedStats.ByFolder[fold.ID].TotalSize
		}
		if opts.CountUnseen {
			data.UnseenMsgs = unseenStats.ByFolder[fold.ID].Count
		}
		if opts.CountSize {
			data.Size = folderStats.ByFolder[fold.ID].TotalSize
		}
		if opts.ReturnIMAPMeta {
			var ok bool
			data.IMAP, ok = imapByID[fold.ID]
			if !ok {
				panic("missing imapByID value")
			}
		}

		dataList[i] = data
	}

	if opts.ReturnMaxModSeq {
		modSeq, err := f.repos.IMAPFolder().LastModSeq(ctx, accountID)
		if err != nil {
			return nil, fmt.Errorf("last modseq: %w", err)
		}
		for i := range dataList {
			dataList[i].MaxModSeq = modSeq
		}
	}

	if opts.SortAsTree {
		folder.SortAsTree(dataList, func(e *FolderData) *folder.Folder {
			return &e.Folder
		}, order.Compare)
	}

	return dataList, nil
}

func (f Folder) Create(ctx context.Context, accountID uuid.UUID, path string, role folder.Role, createParent bool) (*folder.Folder, error) {
	var parent *folder.Folder
	name := path
	if strings.Contains(path, folder.PathSeparator) {
		parentPath := path[:strings.LastIndex(path, folder.PathSeparator)]
		name = path[len(parentPath)+1:]
		var err error
		parent, err = f.repos.Folder().GetByPath(ctx, accountID, parentPath)
		if err != nil {
			if !errors.Is(err, folder.ErrNotFound) {
				return nil, err
			}

			if !createParent {
				return nil, storeerrors.NotExistsError{Text: "parent folder does not exist"}
			}

			// TODO: Limit recursion
			parent, err = f.Create(ctx, accountID, parentPath, folder.RoleNone, createParent)
			if err != nil {
				return nil, err
			}
		}
	}

	newFolder, err := folder.NewFolder(parent, accountID, name, role)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("new folder: %w", err)}
	}

	if err := f.repos.Folder().Create(ctx, newFolder); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("create: %w", err)}
	}

	if _, err := f.repos.IMAPFolder().CreateIMAPFolders(ctx, newFolder.ID); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("create imap: %w", err)}
	}

	contextlib.Logger(ctx).Info("created folder", zap.Stringer("id", newFolder.ID), zap.String("path", path))

	return newFolder, nil
}

func (f Folder) Rename(ctx context.Context, accountID uuid.UUID, oldPath, newPath string, createParent bool) ([]folder.RenamedFolder, error) {
	if oldPath == newPath {
		return nil, nil
	}
	if strings.HasPrefix(newPath, oldPath+folder.PathSeparator) {
		return nil, storeerrors.LogicError{Text: "cannot move folder into itself"}
	}

	log := contextlib.Logger(ctx)

	var oldParent *folder.Folder
	oldName := oldPath
	if strings.Contains(oldPath, folder.PathSeparator) {
		parentPath := oldPath[:strings.LastIndex(oldPath, folder.PathSeparator)]
		oldName = oldPath[len(parentPath)+1:]
		var err error
		oldParent, err = f.repos.Folder().GetByPath(ctx, accountID, parentPath)
		if err != nil {
			return nil, err
		}
	}

	var newParent *folder.Folder
	newName := newPath
	if strings.Contains(newPath, folder.PathSeparator) {
		parentPath := newPath[:strings.LastIndex(newPath, folder.PathSeparator)]
		newName = newPath[len(parentPath)+1:]
		var err error
		newParent, err = f.repos.Folder().GetByPath(ctx, accountID, parentPath)
		if err != nil {
			if !errors.Is(err, folder.ErrNotFound) {
				return nil, err
			}

			if !createParent {
				return nil, storeerrors.NotExistsError{Text: "parent folder does not exist"}
			}

			// TODO: Limit recursion
			newParent, err = f.Create(ctx, accountID, parentPath, folder.RoleNone, createParent)
			if err != nil {
				return nil, err
			}
		}
	}

	renamed, err := f.repos.Folder().RenameMove(
		ctx, accountID,
		oldParent, newParent,
		oldName, newName,
	)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("renamemove: %w", err)}
	}

	for _, r := range renamed {
		log.Info("renamed folder",
			zap.String("old_path", r.OldPath),
			zap.String("new_path", r.NewPath),
			zap.Stringer("folder_id", r.ID),
		)
	}

	return renamed, nil
}

func (f Folder) Delete(ctx context.Context, accountID uuid.UUID, recursive bool, path string) ([]folder.DeletedFolder, error) {
	var deleted []folder.DeletedFolder

	// The release must measure the entries before the delete and subtract them
	// in the same transaction. Measuring afterwards is impossible (the rows are
	// gone) and recomputing the account total is not an option (it would lose
	// updates from concurrent writers).
	err := f.repos.Tx(ctx, nil, func(ctx context.Context, r repos.Repos) error {
		ids, err := f.subtreeIDs(ctx, r.Folder(), accountID, path, recursive)
		if err != nil {
			return err
		}

		count, size, err := r.Folder().EntryTotals(ctx, ids)
		if err != nil {
			return fmt.Errorf("measure folder entries: %w", err)
		}

		if recursive {
			deleted, err = r.Folder().DeleteTree(ctx, accountID, path)
		} else {
			var single *folder.Folder
			single, err = r.Folder().GetByPath(ctx, accountID, path)
			if err == nil {
				deleted = []folder.DeletedFolder{{ID: single.ID, Path: single.Path}}
				err = r.Folder().Delete(ctx, single.ID)
			}
		}
		if err != nil {
			return err
		}

		if err := r.Quota().RemoveUsage(ctx, accountID, quota.UsageDelta{
			MessagesCount: count,
			StorageBytes:  size,
		}); err != nil {
			return fmt.Errorf("release quota usage: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, folder := range deleted {
		contextlib.Logger(ctx).Info("deleted folder", zap.Stringer("id", folder.ID), zap.String("path", folder.Path))
	}

	return deleted, nil
}

// subtreeIDs resolves the folders that Delete will remove: the folder itself
// for a non-recursive delete, plus all descendants for a recursive one.
func (f Folder) subtreeIDs(
	ctx context.Context, repo folder.Repo, accountID uuid.UUID, path string, recursive bool,
) ([]uuid.UUID, error) {
	root, err := repo.GetByPath(ctx, accountID, path)
	if err != nil {
		return nil, err
	}

	ids := []uuid.UUID{root.ID}
	if !recursive {
		// The parent_id constraint is DEFERRABLE INITIALLY DEFERRED, so a
		// delete that violates it only fails at COMMIT, where the error is no
		// longer attributable to this call and no longer maps to
		// ErrHasChildren. Check for children here instead.
		children, err := repo.GetByAccount(ctx, accountID, folder.Filter{ParentID: &root.ID}, folder.OrderBySortOrder)
		if err != nil {
			return nil, fmt.Errorf("list children of %q: %w", path, err)
		}
		if len(children) != 0 {
			return nil, folder.ErrHasChildren
		}
		return ids, nil
	}

	descendants, err := repo.GetByAccount(ctx, accountID, folder.Filter{ParentPath: &path}, folder.OrderBySortOrder)
	if err != nil {
		return nil, fmt.Errorf("list descendants of %q: %w", path, err)
	}

	for _, desc := range descendants {
		ids = append(ids, desc.ID)
	}

	return ids, nil
}

func (f Folder) Subscribe(ctx context.Context, accountID uuid.UUID, path string) error {
	fold, err := f.repos.Folder().GetByPath(ctx, accountID, path)
	if err != nil {
		return err
	}

	fold.SetSubscribed(true)

	if err := f.repos.Folder().Update(ctx, fold); err != nil {
		return err
	}
	return nil
}

func (f Folder) Unsubscribe(ctx context.Context, accountID uuid.UUID, path string) error {
	fold, err := f.repos.Folder().GetByPath(ctx, accountID, path)
	if err != nil {
		return err
	}

	fold.SetSubscribed(false)

	if err := f.repos.Folder().Update(ctx, fold); err != nil {
		return err
	}
	return nil
}
