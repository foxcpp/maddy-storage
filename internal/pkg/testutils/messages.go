// Package testutils provides fixtures shared by tests across domains.
package testutils

// The message constants below are plain LF text. Convert with
// strings.ReplaceAll(text, "\n", "\r\n") when a test needs wire format.

// MessageNoCT is a single-part message with no Content-Type header, so the
// default text/plain 7bit applies.
const MessageNoCT = `From: User4 <user4@domain.org>
Date: Sat, 24 Mar 2007 23:00:00 +0200
Subject: s4444

body4444
`

// MessageEnvelope carries every address header the envelope fills from.
const MessageEnvelope = `Message-ID: <msg@id>
In-Reply-To: <reply@to.id>
Date: Thu, 15 Feb 2007 01:02:03 +0200
Subject: subject header
From: From Real <fromuser@fromdomain.org>
To: To Real <touser@todomain.org>
Cc: Cc Real <ccuser@ccdomain.org>
Bcc: Bcc Real <bccuser@bccdomain.org>
Sender: Sender Real <senderuser@senderdomain.org>
Reply-To: ReplyTo Real <replytouser@replytodomain.org>

body
`

// MessageMalformedEnvelope has an address in comment form and two empty
// address headers.
const MessageMalformedEnvelope = `Date: Thu, 15 Feb 2007 01:02:03 +0200
From: user@domain (Real Name)
Sender: 
Reply-To: 

body
`

// MessageMultipart is a multipart/mixed with one text part and a boundary that
// spans a folded header line.
const MessageMultipart = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

--foo bar
Content-Type: text/x-myown; charset=us-ascii

hello

--foo bar--
`

// MessageMultipartRFC822 nests a multipart/alternative inside a message/rfc822
// part, with prologue and epilogue text at both levels.
const MessageMultipartRFC822 = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

Root MIME prologue

--foo bar
Content-Type: text/x-myown; charset=us-ascii

hello

--foo bar
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/alternative; boundary="sub1"

Sub MIME prologue
--sub1
Content-Type: text/html

<p>Hello world</p>

--sub1
Content-Type: text/plain

Hello another world

--sub1--
Sub MIME epilogue

--foo bar--
Root MIME epilogue
`

// MessageMultipartRFC822Digest wraps a multipart/digest, whose subparts omit
// their own Content-Type.
const MessageMultipartRFC822Digest = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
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
`

// MessageMultipartRFC822NoPrologueEpilogue omits the prologue and epilogue at
// both nesting levels.
const MessageMultipartRFC822NoPrologueEpilogue = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

--foo bar
Content-Type: text/x-myown; charset=us-ascii

hello

--foo bar
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/alternative; boundary="sub1"

--sub1
Content-Type: text/html

<p>Hello world</p>

--sub1
Content-Type: text/plain

Hello another world

--sub1--

--foo bar--
`

// MessageRFC822 is a top-level message/rfc822 with a single text body.
const MessageRFC822 = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg

Hello world
`

// MessageRFC822Double wraps a message/rfc822 in another message/rfc822.
const MessageRFC822Double = `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

From: user2@domain.org
Date: Fri, 23 Mar 2007 11:22:33 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg

Hello world
`
