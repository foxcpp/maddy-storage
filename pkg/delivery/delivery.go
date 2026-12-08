package delivery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

var (
	ErrUnknownRecipient = errors.New("no such recipient")

	// ErrQuotaExceeded means the recipient's account has no room for the
	// message. Delivery is retryable: the mail should be queued, not bounced.
	ErrQuotaExceeded = errors.New("recipient quota exceeded")

	// ErrMessageTooLarge means the message exceeds the recipient's maximum
	// message size. Retrying cannot help, so the message must be bounced.
	ErrMessageTooLarge = errors.New("message exceeds recipient message size limit")
)

type ExternalBuffer = messageusecase.Buffer

type Config struct{}

type Container struct {
	cfg    Config
	logger *zap.Logger
	acct   accountusecase.Account
	folder folderusecase.Folder
	msg    messageusecase.Usecase
}

func NewContainer(
	cfg Config,
	logger *zap.Logger,
	acct accountusecase.Account,
	folder folderusecase.Folder,
	msg messageusecase.Usecase,
) *Container {
	return &Container{
		cfg:    cfg,
		logger: logger,
		acct:   acct,
		folder: folder,
		msg:    msg,
	}
}

func (c *Container) StartDelivery(ctx context.Context, id string) (*Delivery, error) {
	return &Delivery{
		c:  c,
		id: id,
	}, nil
}

type rcpt struct {
	acct               *account.Account
	folder             *folder.Folder
	additionalPreamble []byte
}

type Delivery struct {
	c *Container

	id    string
	rcpts []rcpt
	flags []string

	msg *messageusecase.PreparedMessage

	committed    bool
	anyCommitted bool
}

type RcptOpts struct {
	AdditionalPremable []byte
}

func (d *Delivery) AddRcpt(
	ctx context.Context,
	accountName string,
	opts RcptOpts,
) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.AddRcpt")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	acct, err := d.c.acct.GetByName(ctx, accountName)
	if err != nil {
		if errors.Is(err, account.ErrNotFound) {
			return ErrUnknownRecipient
		}
		return fmt.Errorf("AddRcpt %s: %w", accountName, err)
	}

	d.rcpts = append(d.rcpts, rcpt{
		acct:               acct,
		additionalPreamble: opts.AdditionalPremable,
	})

	return nil
}

func (d *Delivery) SetFlags(flags []string) {
	d.flags = flags
}

func (d *Delivery) PrepareBodyBuffered(ctx context.Context, buffer messageusecase.Buffer) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.PrepareBodyBuffered")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	if len(d.rcpts) == 0 {
		return fmt.Errorf("need at least one recipient selected for PrepareBody")
	}
	if d.committed || d.msg != nil {
		return fmt.Errorf("delivery is closed or message already prepared")
	}

	var err error
	d.msg, err = d.c.msg.PrepareMessageBuffered(
		ctx, d.rcpts[0].acct.ID, time.Now(),
		d.flags, buffer,
	)
	if err != nil {
		return fmt.Errorf("PrepareMessage: %w", err)
	}
	return nil
}

func (d *Delivery) PrepareBodyWithParsedHeader(ctx context.Context, hdr textproto.Header, bodyBuffer messageusecase.Buffer) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.PrepareBodyWithParsedHeader")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	if len(d.rcpts) == 0 {
		return fmt.Errorf("need at least one recipient selected for PrepareBody")
	}
	if d.committed || d.msg != nil {
		return fmt.Errorf("delivery is closed or message already prepared")
	}

	var err error
	d.msg, err = d.c.msg.PrepareMessageBodyBuffered(
		ctx, d.rcpts[0].acct.ID, time.Now(),
		d.flags, hdr, bodyBuffer,
	)
	if err != nil {
		return fmt.Errorf("PrepareMessage: %w", err)
	}
	return nil
}

func (d *Delivery) PrepareBody(ctx context.Context, size int64, r io.Reader) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.PrepareBody")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	if len(d.rcpts) == 0 {
		return fmt.Errorf("need at least one recipient selected for PrepareBody")
	}
	if d.committed || d.msg != nil {
		return fmt.Errorf("delivery is closed or message already prepared")
	}

	var err error
	d.msg, err = d.c.msg.PrepareMessage(
		ctx, d.rcpts[0].acct.ID, time.Now(),
		d.flags, size, r,
	)
	if err != nil {
		return fmt.Errorf("PrepareMessage: %w", err)
	}
	return nil
}

type Role = folder.Role

const (
	RoleNone      = folder.RoleNone
	RoleArchive   = folder.RoleArchive
	RoleDrafts    = folder.RoleDrafts
	RoleImportant = folder.RoleImportant
	RoleInbox     = folder.RoleInbox
	RoleJunk      = folder.RoleJunk
	RoleSent      = folder.RoleSent
	RoleTrash     = folder.RoleTrash
)

type RcptOverride struct {
	FolderRole folder.Role
	FolderName string
	Flags      []string
}

func (d *Delivery) SelectFolders(ctx context.Context, preferredRole folder.Role, overrides map[string]RcptOverride) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.SelectFolders")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	for i, rcpt := range d.rcpts {
		if rcpt.folder != nil {
			continue
		}

		fold, err := d.c.folder.GetByRole(ctx, rcpt.acct.ID, preferredRole, folder.FolderINBOX)
		if err != nil {
			return fmt.Errorf("SelectFolders %s: %w", preferredRole, err)
		}

		d.rcpts[i].folder = fold
	}

	return nil
}

func (d *Delivery) Close(ctx context.Context) error {
	if d.committed {
		return nil
	}

	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.Close")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	if d.msg != nil {
		var err error
		if d.anyCommitted {
			err = d.msg.Close()
		} else {
			err = d.c.msg.RemoveDanglingParts(ctx, d.msg)
		}
		d.committed = true
		return err
	}
	d.committed = true
	return nil
}

func (d *Delivery) Commit(ctx context.Context) error {
	ctx, task := trace.NewTask(ctx, "maddy-storage/delivery.Close")
	defer task.End()
	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"delivery_id": d.id,
	})
	ctx = contextlib.WithLogger(ctx, d.c.logger)

	if len(d.rcpts) == 0 {
		return d.Close(ctx)
	}
	if d.msg == nil {
		panic("PrepareBody was not called")
	}
	if d.committed {
		panic("Cannot commit a delivery twice")
	}

	// There is always part 0. The snapshot must own its bytes: the preamble is
	// prepended to a clone each iteration, and appending to the caller's array
	// would leak recipient 1's preamble into recipient 2's message. The write-time
	// flags are snapshotted too, because the rewrite clears them and a recipient
	// without a preamble must see the part as it was prepared.
	originalPart0Content := d.msg.Message.Parts[0].Content
	originalPart0Blob := slices.Clone(d.msg.Message.Parts[0].InlineBlob)
	originalPart0External := d.msg.Message.Parts[0].ExternalID
	originalPart0Deduped := d.msg.Message.Parts[0].Deduped
	originalPart0Info := d.msg.Message.Parts[0].Compression

	var (
		failed   []string
		sawQuota bool
	)

	for i, rcpt := range d.rcpts {
		msg := d.msg.Message

		if i != 0 {
			// Store as copy - generate a new ID for each subsequent
			// folder used.
			msg.ID = uuid.NewV7()
			for i := range msg.Parts {
				msg.Parts[i].ID = uuid.NewV7()
			}
		}

		// Each recipient starts from the pristine part 0: the loop rewrites it,
		// and with compression on the rewrite is not a lossless prefix
		// operation. Content is copied by value so HeaderSize/HeaderLines
		// accounting does not compound across recipients.
		content := *originalPart0Content
		msg.Parts[0].Content = &content
		msg.Parts[0].InlineBlob = slices.Clone(originalPart0Blob)
		msg.Parts[0].ExternalID = originalPart0External
		msg.Parts[0].Deduped = originalPart0Deduped
		msg.Parts[0].Compression = originalPart0Info

		if rcpt.additionalPreamble != nil {
			if err := d.c.msg.PrependPartInline(ctx, msg, msg.Parts[0].Path, rcpt.additionalPreamble); err != nil {
				return errors.Join(fmt.Errorf("apply preamble for %v: %w", rcpt.acct.Name, err), d.Close(ctx))
			}
		}

		_, err := d.c.msg.AddMessageToFolder(
			ctx, rcpt.acct.ID,
			msg, rcpt.folder,
		)
		if err != nil {
			// A quota failure concerns one recipient only: the message is
			// valid and other recipients may still accept it. Every other
			// error aborts the whole delivery.
			switch {
			case errors.Is(err, messageusecase.ErrQuotaExceeded):
				sawQuota = true
			case errors.Is(err, messageusecase.ErrMessageTooLarge):
			default:
				return errors.Join(fmt.Errorf("AddMessageToFolder %v: %w", rcpt.folder.ID, err), d.Close(ctx))
			}
			failed = append(failed, rcpt.acct.Name)
			continue
		}
		// From this point on the prepared parts are referenced by a stored
		// message, so Close must never delete them, even if a later
		// recipient fails.
		d.anyCommitted = true
	}

	if len(failed) != 0 {
		// A full account may have room again later, so when both kinds of
		// failure occur the retryable one describes the delivery best.
		var err error
		if sawQuota {
			err = fmt.Errorf("%w: %s", ErrQuotaExceeded, strings.Join(failed, ", "))
		} else {
			err = fmt.Errorf("%w: %s", ErrMessageTooLarge, strings.Join(failed, ", "))
		}
		return errors.Join(err, d.Close(ctx))
	}

	d.committed = true
	if err := d.msg.Close(); err != nil {
		contextlib.Logger(ctx).Error("failed to release blob locks after commit",
			zap.String("delivery_id", d.id), zap.Stringer("message_id", d.msg.Message.ID), zap.Error(err))
	}
	return nil
}
