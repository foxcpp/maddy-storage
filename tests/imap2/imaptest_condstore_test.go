//go:build imaptest

package imap2

import (
	"path/filepath"
	"testing"
)

// CONDSTORE scripts are kept out of imaptest/tests so the original suite stays
// a baseline of upstream behaviour. These are transcribed from a known-good
// Dovecot implementation, so a failure here is expected to be a CONDSTORE bug
// rather than a general one.
func TestImaptestScriptedCondStore(t *testing.T) {
	scriptsDir, err := sourceDirname()
	if err != nil {
		t.Skip("unable to resolve source directory:", err)
	}
	runScriptedDir(t, filepath.Join(scriptsDir, "imaptest", "tests-condstore"))
}
