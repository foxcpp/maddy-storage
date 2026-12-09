package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"slices"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

type Cfg struct {
	BatchSize int
}

type Searcher struct {
	cfg Cfg

	metaSearch searcher.Searcher
	msgRepo    message.Repo
	blobStore  blob.Store
	codec      *compress.Codec
}

func New(cfg Cfg, metaSearch searcher.Searcher, msgRepo message.Repo, bodyStore blob.Store, codec *compress.Codec) *Searcher {
	return &Searcher{
		cfg:        cfg,
		metaSearch: metaSearch,
		msgRepo:    msgRepo,
		blobStore:  bodyStore,
		codec:      codec,
	}
}

type readCloser struct {
	io.Reader
	io.Closer
}

// closerFunc adapts a function to io.Closer, so a decoder and a blob reader can
// be closed together.
type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func (s *Searcher) matchMessage(ctx context.Context, ent *searcher.FoundMsg, msg *message.Msg, bodyCond *searcher.Cond) (bool, error) {
	return searcher.Match(ctx, ent, msg, func(ctx context.Context, part *message.Part) (rc io.ReadCloser, err error) {
		// XXX: This is duplicated from usecase openPart method.

		var r io.Reader = bytes.NewReader(part.Inline)

		var inlineR io.Closer
		if len(part.Inline) != 0 && !part.Compression.IsNoop() {
			var decoded io.ReadCloser
			decoded, err = s.codec.Read(part.Compression, r)
			if err != nil {
				return nil, fmt.Errorf("decode inline part %v: %w", part.Path, err)
			}
			defer func() {
				if err != nil {
					_ = inlineR.Close()
				}
			}()

			inlineR = decoded
			r = decoded
		}

		var blobR, decodedBlobR io.Closer
		if part.ExternalBlobID != "" {
			var opened io.ReadCloser
			opened, err = s.blobStore.Open(ctx, part.ExternalBlobID)
			if err != nil {
				return nil, storeerrors.InternalError{Reason: fmt.Errorf("writePart: failed to open blob: %w", err)}
			}
			blobR = opened
			defer func() {
				if err != nil {
					_ = blobR.Close()
				}
			}()

			if !part.Compression.IsNoop() {
				var decoded io.ReadCloser
				decoded, err = s.codec.Read(part.Compression, opened)
				if err != nil {
					return nil, fmt.Errorf("decode inline part %v: %w", part.Path, err)
				}
				decodedBlobR = decoded
				defer func() {
					if err != nil {
						_ = decodedBlobR.Close()
					}
				}()

				r = io.MultiReader(r, decoded)
			} else {
				r = io.MultiReader(r, opened)
			}
		}

		// Closing the decoder returns a zstd decoder to its pool, so it must not be
		// skipped when the blob reader is also closed.
		rc = readCloser{
			Reader: r,
			Closer: closerFunc(func() error {
				var (
					inlineRErr      error
					blobRErr        error
					decodedBlobRErr error
				)
				if inlineR != nil {
					inlineRErr = inlineR.Close()
				}
				if blobR != nil {
					blobRErr = blobR.Close()
				}
				if decodedBlobR != nil {
					decodedBlobRErr = decodedBlobR.Close()
				}
				return errors.Join(inlineRErr, blobRErr, decodedBlobRErr)
			}),
		}
		return rc, nil
	}, bodyCond)
}

func (s *Searcher) matchBodyAndAggregate(
	ctx context.Context, bodyCond *searcher.Cond,
	opts searcher.Opts, metaResults searcher.SearchResult,
) (searcher.SearchResult, error) {
	res := searcher.SearchResult{}

	for foundMsgs := range slices.Chunk(metaResults.All, s.cfg.BatchSize) {
		msgIDs := make([]uuid.UUID, len(foundMsgs))
		entByID := make(map[uuid.UUID]*searcher.FoundMsg)
		for i, msg := range foundMsgs {
			msgIDs[i] = msg.MessageID
			entByID[msg.MessageID] = &msg
		}
		msgs, err := s.msgRepo.GetByIDs(ctx, 0, message.PartialMsgFlags|message.PartialMsgParts, msgIDs...)
		if err != nil {
			contextlib.Logger(ctx).Error("failed to fetch message batch, skipping", zap.Error(err))
			continue
		}

		for _, msg := range msgs {
			ent, ok := entByID[msg.ID]
			if !ok {
				continue
			}
			matched, err := s.matchMessage(ctx, ent, &msg, bodyCond)
			if err != nil {
				contextlib.Logger(ctx).Error("failed to check message body match, skipping",
					zap.Error(err), zap.Stringer("msg_id", msg.ID))
				continue
			}
			if !matched {
				continue
			}

			res.Add(&opts, *ent)
		}
	}

	return res, nil
}

func (s *Searcher) Search(ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, opts searcher.Opts) (searcher.SearchResult, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.searcher.scan.Search").End()

	if !cond.NeedsBody() {
		res, err := s.metaSearch.Search(ctx, accountID, cond, opts)
		if err != nil {
			return searcher.SearchResult{}, fmt.Errorf("failed to run metadata search: %w", err)
		}
		return res, nil
	}

	split := cond.SplitMetaBody()

	res, err := s.metaSearch.Search(ctx, accountID, split.Metadata, searcher.Opts{
		At:        opts.At,
		ReturnAll: true,
		// Match evaluates sequence number ranges (including ones nested in
		// Not/Or) against FoundMsg.SeqNum, so it must be populated even if
		// the caller did not ask for it (e.g. UID SEARCH).
		ReturnSeqNums: opts.ReturnSeqNums || cond.NeedsSeqNum(),
	})
	if err != nil {
		return searcher.SearchResult{}, fmt.Errorf("failed to run metadata search: %w", err)
	}

	return s.matchBodyAndAggregate(ctx, split.Body, opts, res)
}

func (s *Searcher) SearchFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
		Flag:      []string{flag},
	}, opts)
}

func (s *Searcher) SearchWithoutFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
		NoFlag:    []string{flag},
	}, opts)
}

func (s *Searcher) SearchFolder(ctx context.Context, accountID, folderID uuid.UUID, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
	}, opts)
}

func (s *Searcher) Tx(ctx context.Context, inTx func(ctx context.Context, s searcher.Searcher) error) error {
	return s.metaSearch.Tx(ctx, func(ctx context.Context, tx searcher.Searcher) error {
		return inTx(ctx, &Searcher{
			cfg:        s.cfg,
			metaSearch: tx,
			msgRepo:    s.msgRepo,
			blobStore:  s.blobStore,
			codec:      s.codec,
		})
	})
}
