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
