package imap2

import (
	"context"
	"runtime/trace"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
)

var (
	_ imapserver.SessionQuota       = (*session)(nil)
	_ imapserver.SessionAppendLimit = (*session)(nil)
)

// QuotaResourceTypes implements imapserver.SessionQuota.
//
// MaxMessageSize is not a quota resource: RFC 9208 resources describe
// accumulated usage, while the per-message cap is a property of a single
// APPEND and is advertised through APPENDLIMIT instead.
func (s *session) QuotaResourceTypes() []imap.QuotaResourceType {
	return []imap.QuotaResourceType{
		imap.QuotaResourceMessage,
		imap.QuotaResourceStorage,
	}
}

// GetQuotaRoot implements imapserver.SessionQuota.
func (s *session) GetQuotaRoot(mailbox string) ([]imap.QuotaData, error) {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.GetQuotaRoot")
	defer task.End()

	// Every mailbox of an account lives under the same quota root, but an
	// unknown mailbox must still be reported as such.
	if _, err := s.b.messages.FetchFolderInfo(ctx, s.accountID, mailbox, messageusecase.InfoOpts{}); err != nil {
		return nil, s.asIMAPError(err)
	}

	root, data, err := s.quotaData(ctx, mailbox)
	if err != nil {
		return nil, err
	}
	if root == nil {
		// An account without any limit has no quota root at all.
		return nil, nil
	}

	return []imap.QuotaData{*data}, nil
}

// GetQuota implements imapserver.SessionQuota.
func (s *session) GetQuota(root string) (*imap.QuotaData, error) {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.GetQuota")
	defer task.End()

	if root != s.accountName {
		return nil, &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeNonExistent,
			Text: "no such quota root",
		}
	}

	qroot, data, err := s.quotaData(ctx, "")
	if err != nil {
		return nil, err
	}
	if qroot == nil {
		return nil, &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeNonExistent,
			Text: "no such quota root",
		}
	}

	return data, nil
}

// quotaData builds the QUOTA response for the session's account.
//
// It returns a nil root and nil data when the account has no limit: RFC 9208
// forbids a quota root whose resources all lack a limit.
func (s *session) quotaData(ctx context.Context, folderPath string) (*quota.Root, *imap.QuotaData, error) {
	root, err := s.b.quota.GetQuotaRoot(ctx, s.accountID, folderPath)
	if err != nil {
		return nil, nil, s.asIMAPError(err)
	}
	if root == nil {
		return nil, nil, nil
	}

	usage, err := s.b.quota.GetUsage(ctx, s.accountID)
	if err != nil {
		return nil, nil, s.asIMAPError(err)
	}

	res := make(map[imap.QuotaResourceType]imap.QuotaResourceData, 2)
	if root.MaxMessagesCount != 0 {
		res[imap.QuotaResourceMessage] = imap.QuotaResourceData{
			Usage: int64(usage.MessagesCount),
			Limit: int64(root.MaxMessagesCount),
		}
	}
	if root.MaxStorageBytes != 0 {
		// RFC 9208 counts STORAGE in units of 1024 octets. Rounding usage up
		// keeps a compliant client from ever seeing usage above the limit.
		res[imap.QuotaResourceStorage] = imap.QuotaResourceData{
			Usage: int64((usage.StorageBytes + 1023) / 1024),
			Limit: int64((root.MaxStorageBytes + 1023) / 1024),
		}
	}

	return root, &imap.QuotaData{Root: s.accountName, Resources: res}, nil
}
