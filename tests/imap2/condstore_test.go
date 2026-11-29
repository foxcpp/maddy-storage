package imap2

import (
	"fmt"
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
