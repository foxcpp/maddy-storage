package imap2

// Tests for concurrent-session correctness: unsolicited sequence number
// validity when another session modifies the same mailbox while this one is
// in the middle of a command exchange.
//
// Regression for two distinct "seq too high" classes observed in imaptest:
//
//  1. A concurrent APPEND inflates the watcher's ROW_NUMBER window, causing
//     a flag-update FETCH to be sent with a seqnum one past the client's
//     known EXISTS count.
//
//  2. A concurrent APPEND+EXPUNGE inflates the watcher window so that the
//     expunge seqnum exceeds the client's known EXISTS count.
//
// Both stem from the watcher seqnums subquery lacking the
// `created_at_modseq <= since` upper-bound filter that `visibleAt()` applies,
// and from the ChangeMessageDeleted filter not excluding messages the client
// never knew about.
//
//  3. A concurrent APPEND followed immediately by a flag update on that new
//     message causes the entry to satisfy ChangeMessageUpdated but not
//     ChangeNewMessage (entry.modseq ≠ message.modseq). Poll advances
//     mbox.At past the message's created_at_modseq without sending EXISTS.
//     On the next Poll the bounded seqnums CTE includes the stranded message,
//     inflating seqnums for existing messages beyond the client's known EXISTS.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const concTestMsg = `From: alice@example.org
To: bob@example.org
Subject: test
Date: Mon, 01 Jan 2024 00:00:00 +0000

body
`

// appendRaw appends a message via a raw IMAP connection, draining any
// unilateral responses that may arrive before the tagged OK.
func appendMsgRaw(c *utils.Conn, mailbox, msg string) {
	c.Writeln(fmt.Sprintf(". APPEND %q {%d+}", mailbox, len(msg)))
	c.Writeln(msg)
	for {
		line, err := c.Readln()
		if err != nil {
			c.T.Fatal("Unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			if !strings.Contains(line, " OK ") {
				c.T.Fatalf("APPEND failed: %s", line)
			}
			break
		}
	}
}

// drainUntilOK reads lines until a tagged OK, tracking EXISTS/EXPUNGE counts.
// Returns the last reported EXISTS count, the list of EXPUNGE seqnums
// received, and all FETCH seqnums received.
func drainUntilOK(c *utils.Conn) (exists uint32, expunges []uint32, fetches []uint32) {
	c.T.Helper()
	for {
		line, err := c.Readln()
		if err != nil {
			c.T.Fatal("Unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			break
		}
		if !strings.HasPrefix(line, "* ") {
			continue
		}
		rest := strings.TrimPrefix(line, "* ")
		var n uint32
		var kind string
		if _, err := fmt.Sscanf(rest, "%d %s", &n, &kind); err != nil {
			continue
		}
		switch kind {
		case "EXISTS":
			exists = n
		case "EXPUNGE":
			expunges = append(expunges, n)
		case "FETCH":
			fetches = append(fetches, n)
		}
	}
	return
}

// assertNoSeqTooHigh reads all untagged responses from a NOOP and checks that
// no EXPUNGE or FETCH seqnum arrives before the matching EXISTS was sent,
// which would put the seqnum beyond the client's known EXISTS count.
//
// The check mirrors what imaptest does: it tracks currentExists and fails if
// any seqnum in EXPUNGE or FETCH exceeds that count.
//
// Returns the client's EXISTS count after the NOOP completed.
func assertNoSeqTooHigh(t *testing.T, c *utils.Conn, startExists uint32) uint32 {
	t.Helper()
	c.Writeln(". NOOP")
	current := startExists
	for {
		line, err := c.Readln()
		if err != nil {
			t.Fatal("Unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			break
		}
		if !strings.HasPrefix(line, "* ") {
			continue
		}
		rest := strings.TrimPrefix(line, "* ")
		var n uint32
		var kind string
		if _, err := fmt.Sscanf(rest, "%d %s", &n, &kind); err != nil {
			continue
		}
		switch kind {
		case "EXISTS":
			current = n
		case "EXPUNGE":
			if n > current {
				t.Errorf("* %d EXPUNGE: seqnum exceeds client's current EXISTS %d", n, current)
			}
			if current > 0 {
				current--
			}
		case "FETCH":
			if n > current {
				t.Errorf("* %d FETCH: seqnum exceeds client's current EXISTS %d", n, current)
			}
		}
	}
	return current
}

// TestConcurrentAppendFlagUpdateSeqnum verifies that an unsolicited FETCH
// (flag update) sent while a concurrent session has appended a message does
// not carry a seqnum beyond the client's known EXISTS count.
//
// Regression for: "seq too high (N > N-1): * N FETCH (UID … FLAGS …)"
//
// Root cause: the watcher seqnums subquery lacked `created_at_modseq <= since`
// which caused it to count the concurrent message in ROW_NUMBER, inflating
// seqnums for existing messages.
func TestConcurrentAppendFlagUpdateSeqnum(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	// Session A: append two messages and SELECT so that both are visible.
	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMsgRaw(cA, "INBOX", msg)
	appendMsgRaw(cA, "INBOX", msg)

	cA.Writeln(". SELECT INBOX")
	existsA, _, _ := drainUntilOK(cA)
	if existsA != 2 {
		t.Fatalf("expected 2 EXISTS, got %d", existsA)
	}

	// Session B: append a third message (concurrent with A's view), then
	// flag message 1. Session A will receive a flag-update FETCH for msg 1
	// on its next Poll. Without the fix, the watcher's ROW_NUMBER window
	// includes the new msg 3, shifting msg 1's seqnum to 1 (OK) and msg 2's
	// seqnum to 2 (OK) — but if B had flagged msg 2, it would become seqnum
	// 2 in a window of 3, with A still knowing only 2 messages.
	// Use message 2 to maximise the inflation effect.
	cB := s.Conn()
	defer cB.Close()
	cB.ExpectPattern(`\* *`)
	cB.Login(username, password)
	appendMsgRaw(cB, "INBOX", msg)

	cB.Writeln(". SELECT INBOX")
	existsB, _, _ := drainUntilOK(cB)

	// Flag message 2 from B. The watcher will return an Updated entry for
	// UID 2, whose seqnum in the unbounded (old) CTE is 2 out of 3 — still
	// within A's known range, so this test actually catches the case where
	// the seqnum computation is correct. The interesting regression case is
	// when B flags a message ADDED after A's snapshot, which is then sent as
	// a FETCH with seqnum 3 to session A that only knows 2.
	cB.Writeln(fmt.Sprintf(". STORE %d +FLAGS (\\Seen)", existsB))
	drainUntilOK(cB)

	time.Sleep(1200 * time.Millisecond)

	// Session A NOOP: check no seqnum violates EXISTS.
	assertNoSeqTooHigh(t, cA, existsA)
}

// TestConcurrentAppendImmediateFlagUpdateSeqnum verifies that a message
// appended and immediately flag-updated by a concurrent session is announced
// as New (via EXISTS) rather than silently classified as Updated.
//
// Regression for: "seq too high (N > N-1): * N FETCH (UID … FLAGS …)"
// state=APPEND in imaptest runs.
//
// Root cause: ChangeNewMessage checked entry.modseq == message.modseq, which
// is false for a message that was flag-updated immediately after append
// (entry.modseq stays at creation value, message.modseq advances). The entry
// fell through to ChangeMessageUpdated; Poll advanced mbox.At past the entry's
// created_at_modseq without sending EXISTS. On subsequent polls the bounded
// seqnums CTE included the stranded entry, inflating seqnums beyond the
// client's known EXISTS count.
//
// Fix: ChangeNewMessage now uses created_at_modseq > since (matching
// visibleAt's bound), and ChangeMessageUpdated excludes entries created
// after the snapshot. The classifier in the row loop uses created_at_modseq
// > since to decide New vs Updated.
func TestConcurrentAppendImmediateFlagUpdateSeqnum(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	// Session A: append UID1 and UID2, SELECT (EXISTS=2, At=S2).
	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMsgRaw(cA, "INBOX", msg)
	appendMsgRaw(cA, "INBOX", msg)

	cA.Writeln(". SELECT INBOX")
	existsA, _, _ := drainUntilOK(cA)
	if existsA != 2 {
		t.Fatalf("expected 2 EXISTS after setup, got %d", existsA)
	}

	// The "other session" is simulated through the usecase instead of a
	// second IMAP connection: only what session A observes matters here.
	acct, err := s.Accounts.GetByName(context.Background(), username)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	inbox, err := s.Message.FetchFolderInfo(context.Background(), acct.ID, "INBOX",
		messageusecase.InfoOpts{})
	if err != nil {
		t.Fatalf("get INBOX: %v", err)
	}
	flagMsg := func(uid uint32, flag string) {
		imapUID := folder.Range{Values: []uint32{uid}}
		_, err := s.Message.AddFlags(context.Background(), acct.ID, inbox.Folder.ID,
			imapUID, []string{flag}, nil, false)
		if err != nil {
			t.Fatalf("add flag %s to UID %d: %v", flag, uid, err)
		}
	}

	// Append UID3 directly, then immediately flag it so that its
	// entry.modseq (creation) stays at S3 while message.modseq advances to S4.
	created, err := s.Message.CreateMessage(context.Background(), acct.ID, "INBOX",
		time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
	if err != nil {
		t.Fatalf("append via usecase: %v", err)
	}
	uid3 := created.Entry.IMAPUID
	flagMsg(uid3, `\Seen`)
	// Flag UID1: gives A a flag-update FETCH to deliver alongside the new msg.
	flagMsg(1, `\Flagged`)

	time.Sleep(1200 * time.Millisecond)

	// Session A NOOP (Poll #1): must announce EXISTS=3 (UID3 is new) and
	// deliver the flag update for UID1. Without the fix, ChangeNewMessage
	// misses UID3 (entry.modseq ≠ message.modseq), so EXISTS stays at 2 and
	// mbox.At advances past UID3's created_at_modseq — a permanent
	// desynchronization of the client's sequence number space.
	existsA = assertNoSeqTooHigh(t, cA, existsA)
	if existsA != 3 {
		t.Errorf("after Poll #1 client EXISTS=%d, want 3: msg 3 (appended and "+
			"flagged by another session) was never announced as New", existsA)
	}
}

// A message EXPUNGEd in one session does not reappear if STOREd concurrently.
func TestConcurrentExpungeStore(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()

	username, password := s.Account()
	recorder1 := utils.NewUnilateralRecorder()
	cl1 := s.Client(recorder1)
	cl1.Login(username, password)

	// INBOX got 1 message.
	msgData := appendMsg(t, cl1, folder.FolderINBOX, utils.CRLF(concTestMsg))

	// cl1 SELECT shows that.
	selectData1, err := cl1.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	require.Equal(t, uint32(1), selectData1.NumMessages)

	// Can fetch ENVELOPE for it
	fetchData1, err := cl1.Fetch(imap.UIDSetNum(msgData.UID), &imap.FetchOptions{
		Envelope: true,
	}).Collect()
	require.NoError(t, err)
	require.Len(t, fetchData1, 1)
	assert.Equal(t, "test", fetchData1[0].Envelope.Subject)

	recorder2 := utils.NewUnilateralRecorder()
	cl2 := s.Client(recorder2)
	cl2.Login(username, password)

	// cl2 SELECT shows it too.
	selectData2, err := cl2.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	require.Equal(t, uint32(1), selectData2.NumMessages)

	// cl1 adds \Deletes
	_, err = cl1.Store(imap.UIDSetNum(msgData.UID), &imap.StoreFlags{
		Flags: []imap.Flag{imap.FlagDeleted},
		Op:    imap.StoreFlagsAdd,
	}, nil).Collect()
	require.NoError(t, err)

	// cl1 EXPUNGEs it
	expunges1, err := cl1.Expunge().Collect()
	require.NoError(t, err)
	require.Equal(t, []uint32{1}, expunges1)

	oneToWildCard := imap.SeqSet{imap.SeqRange{Start: 1, Stop: 0}}

	// cl2 still can access the message (FETCH 1:*).
	fetchData2, err := cl2.Fetch(oneToWildCard, &imap.FetchOptions{
		Envelope: true,
	}).Collect()
	require.NoError(t, err)
	require.Len(t, fetchData2, 1)
	assert.Equal(t, "test", fetchData2[0].Envelope.Subject)

	// cl2 can add \Flagged to it.
	storeData2, err := cl2.Store(oneToWildCard, &imap.StoreFlags{
		Flags: []imap.Flag{imap.FlagFlagged},
		Op:    imap.StoreFlagsAdd,
	}, nil).Collect()
	require.NoError(t, err)
	require.Len(t, storeData2, 1)
	assert.ElementsMatch(t, []imap.Flag{imap.FlagDeleted, imap.FlagFlagged}, storeData2[0].Flags)

	requireEmptyMailbox := func(cl *imapclient.Client) {
		t.Helper()

		fetchData1, err = cl.Fetch(oneToWildCard, &imap.FetchOptions{
			Envelope: true,
			Flags:    true,
		}).Collect()
		require.Error(t, err) // sequence number out of range
		require.Len(t, fetchData1, 0)

		fetchData1, err = cl.Fetch(imap.UIDSetNum(msgData.UID), &imap.FetchOptions{
			Envelope: true,
			Flags:    true,
		}).Collect()
		require.NoError(t, err)
		require.Len(t, fetchData1, 0)
	}

	// cl1 still does not see it.
	requireEmptyMailbox(cl1)

	require.NoError(t, cl1.Noop().Wait())

	// ... even after NOOP (Poll).
	requireEmptyMailbox(cl1)

	// Neither can cl2 after EXPUNGE.
	expunges2, err := cl2.Expunge().Collect()
	require.NoError(t, err)
	require.Equal(t, []uint32{1}, expunges2) // message disappears.

	// ... and mailbox is empty.
	requireEmptyMailbox(cl2)
}

// A message learned via EXISTS must subsequently be expunged even if the
// deletion cursor has not advanced since before its creation.
func TestConcurrentExpungeAfterAnnouncedAppend(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	recorder := utils.NewUnilateralRecorder()
	c := s.Client(recorder)
	require.NoError(t, c.Login(username, password).Wait())

	appendMsg(t, c, folder.FolderINBOX, concTestMsg)

	res, err := c.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	require.Equal(t, uint32(1), res.NumMessages, "SELECT: EXISTS should be 1")

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	created, err := s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
	require.NoError(t, err)

	require.NoError(t, c.Noop().Wait())
	assert.Empty(t, recorder.PopExpunge(), "no EXPUNGE should happen")

	mboxUpd := recorder.PopMailbox()
	if assert.Len(t, mboxUpd, 1, "EXISTS update should happen") {
		expected := uint32(2)
		assert.Equal(t, &expected, mboxUpd[0].NumMessages, "after sync client should see 2 messages")
	}

	_, err = s.Message.DeleteByIDs(ctx, acct.ID, created.Entry.FolderID, []uuid.UUID{created.Entry.MsgID})
	require.NoError(t, err)

	require.NoError(t, c.Noop().Wait())
	assert.Equal(t, []uint32{2}, recorder.PopExpunge(), "EXPUNGE 2 should happen")
}

// An entry created and deleted before a poll must not occupy a sequence
// number after other updates advance the selected mailbox's snapshot.
func TestConcurrentInvisibleAppendDeleteSeqnum(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	appendMsgRaw(c, "INBOX", msg)

	c.Writeln(". SELECT INBOX")
	exists, _, _ := drainUntilOK(c)
	if exists != 1 {
		t.Fatalf("SELECT: got %d EXISTS, want 1", exists)
	}

	// usecase calls as concurrent write for simplicity
	acct, err := s.Accounts.GetByName(ctx, username)
	if err != nil {
		t.Fatal(err)
	}

	create := func() *messageusecase.CreateData {
		data, err := s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	invisible := create()
	t.Logf("invisible: msg_id=%v, uid=%d, created_at_modseq=%v", invisible.Msg.ID, invisible.Entry.IMAPUID, invisible.Entry.CreatedAtModSeq)

	delData, err := s.Message.DeleteByIDs(ctx, acct.ID, invisible.Entry.FolderID, []uuid.UUID{invisible.Entry.MsgID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("delete invisible: at=%v", delData[0].At)

	updData, err := s.Message.AddFlags(
		ctx, acct.ID, invisible.Entry.FolderID, folder.Range{Values: []uint32{1}},
		[]string{string(imap.FlagSeen)}, nil, false,
	)
	require.NoError(t, err)
	t.Logf("invisible add flags: at=%v", updData.Updated[0].At)

	if got := assertNoSeqTooHigh(t, c, exists); got != 1 {
		t.Fatalf("after invisible append/delete: EXISTS=%d, want 1", got)
	}

	visible := create()
	t.Logf("visible: msg_id=%v, uid=%d, created_at_modseq=%v", visible.Msg.ID, visible.Entry.IMAPUID, visible.Entry.CreatedAtModSeq)

	if got := assertNoSeqTooHigh(t, c, exists); got != 2 {
		t.Fatalf("after second append: EXISTS=%d, want 2", got)
	}
	updData, err = s.Message.AddFlags(
		ctx, acct.ID, visible.Entry.FolderID, folder.Range{Values: []uint32{visible.Entry.IMAPUID}},
		[]string{string(imap.FlagFlagged)}, nil, false,
	)
	require.NoError(t, err)
	t.Logf("visible add flags: at=%v", updData.Updated[0].At)

	assertNoSeqTooHigh(t, c, 2)

	c.Writeln(fmt.Sprintf(". UID FETCH %d (UID FLAGS)", visible.Entry.IMAPUID))
	_, _, fetches := drainUntilOK(c)
	if len(fetches) != 1 || fetches[0] != 2 {
		t.Errorf("UID FETCH seqnums=%v, want [2]", fetches)
	}
}

// TestConcurrentAppendExpungeSeqnum verifies that an unsolicited EXPUNGE
// sent while a concurrent session has added-then-deleted a message does not
// carry a seqnum beyond the client's known EXISTS count.
//
// Regression for: "seq too high (N+1 > N): * N+1 EXPUNGE"
//
// Root cause: the watcher's ChangeMessageDeleted filter did not exclude
// messages with created_at_modseq > deletesSince (messages the client never
// knew about). The seqnum for such an expunge was computed relative to a
// window that included the invisible message, pushing it one past the client's
// known count.
func TestConcurrentAppendExpungeSeqnum(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	// Session A: two messages, SELECT.
	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMsgRaw(cA, "INBOX", msg)
	appendMsgRaw(cA, "INBOX", msg)

	cA.Writeln(". SELECT INBOX")
	existsA, _, _ := drainUntilOK(cA)
	if existsA != 2 {
		t.Fatalf("expected 2 EXISTS, got %d", existsA)
	}

	// Session B: open mailbox, append msg 3, then mark+expunge it.
	// From A's perspective: a message was added and removed after its
	// snapshot. Without the fix, A receives * 3 EXPUNGE; with the fix,
	// A receives nothing (the message was never visible to it).
	cB := s.Conn()
	defer cB.Close()
	cB.ExpectPattern(`\* *`)
	cB.Login(username, password)

	cB.Writeln(". SELECT INBOX")
	existsB, _, _ := drainUntilOK(cB)
	t.Logf("session B EXISTS=%d", existsB)

	appendMsgRaw(cB, "INBOX", msg)

	// Absorb the new EXISTS that the APPEND piggybacks.
	cB.Writeln(". NOOP")
	newExists, _, _ := drainUntilOK(cB)
	t.Logf("session B EXISTS after APPEND=%d", newExists)

	// Mark and expunge.
	cB.Writeln(fmt.Sprintf(". STORE %d +FLAGS (\\Deleted)", newExists))
	drainUntilOK(cB)

	cB.Writeln(". EXPUNGE")
	drainUntilOK(cB)

	// Wait for the watcher.
	time.Sleep(1200 * time.Millisecond)

	// Session A: NOOP. The * 3 EXPUNGE that the old code sent must not appear.
	assertNoSeqTooHigh(t, cA, existsA)
}

// msgIDsByUID resolves message IDs of the given UIDs in INBOX.
func msgIDsByUID(t *testing.T, s *utils.Server, accountID uuid.UUID, uids ...uint32) (uuid.UUID, map[uint32]uuid.UUID) {
	t.Helper()

	ctx := t.Context()
	inbox, err := s.Message.FetchFolderInfo(ctx, accountID, folder.FolderINBOX, messageusecase.InfoOpts{})
	require.NoError(t, err)
	fetched, err := s.Message.Fetch(ctx, accountID, inbox.Folder.ID, folder.Range{Values: uids}, 0, false, message.PartialMsgMinimal)
	require.NoError(t, err)

	ids := map[uint32]uuid.UUID{}
	for _, m := range fetched {
		ids[m.Entry.IMAPUID] = m.Entry.MsgID
	}
	return inbox.Folder.ID, ids
}

// Every deletion by another session must be reported, not only the first one:
// the EXPUNGE of a message created before the previous deletion must not be
// lost once the deletion cursor has advanced.
func TestConcurrentConsecutiveExpunges(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)
	appendMsgRaw(c, "INBOX", msg)
	appendMsgRaw(c, "INBOX", msg)

	c.Writeln(". SELECT INBOX")
	exists, _, _ := drainUntilOK(c)
	require.Equal(t, uint32(2), exists)

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	folderID, ids := msgIDsByUID(t, s, acct.ID, 1, 2)

	_, err = s.Message.DeleteByIDs(ctx, acct.ID, folderID, []uuid.UUID{ids[2]})
	require.NoError(t, err)

	c.Writeln(". NOOP")
	_, expunges, _ := drainUntilOK(c)
	assert.Equal(t, []uint32{2}, expunges, "first deletion")

	_, err = s.Message.DeleteByIDs(ctx, acct.ID, folderID, []uuid.UUID{ids[1]})
	require.NoError(t, err)

	c.Writeln(". NOOP")
	_, expunges, _ = drainUntilOK(c)
	assert.Equal(t, []uint32{1}, expunges, "second deletion of an older message")
}

// A flag change made by another session must be delivered to a client exactly
// once, whether it happened before or after SELECT.
func TestConcurrentFlagUpdateDeliveredOnce(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)
	appendMsgRaw(c, "INBOX", msg)

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	folderID := func() uuid.UUID { id, _ := msgIDsByUID(t, s, acct.ID, 1); return id }()
	flag := func(f imap.Flag) {
		t.Helper()
		_, err := s.Message.AddFlags(ctx, acct.ID, folderID, folder.Range{Values: []uint32{1}}, []string{string(f)}, nil, false)
		require.NoError(t, err)
	}

	// Changed before SELECT: already part of the state SELECT reports.
	flag(imap.FlagSeen)

	c.Writeln(". SELECT INBOX")
	exists, _, fetches := drainUntilOK(c)
	require.Equal(t, uint32(1), exists)
	require.Empty(t, fetches)

	c.Writeln(". NOOP")
	_, _, fetches = drainUntilOK(c)
	assert.Empty(t, fetches, "flag change made before SELECT must not be re-sent")

	flag(imap.FlagFlagged)

	c.Writeln(". NOOP")
	_, _, fetches = drainUntilOK(c)
	assert.Equal(t, []uint32{1}, fetches, "flag change after SELECT is delivered")

	c.Writeln(". NOOP")
	_, _, fetches = drainUntilOK(c)
	assert.Empty(t, fetches, "flag change must not be delivered twice")
}

// Commands that must not report EXPUNGE (FETCH, STORE, SEARCH) can still
// announce new messages. That must not make the session forget about
// deletions it could not report yet.
//
// XXX: go-imap passes "UID FETCH" to Poll with allowExpunge=true, so
// sequence-number commands are used here.
func TestConcurrentDeferredExpungeSurvivesNewMessage(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)
	appendMsgRaw(c, "INBOX", msg)
	appendMsgRaw(c, "INBOX", msg)

	c.Writeln(". SELECT INBOX")
	exists, _, _ := drainUntilOK(c)
	require.Equal(t, uint32(2), exists)

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	folderID, ids := msgIDsByUID(t, s, acct.ID, 1, 2)

	// Another session deletes UID 1 and then appends UID 3.
	_, err = s.Message.DeleteByIDs(ctx, acct.ID, folderID, []uuid.UUID{ids[1]})
	require.NoError(t, err)
	_, err = s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
	require.NoError(t, err)

	// EXPUNGE is not allowed here, EXISTS is.
	// Client's view must converge to the real one: UID 2 and UID 3.
	known := uint32(2)
	c.Writeln(". FETCH 2 (UID)")
	existsRes, expunges, _ := drainUntilOK(c)
	require.Empty(t, expunges, "EXPUNGE is not allowed in response to FETCH")
	known = trackCount(known, existsRes, expunges)

	c.Writeln(". NOOP")
	existsRes, expunges, _ = drainUntilOK(c)
	assert.Equal(t, []uint32{1}, expunges, "deferred EXPUNGE must be delivered by the next NOOP")
	known = trackCount(known, existsRes, expunges)

	assert.Equal(t, uint32(2), known, "client must end up with UID 2 and UID 3 only")
}

// trackCount applies drainUntilOK results to the client's message count.
// EXISTS, when present, is the absolute count after all EXPUNGEs of the same
// response.
func trackCount(known, exists uint32, expunges []uint32) uint32 {
	if exists != 0 {
		return exists
	}
	return known - uint32(len(expunges))
}

// A message created and deleted between polls is never announced, so it must
// stay invisible even if EXPUNGE of another message is still deferred when
// the session moves past it.
func TestConcurrentDeferredExpungeWithInvisibleMessage(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	msg := utils.CRLF(concTestMsg)

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)
	appendMsgRaw(c, "INBOX", msg)
	appendMsgRaw(c, "INBOX", msg)

	c.Writeln(". SELECT INBOX")
	exists, _, _ := drainUntilOK(c)
	require.Equal(t, uint32(2), exists)

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	folderID, ids := msgIDsByUID(t, s, acct.ID, 1, 2)
	create := func() *messageusecase.CreateData {
		data, err := s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil, int64(len(msg)), strings.NewReader(msg))
		require.NoError(t, err)
		return data
	}

	// UID 1: deleted, EXPUNGE deferred.
	_, err = s.Message.DeleteByIDs(ctx, acct.ID, folderID, []uuid.UUID{ids[1]})
	require.NoError(t, err)
	// UID 3: created and deleted, never visible.
	invisible := create()
	_, err = s.Message.DeleteByIDs(ctx, acct.ID, folderID, []uuid.UUID{invisible.Entry.MsgID})
	require.NoError(t, err)
	// UID 4: visible.
	create()

	known := uint32(2)
	c.Writeln(". FETCH 2 (UID)")
	existsRes, expunges, _ := drainUntilOK(c)
	require.Empty(t, expunges, "EXPUNGE is not allowed in response to FETCH")
	known = trackCount(known, existsRes, expunges)

	// EXPUNGE 1 is due, nothing else.
	known = assertNoSeqTooHigh(t, c, known)
	assert.Equal(t, uint32(2), known, "client must end up with UID 2 and UID 4 only")
}
