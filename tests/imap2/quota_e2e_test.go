package imap2

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
)

// These tests pin the cross-cutting quota behaviour: the per-path tests in
// quota_test.go prove each mechanism on its own, while these prove that the
// mechanisms agree with each other once a real client drives them.

// runOK sends a command and drains the untagged responses that precede its
// tagged completion. MOVE, for instance, replies with an untagged EXPUNGE for
// the source entries before the tagged OK, so a test cannot simply expect OK.
func runOK(t *testing.T, c *utils.Conn, command string) []string {
	t.Helper()

	c.Writeln(command)

	var lines []string
	for {
		line, err := c.Readln()
		if err != nil {
			t.Fatalf("%s: unexpected I/O error: %v", command, err)
		}
		if strings.HasPrefix(line, ". ") {
			if !strings.Contains(line, " OK ") {
				t.Fatalf("%s failed: %s", command, line)
			}
			return lines
		}
		lines = append(lines, line)
	}
}

func TestCopyPastQuotaFailsWithOverQuota(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 1})

	c.Writeln(". CREATE Archive")
	c.ExpectOK()

	appendMsgSize(t, c, "INBOX", 200)

	selectMailbox(t, c, "INBOX")

	// A copy is a second entry, so it consumes quota even though the message
	// data itself is shared.
	c.Writeln(". COPY 1 Archive")
	c.ExpectNO("OVERQUOTA")

	c.Writeln(`. STATUS "Archive" (MESSAGES)`)
	c.Expect(`* STATUS "Archive" (MESSAGES 0)`)
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 1)`)
	c.ExpectOK()
}

func TestStoreDeletedFlagDoesNotChangeQuota(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10, MaxStorageBytes: 1024 * 1024})

	appendMsgSize(t, c, "INBOX", 500)

	selectMailbox(t, c, "INBOX")

	// The message still occupies the mailbox until it is expunged.
	c.Writeln(`. STORE 1 +FLAGS (\Deleted)`)
	c.Expect(`* 1 FETCH (FLAGS (\Deleted))`)
	c.ExpectOK()

	c.Writeln(". UNSELECT")
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 10 STORAGE 1 1024)`)
	c.ExpectOK()
}

func TestMoveDoesNotChangeQuota(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10, MaxStorageBytes: 1024 * 1024})

	c.Writeln(". CREATE Archive")
	c.ExpectOK()

	appendMsgSize(t, c, "INBOX", 500)

	selectMailbox(t, c, "INBOX")
	runOK(t, c, ". MOVE 1 Archive")
	runOK(t, c, ". UNSELECT")

	// The entry moved; the account still holds exactly one copy.
	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 10 STORAGE 1 1024)`)
	c.ExpectOK()

	c.Writeln(`. STATUS "Archive" (MESSAGES)`)
	c.Expect(`* STATUS "Archive" (MESSAGES 1)`)
	c.ExpectOK()
}

func TestMailboxDeleteReleasesQuota(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10, MaxStorageBytes: 1024 * 1024})

	c.Writeln(". CREATE Archive")
	c.ExpectOK()

	appendMsgSize(t, c, "Archive", 500)

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 10 STORAGE 1 1024)`)
	c.ExpectOK()

	c.Writeln(". DELETE Archive")
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 0 10 STORAGE 0 1024)`)
	c.ExpectOK()
}

func TestQuotaUsageIsPerAccount(t *testing.T) {
	first, srv, firstName := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10})

	secondName, secondPassword := srv.Account()

	second := srv.Conn()
	t.Cleanup(func() { _ = second.Close() })
	second.ExpectPattern(`\* *`)
	second.Login(secondName, secondPassword)

	appendMsgSize(t, second, "INBOX", 500)

	// The first account is untouched by its neighbour's traffic, even though
	// both share the same configured defaults.
	first.Writeln(fmt.Sprintf(". GETQUOTA %q", firstName))
	first.Expect(`* QUOTA "` + firstName + `" (MESSAGE 0 10)`)
	first.ExpectOK()

	second.Writeln(fmt.Sprintf(". GETQUOTA %q", secondName))
	second.Expect(`* QUOTA "` + secondName + `" (MESSAGE 1 10)`)
	second.ExpectOK()
}

func TestQuotaOverrideLowersLimit(t *testing.T) {
	c, srv, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 100})

	appendMsgSize(t, c, "INBOX", 200)

	// The account override must win over the configured default that the
	// client has already seen.
	acct, err := srv.Accounts.GetByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	one := uint32(1)
	if err := srv.Quota.SetMaxMessageCount(context.Background(), acct.ID, &one); err != nil {
		t.Fatal(err)
	}

	msg := quotaMsg(200)
	c.Writeln(fmt.Sprintf(". APPEND INBOX {%d+}", len(msg)))
	c.Writeln(msg)
	c.ExpectNO("OVERQUOTA")

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 1)`)
	c.ExpectOK()
}
