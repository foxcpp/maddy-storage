package imap2

import (
	"testing"

	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
)

// statusFixture logs in and returns the connection, without installing any
// quota limits: the DELETED-STORAGE item depends on QUOTA=RES-STORAGE being
// advertised, not on the account having a limit.
func statusFixture(t *testing.T) *utils.Conn {
	t.Helper()

	s := utils.TestServer(t)
	s.Run()

	username, password := s.Account()

	c := s.Conn()
	t.Cleanup(func() { c.Close() })
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	return c
}

// TestStatusReportsDeletedStorage pins RFC 9208 DELETED-STORAGE: the item is
// mandatory once QUOTA=RES-STORAGE is advertised, and before this it always
// reported zero because the deleted-entries search did not ask for sizes.
func TestStatusReportsDeletedStorage(t *testing.T) {
	c := statusFixture(t)

	appendMsgSize(t, c, "INBOX", 700)

	selectMailbox(t, c, "INBOX")
	c.Writeln(`. STORE 1 +FLAGS (\Deleted)`)
	c.ExpectPattern(`* 1 FETCH (FLAGS (*)`)
	c.ExpectOK()
	c.Writeln(". UNSELECT")
	c.ExpectOK()

	// The message is flagged \Deleted but still occupies the mailbox.
	c.Writeln(". STATUS INBOX (MESSAGES DELETED DELETED-STORAGE)")
	c.Expect(`* STATUS INBOX (MESSAGES 1 DELETED 1 DELETED-STORAGE 700)`)
	c.ExpectOK()

	// Expunging it clears both counters.
	selectMailbox(t, c, "INBOX")
	c.Writeln(". EXPUNGE")
	c.Expect(`* 1 EXPUNGE`)
	c.ExpectOK()
	c.Writeln(". UNSELECT")
	c.ExpectOK()

	c.Writeln(". STATUS INBOX (MESSAGES DELETED DELETED-STORAGE)")
	c.Expect(`* STATUS INBOX (MESSAGES 0 DELETED 0 DELETED-STORAGE 0)`)
	c.ExpectOK()
}

// TestListStatusReportsDeletedStorage covers the same item through
// LIST-STATUS, which shares the folder statistics but not the code path.
func TestListStatusReportsDeletedStorage(t *testing.T) {
	c := statusFixture(t)

	appendMsgSize(t, c, "INBOX", 500)

	selectMailbox(t, c, "INBOX")
	c.Writeln(`. STORE 1 +FLAGS (\Deleted)`)
	c.ExpectPattern(`* 1 FETCH (FLAGS (*)`)
	c.ExpectOK()
	c.Writeln(". UNSELECT")
	c.ExpectOK()

	c.Writeln(`. LIST "" INBOX RETURN (STATUS (DELETED DELETED-STORAGE))`)
	c.Expect(`* LIST (\Inbox) "/" INBOX`)
	c.Expect(`* STATUS INBOX (DELETED 1 DELETED-STORAGE 500)`)
	c.ExpectOK()
}
