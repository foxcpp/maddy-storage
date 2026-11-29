package imap2

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

func TestCondStoreCapability(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	c.Writeln(". CAPABILITY")
	line := c.ExpectPattern(`\* CAPABILITY *`)
	require.Contains(t, line, "CONDSTORE")
	c.ExpectOK()
}

func TestCondStoreSelectHighestModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". SELECT inbox (CONDSTORE)")
	c.ExpectPattern(`\* 1 EXISTS`)
	c.ExpectPattern(`\* 1 RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	line := c.ExpectPattern(`\* OK \[HIGHESTMODSEQ *\] *`)
	require.NotContains(t, line, "[HIGHESTMODSEQ 0]")
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectOK()
}

func TestCondStoreExamineHighestModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". EXAMINE inbox (CONDSTORE)")
	c.ExpectPattern(`\* 1 EXISTS`)
	c.ExpectPattern(`\* * RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	line := c.ExpectPattern(`\* OK \[HIGHESTMODSEQ *\] *`)
	require.NotContains(t, line, "[HIGHESTMODSEQ 0]")
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectPattern(`. OK \[READ-ONLY\] *`)
}

func TestCondStorePlainSelectHasNoModSeqData(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	c.Writeln(". SELECT inbox")
	var transcript []string
	for {
		line, err := c.Readln()
		require.NoError(t, err)
		transcript = append(transcript, line)
		if strings.HasPrefix(line, ". ") {
			break
		}
	}

	joined := strings.Join(transcript, "\n")
	require.NotContains(t, joined, "HIGHESTMODSEQ")
	require.NotContains(t, joined, "NOMODSEQ")
}

func TestCondStoreStatusHighestModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	c.Writeln(". STATUS inbox (HIGHESTMODSEQ)")
	line := c.ExpectPattern(`\* STATUS * \(HIGHESTMODSEQ *\)`)
	// This storage always has modseq data, so even an empty INBOX reports a
	// real counter value rather than the zero the old ModSeq.CreatesAt source
	// produced.
	require.NotContains(t, line, "(HIGHESTMODSEQ 0")
	c.ExpectOK()
}

// TestCondStoreListStatusHighestModSeq pins that LIST-STATUS agrees with
// STATUS for the same mailbox. Every account is created with an INBOX whose
// modseq counter is at least 1, so no fixture message is needed.
func TestCondStoreListStatusHighestModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	// A glob cannot pin the value, so assert on the returned line. The STATUS
	// part of a LIST-STATUS response arrives as a separate untagged STATUS line,
	// after the LIST line for the same (only) mailbox.
	c.Writeln(`. LIST "" "*" RETURN (STATUS (HIGHESTMODSEQ))`)
	c.ExpectPattern(`\* LIST (*) "/*" INBOX`)
	line := c.ExpectPattern(`\* STATUS * \(HIGHESTMODSEQ *\)`)
	require.Contains(t, line, "HIGHESTMODSEQ")
	require.NotContains(t, line, "HIGHESTMODSEQ 0")
	c.ExpectOK()
}

func TestCondStoreFetchModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". SELECT inbox (CONDSTORE)")
	c.ExpectPattern(`\* 1 EXISTS`)
	c.ExpectPattern(`\* 1 RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	c.ExpectPattern(`\* OK \[HIGHESTMODSEQ *\] *`)
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectOK()

	c.Writeln(". FETCH 1 MODSEQ")
	c.ExpectPattern(`\* 1 FETCH (MODSEQ (*))`)
	c.ExpectOK()
}

func TestCondStoreFetchModSeqImplicitAfterEnable(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". SELECT inbox (CONDSTORE)")
	c.ExpectPattern(`\* 1 EXISTS`)
	c.ExpectPattern(`\* 1 RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	c.ExpectPattern(`\* OK \[HIGHESTMODSEQ *\] *`)
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectOK()

	// MODSEQ must appear even though it was not requested, because the
	// connection has CONDSTORE enabled. Item order is not fixed, so match
	// with * on both sides.
	c.Writeln(". FETCH 1 FLAGS")
	c.ExpectPattern(`\* 1 FETCH (*MODSEQ*`)
	c.ExpectOK()
}

func TestCondStoreFetchNoModSeqWhenNotEnabled(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". SELECT inbox")
	c.ExpectPattern(`\* 1 EXISTS`)
	c.ExpectPattern(`\* 1 RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectOK()

	c.Writeln(". FETCH 1 FLAGS")
	// A glob cannot express "does not contain", so assert on the line itself.
	line, err := c.Readln()
	require.NoError(t, err)
	require.Contains(t, line, "FLAGS")
	require.NotContains(t, line, "MODSEQ")
	c.ExpectOK()
}

// condStoreSearchFixture starts a server with three INBOX messages and makes
// their modseqs distinguishable with explicit STOREs (APPEND alone assigns no
// value a test can predict). Only message 2 ends up \Flagged, so a FLAGGED
// filter narrows the expectation to one message independently of MODSEQ.
// Returned map is keyed by sequence number.
func condStoreSearchFixture(t *testing.T) (*utils.Conn, map[uint32]uint64) {
	t.Helper()

	s := utils.TestServer(t)
	s.Run()

	username, password := s.Account()

	c := s.Conn()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`)
	for i := 0; i < 3; i++ {
		c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
		c.Writeln(msg)
		c.ExpectOK()
	}

	// CONDSTORE SELECT: consume the lines explicitly. ExpectSelectResults
	// reads LIST where the server writes HIGHESTMODSEQ.
	c.Writeln(". SELECT inbox (CONDSTORE)")
	c.ExpectPattern(`\* 3 EXISTS`)
	c.ExpectPattern(`\* * RECENT`)
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	c.ExpectPattern(`\* FLAGS \(*\)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	c.ExpectPattern(`\* OK \[HIGHESTMODSEQ *\] *`)
	c.ExpectPattern(`\* LIST () "/" INBOX`)
	c.ExpectOK()

	// A flag change bumps the modseq of exactly the message it names, giving
	// each message a higher modseq than its APPEND assigned. Consume the
	// unsolicited FETCH so it cannot be mistaken for a later response.
	store := func(seq int) {
		c.Writeln(fmt.Sprintf(". STORE %d +FLAGS (\\Seen)", seq))
		for {
			line, err := c.Readln()
			require.NoError(t, err)
			if strings.HasPrefix(line, ". ") {
				break
			}
		}
	}
	store(1)
	store(3)
	store(2)

	c.Writeln(". STORE 2 +FLAGS (\\Flagged)")
	c.ExpectPattern(`\* 2 FETCH (*`)
	c.ExpectOK()

	return c, fetchModSeqs(t, c, "1:*")
}

// fetchModSeqs reads * n FETCH (MODSEQ (m)) lines and returns them keyed by
// sequence number.
func fetchModSeqs(t *testing.T, c *utils.Conn, numSet string) map[uint32]uint64 {
	t.Helper()

	c.Writeln(". FETCH " + numSet + " MODSEQ")
	modSeqs := map[uint32]uint64{}
	for {
		line, err := c.Readln()
		require.NoError(t, err)
		if strings.HasPrefix(line, ". ") {
			require.Contains(t, line, "OK")
			break
		}

		var seq uint32
		var modSeq uint64
		_, err = fmt.Sscanf(line, "* %d FETCH (MODSEQ (%d))", &seq, &modSeq)
		require.NoError(t, err, "unexpected FETCH line %q", line)
		modSeqs[seq] = modSeq
	}

	require.Len(t, modSeqs, 3)
	return modSeqs
}

func TestCondStoreSearchModSeqFiltersInclusively(t *testing.T) {
	c, modSeqs := condStoreSearchFixture(t)

	// The three messages carry distinct modseqs, so the bound alone can select
	// a subset: message 2 is the highest and message 1 the lowest.
	m1, m2 := modSeqs[1], modSeqs[2]
	require.Less(t, m1, m2, "fixture must make the modseqs distinguishable")

	t.Run("OnlyTheFlaggedMessageMatches", func(t *testing.T) {
		c.Writeln(fmt.Sprintf(". SEARCH MODSEQ %d FLAGGED", m1))
		line := c.ExpectPattern(`\* SEARCH *`)
		require.Equal(t, fmt.Sprintf("* SEARCH 2 (MODSEQ %d)", m2), line,
			"one match and the highest modseq among the matches as the trailer")
		c.ExpectOK()
	})

	t.Run("BoundIsInclusive", func(t *testing.T) {
		// Message 2's own modseq must still admit it: RFC 7162 §3.1.5 says
		// "equal to or greater than", not strictly greater.
		c.Writeln(fmt.Sprintf(". SEARCH MODSEQ %d FLAGGED", m2))
		line := c.ExpectPattern(`\* SEARCH *`)
		require.Equal(t, fmt.Sprintf("* SEARCH 2 (MODSEQ %d)", m2), line)
		c.ExpectOK()
	})

	t.Run("BoundAboveEveryMatchIsExcluded", func(t *testing.T) {
		c.Writeln(fmt.Sprintf(". SEARCH MODSEQ %d FLAGGED", m2+1))
		// An empty result carries no trailer.
		c.ExpectPattern(`\* SEARCH`)
		c.ExpectOK()
	})

	t.Run("FilterIsIndependentOfFlags", func(t *testing.T) {
		// Without FLAGGED the bound selects by modseq alone. Use the middle
		// modseq so the expected set is a real subset of more than one message.
		bound := modSeqs[3]
		var want []uint32
		var wantMax uint64
		for seq, ms := range modSeqs {
			if ms >= bound {
				want = append(want, seq)
				wantMax = max(wantMax, ms)
			}
		}
		slices.Sort(want)
		require.Len(t, want, 2, "bound must split the three messages")

		c.Writeln(fmt.Sprintf(". SEARCH MODSEQ %d", bound))
		line := c.ExpectPattern(`\* SEARCH *`)
		require.Equal(t, fmt.Sprintf("* SEARCH %d %d (MODSEQ %d)", want[0], want[1], wantMax), line)
		c.ExpectOK()
	})
}

// The SELECT in the fixture consumes the HIGHESTMODSEQ line, so ask for it
// again when a test needs the mailbox maximum.
func statusHighestModSeq(t *testing.T, c *utils.Conn) uint64 {
	t.Helper()

	c.Writeln(". STATUS inbox (HIGHESTMODSEQ)")
	line := c.ExpectPattern(`\* STATUS * \(HIGHESTMODSEQ *\)`)
	c.ExpectOK()

	_, after, ok := strings.Cut(line, "HIGHESTMODSEQ ")
	require.True(t, ok, "no HIGHESTMODSEQ in %q", line)

	var highest uint64
	_, err := fmt.Sscanf(strings.TrimSuffix(after, ")"), "%d", &highest)
	require.NoError(t, err, "unexpected STATUS line %q", line)

	return highest
}

func TestCondStoreSearchTrailerIsMaxAmongMatches(t *testing.T) {
	c, modSeqs := condStoreSearchFixture(t)

	// Message 2 carries the mailbox's highest modseq and the only \Flagged
	// flag. A term that excludes it keeps the mailbox maximum out of the
	// matched set, so RFC 7162 §3.1.6's "highest modseq among the matched
	// messages" and "the mailbox HIGHESTMODSEQ" give different answers here.
	highest := statusHighestModSeq(t, c)
	wantMax := max(modSeqs[1], modSeqs[3])
	require.Greater(t, highest, wantMax,
		"the mailbox maximum must belong to the message the term excludes")

	c.Writeln(". SEARCH MODSEQ 1 UNFLAGGED")
	line := c.ExpectPattern(`\* SEARCH *`)
	require.Equal(t, fmt.Sprintf("* SEARCH 1 3 (MODSEQ %d)", wantMax), line,
		"the trailer is the highest modseq among the matches, not HIGHESTMODSEQ")
	require.NotContains(t, line, fmt.Sprintf("(MODSEQ %d)", highest))
	c.ExpectOK()
}

func TestCondStoreSearchNoMatchNoTrailer(t *testing.T) {
	c, _ := condStoreSearchFixture(t)

	c.Writeln(". SEARCH MODSEQ 999999999 FLAGGED")
	c.ExpectPattern(`\* SEARCH`)
	c.ExpectOK()
}

func TestCondStoreSearchPlainHasNoTrailer(t *testing.T) {
	c, _ := condStoreSearchFixture(t)

	// A SEARCH without a MODSEQ key must produce no (MODSEQ ...) trailer even
	// though matches exist.
	c.Writeln(". SEARCH FLAGGED")
	line, err := c.Readln()
	require.NoError(t, err)
	require.Contains(t, line, `* SEARCH`)
	require.Contains(t, line, " 2", "the FLAGGED message must match")
	require.NotContains(t, line, "MODSEQ")
	c.ExpectOK()
}

const condStoreStoreMsg = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Message-Id: <1@domain.org>
Mime-Version: 1.0
Content-Type: text/plain

Body.
`

// appendMessages appends msgs copies of the fixture message to INBOX on c.
func appendMessages(t *testing.T, c *utils.Conn, msgs int) {
	t.Helper()

	msg := utils.CRLF(condStoreStoreMsg)
	for i := 0; i < msgs; i++ {
		c.Writeln(fmt.Sprintf(`. APPEND "INBOX" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
		c.Writeln(msg)
		c.ExpectOK()
	}
}

// selectInbox selects INBOX on c, consuming the responses up to and including
// the tagged OK, and returns the reported EXISTS count. CONDSTORE is enabled
// for the session when condStore is set.
func selectInbox(t *testing.T, c *utils.Conn, condStore bool) uint32 {
	t.Helper()

	cmd := ". SELECT inbox"
	if condStore {
		cmd += " (CONDSTORE)"
	}
	c.Writeln(cmd)

	exists, _, _ := drainUntilOK(c)
	return exists
}

// condStoreStoreConn starts a server with msgs INBOX messages and returns a
// connection that has the mailbox selected.
func condStoreStoreConn(t *testing.T, msgs int, condStore bool) *utils.Conn {
	t.Helper()

	s := utils.TestServer(t)
	s.Run()

	username, password := s.Account()

	c := s.Conn()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)
	appendMessages(t, c, msgs)
	require.EqualValues(t, msgs, selectInbox(t, c, condStore))

	return c
}

// fetchModSeqOf reads message seq's modseq with FETCH.
func fetchModSeqOf(t *testing.T, c *utils.Conn, seq int) uint64 {
	t.Helper()

	c.Writeln(fmt.Sprintf(". FETCH %d MODSEQ", seq))
	line := c.ExpectPattern(`\* * FETCH (MODSEQ (*))`)
	c.ExpectOK()

	var gotSeq int
	var modSeq uint64
	_, err := fmt.Sscanf(line, "* %d FETCH (MODSEQ (%d))", &gotSeq, &modSeq)
	require.NoError(t, err, "unexpected FETCH line %q", line)
	require.Equal(t, seq, gotSeq)

	return modSeq
}

func TestCondStoreStoreUnchangedSinceZeroRejects(t *testing.T) {
	c := condStoreStoreConn(t, 1, true)

	before := fetchModSeqOf(t, c, 1)

	c.Writeln(". STORE 1 (UNCHANGEDSINCE 0) +FLAGS (\\Seen)")
	c.ExpectPattern(`\. OK \[MODIFIED 1\] *`)

	// The rejected change must leave both the flags and the modseq alone.
	c.Writeln(". FETCH 1 (FLAGS MODSEQ)")
	line := c.ExpectPattern(`\* 1 FETCH (*`)
	c.ExpectOK()
	require.NotContains(t, line, `\Seen`, "the rejected flag must not be applied")
	require.Contains(t, line, fmt.Sprintf("MODSEQ (%d)", before),
		"a rejected change must not advance the modseq")
}

func TestCondStoreStoreStaleGuardAfterChange(t *testing.T) {
	c := condStoreStoreConn(t, 1, true)

	stale := fetchModSeqOf(t, c, 1)

	// Advance the message past the captured modseq, so reusing it as the guard
	// rejects the change.
	c.Writeln(". STORE 1 +FLAGS.SILENT (\\Flagged)")
	c.ExpectPattern(`\* 1 FETCH (*MODSEQ*`)
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(". STORE 1 (UNCHANGEDSINCE %d) +FLAGS (\\Draft)", stale))
	c.ExpectPattern(`\. OK \[MODIFIED 1\] *`)
}

func TestCondStoreStoreSilentGuardedStillReportsModSeq(t *testing.T) {
	c := condStoreStoreConn(t, 1, true)

	c.Writeln(". STORE 1 (UNCHANGEDSINCE 0) +FLAGS.SILENT (\\Seen)") // rejected: no fetch
	c.ExpectPattern(`\. OK \[MODIFIED 1\] *`)

	c.Writeln(". STORE 1 (UNCHANGEDSINCE 1) +FLAGS.SILENT (\\Seen)") // accepted
	line := c.ExpectPattern(`\* 1 FETCH (*`)
	require.Contains(t, line, "MODSEQ")
	require.NotContains(t, line, "FLAGS")
	c.ExpectOK()
}

func TestCondStoreStoreUidModifiedListsUIDs(t *testing.T) {
	c := condStoreStoreConn(t, 3, true)

	// UID STORE reports the rejected messages by UID, not by seqnum.
	c.Writeln(". UID STORE 1:3 (UNCHANGEDSINCE 0) +FLAGS.SILENT (\\Answered)")
	c.ExpectPattern(`\. OK \[MODIFIED 1:3\] *`)
}

// TestCondStoreStoreModifiedKindFollowsCommand pins the numbering scheme of
// MODIFIED: RFC 7162 section 3.1.3 requires sequence numbers for STORE and UIDs
// for UID STORE. UIDs and seqnums are made to differ here, so reporting one
// kind where the other is required fails instead of passing by coincidence.
func TestCondStoreStoreModifiedKindFollowsCommand(t *testing.T) {
	c := condStoreStoreConn(t, 3, true)

	// Drop the first message: the survivors keep UIDs 2 and 3, but their
	// seqnums become 1 and 2.
	c.Writeln(". STORE 1 +FLAGS (\\Deleted)")
	drainUntilOK(c)
	c.Writeln(". EXPUNGE")
	drainUntilOK(c)

	// UID STORE names the rejected messages by UID.
	c.Writeln(". UID STORE 1:3 (UNCHANGEDSINCE 0) +FLAGS.SILENT (\\Answered)")
	c.ExpectPattern(`\. OK \[MODIFIED 2:3\] *`)

	// STORE names the same messages by seqnum. A rejected store emits no
	// untagged FETCH, so the tagged OK is the next line.
	c.Writeln(". STORE 1:2 (UNCHANGEDSINCE 0) +FLAGS.SILENT (\\Draft)")
	c.ExpectPattern(`\. OK \[MODIFIED 1:2\] *`)
}

func TestCondStoreStorePartialRejection(t *testing.T) {
	c := condStoreStoreConn(t, 3, true)

	// APPEND assigned the modseqs 1, 2, 3. Each of these stores advances the
	// message it names and emits an untagged FETCH because CONDSTORE is
	// enabled, so consume them before the assertions below.
	c.Writeln(". STORE 1 +FLAGS.SILENT (\\Flagged)")
	c.ExpectPattern(`\* 1 FETCH (*MODSEQ*`)
	c.ExpectOK()

	c.Writeln(". STORE 3 +FLAGS.SILENT (\\Flagged)")
	c.ExpectPattern(`\* 3 FETCH (*MODSEQ*`)
	c.ExpectOK()

	// Messages 1 and 3 are now stale, message 2 is still at modseq 3.
	c.Writeln(". STORE 1:3 (UNCHANGEDSINCE 3) +FLAGS.SILENT (\\Draft)")
	line := c.ExpectPattern(`\* 2 FETCH (*`)
	require.Contains(t, line, "MODSEQ")
	require.NotContains(t, line, "FLAGS")
	// MODIFIED names the two stale messages, by seqnum.
	c.ExpectPattern(`\. OK \[MODIFIED 1,3\] *`)
}

func TestCondStorePlainStoreNoModSeq(t *testing.T) {
	c := condStoreStoreConn(t, 1, false)

	c.Writeln(". STORE 1 +FLAGS (\\Seen)")
	line := c.ExpectPattern(`\* 1 FETCH (FLAGS (*))`)
	require.NotContains(t, line, "MODSEQ")
	c.ExpectOK()
}

func TestCondStoreSilentStoreIsSilent(t *testing.T) {
	c := condStoreStoreConn(t, 1, false)

	c.Writeln(". STORE 1 +FLAGS.SILENT (\\Seen)")
	// No untagged FETCH at all: the very next line must be the tagged OK.
	c.ExpectPattern(`\. OK *`)
}

// TestCondStoreSilentStoreIsSilentOnPlainConnection covers the second .SILENT in
// a row: a message that was already flag-changed by this session must not be
// re-reported. Regression guard for comparing the concurrent-change cursor
// against the message-creation cursor, which never advances on a flag change
// and so made every previously-changed message look concurrently changed.
func TestCondStoreSilentStoreIsSilentOnPlainConnection(t *testing.T) {
	c := condStoreStoreConn(t, 2, false)

	// The non-silent store must change a flag, otherwise the message's modseq
	// stays at its creation value and the bug does not reproduce.
	c.Writeln(". STORE 1 +FLAGS (\\Flagged)")
	first, err := c.Readln()
	require.NoError(t, err)
	require.Contains(t, first, "FETCH")
	require.Contains(t, first, `\Flagged`)
	c.ExpectOK()

	c.Writeln(". STORE 1 +FLAGS.SILENT (\\Seen)")
	line, err := c.Readln()
	require.NoError(t, err)
	require.NotContains(t, line, "FETCH", "a plain .SILENT store must not leak an untagged FETCH: %q", line)
	// The next line is the tagged completion, so there was no untagged FETCH
	// in between to consume.
	require.Contains(t, line, ". OK")
}

// TestCondStoreSilentStoreReportsConcurrentChange covers the exception to
// .SILENT: a message that changed under the client's feet since the snapshot
// must still be reported. On a non-CONDSTORE connection the response carries
// FLAGS and no MODSEQ.
func TestCondStoreSilentStoreReportsConcurrentChange(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	// A selects first, so its snapshot predates B's change.
	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMessages(t, cA, 1)
	require.EqualValues(t, 1, selectInbox(t, cA, false))

	cB := s.Conn()
	defer cB.Close()
	cB.ExpectPattern(`\* *`)
	cB.Login(username, password)
	require.EqualValues(t, 1, selectInbox(t, cB, false))

	cB.Writeln(". STORE 1 +FLAGS (\\Seen)")
	cB.ExpectPattern(`\* 1 FETCH (*`)
	cB.ExpectOK()

	// A's silent store must still report the message, with B's change visible.
	cA.Writeln(". STORE 1 +FLAGS.SILENT (\\Flagged)")
	line := cA.ExpectPattern(`\* 1 FETCH (*`)
	cA.ExpectOK()
	require.Contains(t, line, "FLAGS")
	require.Contains(t, line, `\Seen`, "the concurrent change must be reported")
	require.NotContains(t, line, "MODSEQ", "CONDSTORE is not enabled on this connection")
}

// An EXPUNGE must advance HIGHESTMODSEQ, and the counter must never be derived
// from the surviving messages.
//
// The assertion is strictly greater rather than "did not decrease" because a
// non-strict comparison cannot discriminate in this codebase: EXPUNGE only
// soft-deletes folder_entries rows, and CleanDeleted hard-deletes messages rows
// only for entries deleted more than an hour earlier, so within a test
// MAX(messages.modseq) never regresses. A ">=" therefore holds for both the old
// source (MAX over surviving messages, which stays put) and a constant — it pins
// nothing. Strict growth is also the actual RFC 7162 §3.1.1 requirement: the
// mailbox-wide counter is per-folder state that an expunge bumps, it is not a
// projection of the messages that happen to remain.
func TestCondStoreHighestModSeqSurvivesExpunge(t *testing.T) {
	c := condStoreStoreConn(t, 2, true)

	// .SILENT suppresses FLAGS, not MODSEQ: RFC 7162 §3.1.3 still requires an
	// untagged FETCH carrying the new modseq, so consume it before the tagged OK.
	c.Writeln(". STORE 2 +FLAGS.SILENT (\\Deleted)")
	c.ExpectPattern(`\* 2 FETCH (*MODSEQ*`)
	c.ExpectOK()

	// Sample AFTER the STORE so the EXPUNGE is the only operation between samples.
	before := statusHighestModSeq(t, c)

	// EXPUNGE takes no argument; only message 2 is \Deleted, so this expunges
	// exactly the newest-changed message.
	c.Writeln(". EXPUNGE")
	c.ExpectPattern(`\* 2 EXPUNGE`)
	c.ExpectOK()

	after := statusHighestModSeq(t, c)
	require.Greater(t, after, before,
		"expunging the newest-changed message must advance HIGHESTMODSEQ, not leave it at %d (got %d)", before, after)
}

// RFC 7162 §3.1.1: once CONDSTORE is enabled, EVERY untagged FETCH carries MODSEQ,
// including ones caused by another session. This pins the poll.go WriteMessageFlags
// modSeq argument, which silently degrades to "no MODSEQ" if it is passed 0.
func TestCondStoreUnsolicitedFetchCarriesModSeq(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMessages(t, cA, 1)
	require.EqualValues(t, 1, selectInbox(t, cA, true))

	cB := s.Conn()
	defer cB.Close()
	cB.ExpectPattern(`\* *`)
	cB.Login(username, password)
	cB.Writeln(". SELECT inbox")
	drainUntilOK(cB)

	cB.Writeln(". STORE 1 +FLAGS (\\Flagged)")
	// The STORE is not silent, so cB gets its own untagged FETCH first.
	cB.ExpectPattern(`\* 1 FETCH (*`)
	cB.ExpectOK()

	// A glob cannot express "this line contains MODSEQ", so assert on the line.
	cA.Writeln(". NOOP")
	var sawFetch bool
	for {
		line, err := cA.Readln()
		require.NoError(t, err)
		if strings.HasPrefix(line, ". ") {
			break
		}
		if strings.Contains(line, "FETCH") {
			sawFetch = true
			require.Contains(t, line, "MODSEQ",
				"unsolicited FETCH on a CONDSTORE connection must carry MODSEQ: %q", line)
		}
	}
	require.True(t, sawFetch, "no untagged FETCH reported for the other session's STORE")
}

// Enabling CONDSTORE is per connection: a second connection that never enabled it
// must see neither HIGHESTMODSEQ nor NOMODSEQ, and no MODSEQ in FETCH.
func TestCondStoreEnablingIsPerConnection(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	cA := s.Conn()
	defer cA.Close()
	cA.ExpectPattern(`\* *`)
	cA.Login(username, password)
	appendMessages(t, cA, 1)
	require.EqualValues(t, 1, selectInbox(t, cA, true))

	cB := s.Conn()
	defer cB.Close()
	cB.ExpectPattern(`\* *`)
	cB.Login(username, password)

	// Consume the SELECT responses explicitly: ExpectSelectResults cannot be used
	// here because the fork writes HIGHESTMODSEQ between PERMANENTFLAGS and LIST.
	cB.Writeln(". SELECT inbox")
	cB.ExpectPattern(`\* 1 EXISTS`)
	// cA's SELECT already consumed the recent UID, so cB sees 0 RECENT; the
	// count is irrelevant here, only that the line arrives.
	cB.ExpectPattern(`\* * RECENT`)
	cB.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	cB.ExpectPattern(`\* OK \[UIDNEXT *\] *`)
	cB.ExpectPattern(`\* FLAGS \(*\)`)
	cB.ExpectPattern(`\* OK \[PERMANENTFLAGS \(*\)\] *`)
	line, err := cB.Readln()
	require.NoError(t, err)
	require.NotContains(t, line, "HIGHESTMODSEQ", "plain connection must not get HIGHESTMODSEQ")
	require.NotContains(t, line, "NOMODSEQ", "plain connection must not get NOMODSEQ either")
	require.Equal(t, `* LIST () "/" INBOX`, line)
	cB.ExpectOK()

	cB.Writeln(". FETCH 1 FLAGS")
	fetchLine, err := cB.Readln()
	require.NoError(t, err)
	require.Contains(t, fetchLine, "FLAGS")
	require.NotContains(t, fetchLine, "MODSEQ", "plain connection must not get MODSEQ in FETCH")
	cB.ExpectOK()
}
