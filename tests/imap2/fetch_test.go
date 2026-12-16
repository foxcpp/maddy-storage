package imap2

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreFetchRFC822MIME(t *testing.T) {
	msg := utils.CRLF(`From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0300
Subject: submsg
Content-Type: multipart/digest; boundary="foo"

--foo

From: m1@example.com
Subject: m1

m1 body

--foo
X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body

--foo--
`)

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	c.Writeln(". CREATE testfolder")
	c.ExpectOK()

	c.Writeln(fmt.Sprintf(`. APPEND "testfolder" "22-Feb-2008 17:06:23 +0300" {%d+}`, len(msg)))
	c.Writeln(msg)
	c.ExpectOK()

	c.Writeln(". SELECT testfolder")
	c.ExpectSelectResults(1, 1, 2)
	c.ExpectOK()

	c.Writeln(". FETCH 1 (BODY.PEEK[])")
	c.Expect(fmt.Sprintf(`* 1 FETCH (BODY[] {%d}`, len(msg)))
	lines := strings.Split(msg, "\r\n")
	for i, line := range lines {
		if i == len(lines)-1 {
			c.Expect(line + ")")
		} else {
			c.Expect(line)
		}
	}
	c.ExpectOK()
}

func TestFetchEnvelopePreservesDateTimezone(t *testing.T) {
	const messageTemplate = `Message-ID: <same@example.org>
Date: %s
From: user@example.org
Subject: Same message ID

body
`

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()
	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	for _, date := range []string{
		"Tue, 27 Jun 2006 07:43:34 -0300",
		"Tue, 27 Jun 2006 10:43:50 +0000",
	} {
		msg := utils.CRLF(fmt.Sprintf(messageTemplate, date))
		c.Writeln(fmt.Sprintf(". APPEND INBOX {%d+}", len(msg)))
		c.Writeln(msg)
		c.ExpectOK()
	}

	c.Writeln(". SELECT INBOX")
	c.Expect("* 2 EXISTS")
	c.Expect("* 2 RECENT")
	c.ExpectPattern(`\* OK \[UIDVALIDITY *\] *`)
	c.Expect("* OK [UIDNEXT 3] Predicted next UID")
	c.ExpectPattern(`\* FLAGS (*)`)
	c.ExpectPattern(`\* OK \[PERMANENTFLAGS (*)\] *`)
	c.Expect(`* LIST () "/" INBOX`)
	c.ExpectOK()

	c.Writeln(". FETCH 1:2 (ENVELOPE)")
	c.ExpectPattern(`* 1 FETCH (ENVELOPE ("Tue, 27 Jun 2006 07:43:34 -0300" *`)
	c.ExpectPattern(`* 2 FETCH (ENVELOPE ("Tue, 27 Jun 2006 10:43:50 +0000" *`)
	c.ExpectOK()
}

func TestFetchBodyTextPartial(t *testing.T) {
	messageText := utils.CRLF(`--=_e1fc2928d02c08e0fa7af07140785b36
Content-Transfer-Encoding: 7bit
Content-Type: text/plain; charset=US-ASCII;
 format=flowed

heya!
--=_e1fc2928d02c08e0fa7af07140785b36
Content-Transfer-Encoding: quoted-printable
Content-Type: text/html; charset=UTF-8

<html><head><meta http-equiv=3D"Content-Type" content=3D"text/html; charset=
=3DUTF-8" /></head><body style=3D'font-size: 10pt; font-family: Verdana,Gen=
eva,sans-serif'>
<p>heya!</p>

</body></html>

--=_e1fc2928d02c08e0fa7af07140785b36--
`)
	message := utils.CRLF(`Return-Path: <mmazurov@disroot.org>
Delivered-To: <foxcpp@maddy.email>
Authentication-Results: mail.maddy.email; spf=pass reason="matched a"
 smtp.helo=layka.disroot.org smtp.mailfrom=disroot.org; dkim=pass
 header.d=disroot.org header.i=@disroot.org; dmarc=pass
 header.from=disroot.org
Received: from layka.disroot.org (layka.disroot.org [178.21.23.139]) by
 mail.maddy.email (envelope-sender <mmazurov@disroot.org>) with ESMTPS id
 8233abb7; Tue, 15 Dec 2026 20:46:50 +0300
Received: from mail01.layka.lan (localhost [127.0.0.1])
	by disroot.org (Postfix) with ESMTP id E50DF80B7D
	for <foxcpp@maddy.email>; Tue, 15 Dec 2026 18:46:48 +0100 (CET)
X-Virus-Scanned: SPAM Filter at disroot.org
Received: from layka.disroot.org ([127.0.0.1])
 by localhost (disroot.org [127.0.0.1]) (amavis, port 10024) with ESMTP
 id WJUc5OM1gTsm for <foxcpp@maddy.email>;
 Tue, 15 Dec 2026 18:46:48 +0100 (CET)
DKIM-Signature: v=1; a=rsa-sha256; c=relaxed/simple; d=disroot.org; s=mail;
	t=1797356808; bh=0ihUaTsR/BPmXCS4gJ4YgDc1dDICwFyGiXDjpT2NDPU=;
	h=Date:From:To:Subject;
	b=MMVyMFusQLQc9pPxcG1f7jL0C7R/qzwmDIQ3h3NmQnhfUhXXcvmW0d2hhpf4HKpjy
	 cNJ+R3Sdt6tPbYRvP1AqbJm/+PuZaDExMWQSQ7V85WJJk53aKIsoRKOEglzD/CqkOB
	 HeuHBqDkzFxhdF/oxNfwf5duelRwX56vHOVJ0pswlGXLxOZ56JFYgS1JhWZwjapy+w
	 kfaayle9WHHgO1GVhKLpxl/1BcXAXI8fnlR2rPlhL/iAWbgvNEYXz1KOPOsMPHgwa6
	 p4BNbICmbLBR1TtT0AwA5qd9FXnlKTexEnZKi9LN5Tuccfd48jzbBeALdmBxsvRHw2
	 dVA13yDPzDGXg==
MIME-Version: 1.0
Date: Tue, 15 Dec 2026 20:46:48 +0300
From: =?UTF-8?Q?=D0=9C=D0=B0=D0=BA=D1=81=D0=B8=D0=BC_=D0=9C=D0=B0=D0=B7?=
 =?UTF-8?Q?=D1=83=D1=80=D0=BE=D0=B2?= <mmazurov@disroot.org>
To: foxcpp@maddy.email
Subject: test mesage 2
Message-ID: <8db82b861b889f3a7e64165993abbacc@disroot.org>
X-Sender: mmazurov@disroot.org
Content-Type: multipart/alternative;
 boundary="=_e1fc2928d02c08e0fa7af07140785b36"

`) + messageText

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	appendCmd := cl.Append(folder.FolderINBOX, int64(len(message)), nil)
	_, err := io.WriteString(appendCmd, message)
	require.NoError(t, err)
	require.NoError(t, appendCmd.Close())
	appendRes, err := appendCmd.Wait()
	require.NoError(t, err)

	_, err = cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	fetchCmd := cl.Fetch(
		imap.UIDSetNum(appendRes.UID),
		&imap.FetchOptions{
			BodySection: []*imap.FetchItemBodySection{
				{
					Specifier: imap.PartSpecifierText,
					Peek:      true,
					Partial: &imap.SectionPartial{
						Offset: 1,
						Size:   65535,
					},
				},
			},
		},
	)
	buffer, err := fetchCmd.Collect()
	require.NoError(t, err)

	require.Len(t, buffer, 1)
	require.Len(t, buffer[0].BodySection, 1)
	// Partial offsets are zero-based per RFC 3501.
	require.Equal(t, messageText[1:], string(buffer[0].BodySection[0].Bytes))
}

func TestFetchForRaw(t *testing.T) {
	messageText := utils.CRLF(`--=_e1fc2928d02c08e0fa7af07140785b36
Content-Transfer-Encoding: 7bit
Content-Type: text/plain; charset=US-ASCII;
 format=flowed

heya!
--=_e1fc2928d02c08e0fa7af07140785b36
Content-Transfer-Encoding: quoted-printable
Content-Type: text/html; charset=UTF-8

<html><head><meta http-equiv=3D"Content-Type" content=3D"text/html; charset=
=3DUTF-8" /></head><body style=3D'font-size: 10pt; font-family: Verdana,Gen=
eva,sans-serif'>
<p>heya!</p>

</body></html>

--=_e1fc2928d02c08e0fa7af07140785b36--
`)
	var messageHeader = utils.CRLF(`Return-Path: <mmazurov@disroot.org>
Delivered-To: <foxcpp@maddy.email>
Authentication-Results: mail.maddy.email; spf=pass reason="matched a"
 smtp.helo=layka.disroot.org smtp.mailfrom=disroot.org; dkim=pass
 header.d=disroot.org header.i=@disroot.org; dmarc=pass
 header.from=disroot.org
Received: from layka.disroot.org (layka.disroot.org [178.21.23.139]) by
 mail.maddy.email (envelope-sender <mmazurov@disroot.org>) with ESMTPS id
 8233abb7; Tue, 15 Dec 2026 20:46:50 +0300
Received: from mail01.layka.lan (localhost [127.0.0.1])
	by disroot.org (Postfix) with ESMTP id E50DF80B7D
	for <foxcpp@maddy.email>; Tue, 15 Dec 2026 18:46:48 +0100 (CET)
X-Virus-Scanned: SPAM Filter at disroot.org
Received: from layka.disroot.org ([127.0.0.1])
 by localhost (disroot.org [127.0.0.1]) (amavis, port 10024) with ESMTP
 id WJUc5OM1gTsm for <foxcpp@maddy.email>;
 Tue, 15 Dec 2026 18:46:48 +0100 (CET)
DKIM-Signature: v=1; a=rsa-sha256; c=relaxed/simple; d=disroot.org; s=mail;
	t=1797356808; bh=0ihUaTsR/BPmXCS4gJ4YgDc1dDICwFyGiXDjpT2NDPU=;
	h=Date:From:To:Subject;
	b=MMVyMFusQLQc9pPxcG1f7jL0C7R/qzwmDIQ3h3NmQnhfUhXXcvmW0d2hhpf4HKpjy
	 cNJ+R3Sdt6tPbYRvP1AqbJm/+PuZaDExMWQSQ7V85WJJk53aKIsoRKOEglzD/CqkOB
	 HeuHBqDkzFxhdF/oxNfwf5duelRwX56vHOVJ0pswlGXLxOZ56JFYgS1JhWZwjapy+w
	 kfaayle9WHHgO1GVhKLpxl/1BcXAXI8fnlR2rPlhL/iAWbgvNEYXz1KOPOsMPHgwa6
	 p4BNbICmbLBR1TtT0AwA5qd9FXnlKTexEnZKi9LN5Tuccfd48jzbBeALdmBxsvRHw2
	 dVA13yDPzDGXg==
MIME-Version: 1.0
Date: Tue, 15 Dec 2026 20:46:48 +0300
From: =?UTF-8?Q?=D0=9C=D0=B0=D0=BA=D1=81=D0=B8=D0=BC_=D0=9C=D0=B0=D0=B7?=
 =?UTF-8?Q?=D1=83=D1=80=D0=BE=D0=B2?= <mmazurov@disroot.org>
To: foxcpp@maddy.email
Subject: test mesage 2
Message-ID: <8db82b861b889f3a7e64165993abbacc@disroot.org>
X-Sender: mmazurov@disroot.org
Content-Type: multipart/alternative;
 boundary="=_e1fc2928d02c08e0fa7af07140785b36"
Content-Transfer-Encoding: quoted-printable

`)
	message := messageHeader + messageText

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	appendCmd := cl.Append(folder.FolderINBOX, int64(len(message)), nil)
	_, err := io.WriteString(appendCmd, message)
	require.NoError(t, err)
	require.NoError(t, appendCmd.Close())
	appendRes, err := appendCmd.Wait()
	require.NoError(t, err)

	_, err = cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	t.Run("partial body", func(t *testing.T) {
		fetchCmd := cl.Fetch(
			imap.UIDSetNum(appendRes.UID),
			&imap.FetchOptions{
				BodySection: []*imap.FetchItemBodySection{
					{
						Specifier: imap.PartSpecifierText,
						Peek:      true,
						Partial: &imap.SectionPartial{
							Offset: 1,
							Size:   65535,
						},
					},
				},
			},
		)
		buffer, err := fetchCmd.Collect()
		require.NoError(t, err)

		require.Len(t, buffer, 1)
		require.Len(t, buffer[0].BodySection, 1)
		// Partial offsets are zero-based per RFC 3501.
		require.Equal(t, messageText[1:], string(buffer[0].BodySection[0].Bytes))
	})

	t.Run("full body", func(t *testing.T) {
		fetchCmd := cl.Fetch(
			imap.UIDSetNum(appendRes.UID),
			&imap.FetchOptions{
				Envelope: true,
				BodyStructure: &imap.FetchItemBodyStructure{
					Extended: true, // metadata has to exist and be specification-correct, but not necessarily make sense
				},
				BodySection: []*imap.FetchItemBodySection{
					{
						Specifier: imap.PartSpecifierNone,
						Peek:      true,
					},
				},
			},
		)
		buffer, err := fetchCmd.Collect()
		require.NoError(t, err)
		require.Len(t, buffer, 1)

		if assert.Len(t, buffer[0].BodySection, 1) {
			assert.Equal(t, message, string(buffer[0].BodySection[0].Bytes))
		}

		assert.NotNil(t, buffer[0].Envelope)
	})

	t.Run("header", func(t *testing.T) {
		fetchCmd := cl.Fetch(
			imap.UIDSetNum(appendRes.UID),
			&imap.FetchOptions{
				Envelope: true,
				BodyStructure: &imap.FetchItemBodyStructure{
					Extended: true, // metadata has to exist and be specification-correct, but not necessarily make sense
				},
				BodySection: []*imap.FetchItemBodySection{
					{
						Specifier: imap.PartSpecifierHeader,
						Peek:      true,
					},
				},
			},
		)
		buffer, err := fetchCmd.Collect()
		require.NoError(t, err)
		require.Len(t, buffer, 1)

		if assert.Len(t, buffer[0].BodySection, 1) {
			assert.Equal(t, messageHeader, string(buffer[0].BodySection[0].Bytes))
		}
	})
}
