package messageusecase

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/oklog/ulid/v2"
)

// Pause after the real counter increment commits, before the entry is created.
type pausedModSeqRepo struct {
	folder.IMAPRepo
	allocated chan struct{}
	resume    chan struct{}
}

func (r pausedModSeqRepo) NextModSeq(ctx context.Context, accountID ulid.ULID) (folder.ModSeq, error) {
	seq, err := r.IMAPRepo.NextModSeq(ctx, accountID)
	if err != nil {
		return 0, err
	}
	close(r.allocated)
	select {
	case <-r.resume:
		return seq, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestSelectSnapshotDuringAppendModSeqAllocation(t *testing.T) {
	uc, _, acct := initMessageTestUsecase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const msg = "From: a@example.org\r\nSubject: test\r\n\r\nbody\r\n"
	create := func(uc *Usecase) (*CreateData, error) {
		return uc.CreateMessage(ctx, acct.ID, "INBOX", time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
	}
	if _, err := create(&uc); err != nil {
		t.Fatal(err)
	}

	writer := uc
	gate := pausedModSeqRepo{IMAPRepo: uc.imapRepo, allocated: make(chan struct{}), resume: make(chan struct{})}
	writer.imapRepo = gate
	type result struct {
		data *CreateData
		err  error
	}
	completed := make(chan result, 1)
	go func() {
		data, err := create(&writer)
		completed <- result{data, err}
	}()
	select {
	case <-gate.allocated:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	info, err := uc.FetchFolderInfo(ctx, acct.ID, "INBOX", InfoOpts{CountMsgs: true, ReturnModSeq: true})
	close(gate.resume)
	if err != nil {
		t.Fatal(err)
	}
	res := <-completed
	if res.err != nil {
		t.Fatal(res.err)
	}
	if info.Msgs != 1 {
		t.Fatalf("snapshot count=%d, want 1", info.Msgs)
	}

	fetched, err := uc.Fetch(ctx, acct.ID, info.Folder.ID, folder.Range{
		Values: []uint32{res.data.Entry.IMAPUID}, At: info.ModSeq,
	}, 0, true, message.PartialMsgFlags)
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 0 {
		t.Errorf("entry committed after SELECT is already visible in snapshot: count=%d cursor=%d UID=%d seq=%d creation_modseq=%d", info.Msgs, info.ModSeq, fetched[0].Entry.IMAPUID, fetched[0].Entry.SeqNum, fetched[0].Entry.CreatedAtModSeq)
	}
}
