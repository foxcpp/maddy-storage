package imap2

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
)

// quotaMsg returns a message of exactly n octets when sent over IMAP, since
// the test connection uses CRLF line endings.
func quotaMsg(n int) string {
	const header = "Subject: quota test\r\n\r\n"
	if n < len(header) {
		panic("quotaMsg: size too small for the header")
	}
	return header + strings.Repeat("x", n-len(header))
}

// quotaFixture logs in and returns the connection together with the account
// name, which doubles as the quota root name.
func quotaFixture(t *testing.T, quotas quota.EffectiveQuota) (*utils.Conn, *utils.Server, string) {
	t.Helper()

	s := utils.TestServer(t, utils.WithQuotas(quotas))
	s.Run()

	username, password := s.Account()

	c := s.Conn()
	t.Cleanup(func() { c.Close() })
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	return c, s, username
}

func appendMsgSize(t *testing.T, c *utils.Conn, mailbox string, size int) {
	t.Helper()

	msg := quotaMsg(size)
	c.Writeln(fmt.Sprintf(". APPEND %q {%d+}", mailbox, len(msg)))
	c.Writeln(msg)
	for {
		line, err := c.Readln()
		if err != nil {
			t.Fatal("unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			if !strings.Contains(line, " OK ") {
				t.Fatalf("APPEND of %d octets failed: %s", size, line)
			}
			return
		}
	}
}

// selectMailbox selects a mailbox and returns the untagged responses, so
// tests can assert on the parts they care about without pinning the whole
// response order.
func selectMailbox(t *testing.T, c *utils.Conn, mailbox string) []string {
	t.Helper()

	c.Writeln(". SELECT " + mailbox)

	var lines []string
	for {
		line, err := c.Readln()
		if err != nil {
			t.Fatal("unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			if !strings.Contains(line, " OK ") {
				t.Fatalf("SELECT %s failed: %s", mailbox, line)
			}
			return lines
		}
		lines = append(lines, line)
	}
}

func TestCapabilityAdvertisesQuota(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{
		MaxMessageSize:   1000,
		MaxMessagesCount: 10,
		MaxStorageBytes:  10240,
	})

	c.Writeln(". CAPABILITY")
	caps := c.ExpectPattern(`* CAPABILITY *`)
	c.ExpectOK()

	for _, want := range []string{
		"QUOTA",
		"QUOTA=RES-MESSAGE",
		"QUOTA=RES-STORAGE",
		"APPENDLIMIT=1000",
	} {
		if !strings.Contains(caps, want) {
			t.Errorf("capability list %q does not advertise %q", caps, want)
		}
	}
}

func TestGetQuotaRootReportsAccountName(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{
		MaxMessagesCount: 10,
		MaxStorageBytes:  10240,
	})

	c.Writeln(". GETQUOTAROOT INBOX")
	c.Expect(fmt.Sprintf(`* QUOTAROOT INBOX "%s"`, name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 0 10 STORAGE 0 10)`)
	c.ExpectOK()

	// Every mailbox of the account shares the same quota root.
	c.Writeln(". CREATE Other")
	c.ExpectOK()
	c.Writeln(". GETQUOTAROOT Other")
	c.Expect(fmt.Sprintf(`* QUOTAROOT "Other" "%s"`, name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 0 10 STORAGE 0 10)`)
	c.ExpectOK()
}

func TestGetQuotaReportsSameData(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{
		MaxMessagesCount: 10,
		MaxStorageBytes:  10240,
	})

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 0 10 STORAGE 0 10)`)
	c.ExpectOK()

	c.Writeln(`. GETQUOTA "bogus"`)
	c.ExpectNO("NONEXISTENT")
}

func TestQuotaUnlimitedAccountHasNoRoot(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{})

	// A root whose resources all lack a limit is forbidden by RFC 9208, so
	// the account simply has no root.
	c.Writeln(". GETQUOTAROOT INBOX")
	c.Expect("* QUOTAROOT INBOX")
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.ExpectNO("NONEXISTENT")
}

func TestQuotaReflectsAppends(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10})

	appendMsgSize(t, c, "INBOX", 1500)
	appendMsgSize(t, c, "INBOX", 200)

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 2 10)`)
	c.ExpectOK()
}

func TestQuotaStorageRoundsUp(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxStorageBytes: 1024 * 1024})

	msg := quotaMsg(30)
	c.Writeln(fmt.Sprintf(". APPEND INBOX {%d+}", len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	// Any non-zero usage is at least one 1024-octet unit.
	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (STORAGE 1 1024)`)
	c.ExpectOK()
}

func TestAppendPastMessageCountFails(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 1})

	appendMsgSize(t, c, "INBOX", 200)

	msg := quotaMsg(200)
	c.Writeln(fmt.Sprintf(". APPEND INBOX {%d+}", len(msg)))
	c.Writeln(msg)
	for {
		line, err := c.Readln()
		if err != nil {
			t.Fatal("unexpected I/O error:", err)
		}
		if strings.HasPrefix(line, ". ") {
			if !strings.Contains(line, "NO") || !strings.Contains(line, "OVERQUOTA") {
				t.Fatalf("APPEND over the message count limit must fail with OVERQUOTA, got: %s", line)
			}
			break
		}
	}

	c.Writeln(". STATUS INBOX (MESSAGES)")
	c.Expect(`* STATUS INBOX (MESSAGES 1)`)
	c.ExpectOK()
}

func TestAppendAtLimitSucceeds(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{MaxMessageSize: 1000})

	appendMsgSize(t, c, "INBOX", 1000)
}

func TestAppendOverSizeFailsWithTooBig(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{MaxMessageSize: 1000})

	// A synchronizing literal is rejected before the continuation request is
	// sent, so the body never travels. RFC 7889 requires TOOBIG here.
	//
	// XXX: a non-synchronizing literal ({n+}) cannot be tested this way: the
	// library refuses it with TOOBIG without consuming the octets the client
	// has already written, so the leftovers desynchronize the command stream.
	// That is the library's behaviour, not ours.
	c.Writeln(fmt.Sprintf(". APPEND INBOX {%d}", 1001))
	c.ExpectNO("TOOBIG")

	c.Writeln(". STATUS INBOX (MESSAGES)")
	c.Expect(`* STATUS INBOX (MESSAGES 0)`)
	c.ExpectOK()
}

func TestExpungeLowersQuotaUsage(t *testing.T) {
	c, _, name := quotaFixture(t, quota.EffectiveQuota{MaxMessagesCount: 10})

	appendMsgSize(t, c, "INBOX", 200)
	appendMsgSize(t, c, "INBOX", 400)

	selectMailbox(t, c, "INBOX")

	c.Writeln(". STORE 1 +FLAGS (\\Deleted)")
	c.Expect(`* 1 FETCH (FLAGS (\Deleted))`)
	c.ExpectOK()
	c.Writeln(". EXPUNGE")
	c.Expect(`* 1 EXPUNGE`)
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". GETQUOTA %q", name))
	c.Expect(`* QUOTA "` + name + `" (MESSAGE 1 10)`)
	c.ExpectOK()
}

func TestAppendLimitReportedConsistently(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{MaxMessageSize: 1000})

	c.Writeln(". CAPABILITY")
	caps := c.ExpectPattern(`* CAPABILITY *`)
	c.ExpectOK()
	if !strings.Contains(caps, "APPENDLIMIT=1000") {
		t.Errorf("capability list %q does not advertise APPENDLIMIT=1000", caps)
	}

	c.Writeln(". STATUS INBOX (APPENDLIMIT)")
	c.Expect(`* STATUS INBOX (APPENDLIMIT 1000)`)
	c.ExpectOK()

	// LIST-STATUS reports the status in a separate untagged STATUS response
	// that follows the LIST line.
	c.Writeln(`. LIST "" INBOX RETURN (STATUS (APPENDLIMIT))`)
	c.Expect(`* LIST (\Inbox) "/" INBOX`)
	c.Expect(`* STATUS INBOX (APPENDLIMIT 1000)`)
	c.ExpectOK()

	appendMsgSize(t, c, "INBOX", 1000)
}

func TestUnlimitedAccountAppendLimitIsMaxUint32(t *testing.T) {
	c, _, _ := quotaFixture(t, quota.EffectiveQuota{})

	c.Writeln(". CAPABILITY")
	caps := c.ExpectPattern(`* CAPABILITY *`)
	c.ExpectOK()

	// RFC 7889: a server without a limit still implements the extension and
	// advertises the largest value it can accept.
	if !strings.Contains(caps, "APPENDLIMIT="+strconv.FormatUint(1<<32-1, 10)) {
		t.Errorf("unlimited account must advertise APPENDLIMIT=%d, got %q", uint32(1<<32-1), caps)
	}
}
