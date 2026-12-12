//go:build imaptest

package imap2

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/foxcpp/go-imaptest"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
)

var (
	imaptestBinary = flag.String("test.imaptest", "", "Path to imaptest binary")
	imaptestDir    = flag.String("test.imaptest-dir", "", "Path to imaptest scripted tests directory")
	imaptestMbox   = flag.String("test.imaptest-mbox", "", "Mailbox file to use for stress-testing")
	imaptestRawLog = flag.Bool("test.imaptest-rawlog", false, "Write rawlog")
)

type scriptedTest struct {
	Name string

	TestFile string
	MboxFile string
}

func sourceFilename() (string, error) {
	_, filename, _, ok := runtime.Caller(1)
	if !ok {
		return "", errors.New("unable to get the current filename")
	}
	return filename, nil
}

func sourceDirname() (string, error) {
	filename, err := sourceFilename()
	if err != nil {
		return "", err
	}
	return filepath.Dir(filename), nil
}

func provideImaptestServer(t testing.TB) imaptest.TestServer {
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
}

func provideImaptestServerWithOpts(opts ...utils.TestServerOption) imaptest.FuncProvideServer {
	return func(t testing.TB) imaptest.TestServer {
		srv := utils.TestServer(t, opts...)
		username, password := srv.Account()
		port := srv.RunTCP()
		t.Cleanup(func() { srv.Close() })
		return imaptest.TestServer{
			Host:     "127.0.0.1",
			Port:     port,
			Username: username,
			Password: password,
		}
	}
}

func TestImaptestScripted(t *testing.T) {
	scriptsDir := *imaptestDir
	if scriptsDir == "" {
		sourceDir, err := sourceDirname()
		if err != nil {
			t.Skip("No imaptest scripted tests dir specified and default dir is unavailable")
		}
		scriptsDir = filepath.Join(sourceDir, "imaptest", "tests")
		_, err = os.Stat(scriptsDir)
		if err != nil {
			t.Skip("No imaptest scripted tests dir specified and default dir is unavailable")
		}
		t.Log("using default dir:", scriptsDir)
	}

	imaptest.RunScriptedDir(t, imaptest.ScriptedConfig{
		ImaptestPath:     *imaptestBinary,
		Server:           provideImaptestServer,
		Rawlog:           *imaptestRawLog,
		FailOnStateError: false, // XXX: Need to fix used flag errors first.
	}, scriptsDir)
}
