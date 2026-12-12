//go:build imaptest

package imap2

import (
	"path/filepath"
	"testing"

	"github.com/foxcpp/go-imaptest"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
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

	imaptest.RunScriptedDir(t, imaptest.ScriptedConfig{
		ImaptestPath: *imaptestBinary,
		Server: func(t testing.TB) imaptest.TestServer {
			srv := utils.TestServer(t)
			username, password := srv.Account()
			port := srv.RunTCP()
			t.Cleanup(func() { srv.Close() })
			return imaptest.TestServer{
				Host:     "127.0.0.1",
				Port:     port,
				Username: username,
				Password: password,
			}
		},
		Rawlog: *imaptestRawLog,
	}, filepath.Join(scriptsDir, "imaptest", "tests-condstore"))
}
