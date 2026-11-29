//go:build imaptest

package imap2

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
)

var (
	imaptestBinary = flag.String("test.imaptest", "", "Path to imaptest binary")
	imaptestDir    = flag.String("test.imaptest-dir", "", "Path to imaptest scripted tests directory")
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
	runScriptedDir(t, scriptsDir)
}

// runScriptedDir runs every scripted imaptest case found in scriptsDir.
//
// The imaptest process runs with its working directory set to the per-test
// directory, which is where it writes its logs. Setting Cmd.Dir rather than
// calling os.Chdir keeps the parent process's CWD intact, so subtests can
// stay parallel.
func runScriptedDir(t *testing.T, scriptsDir string) {
	t.Helper()

	if *imaptestBinary == "" {
		imaptestGlobal, err := exec.LookPath("imaptest")
		if err != nil || imaptestGlobal == "" {
			t.Skip("No imaptest binary specified or available in PATH")
		}
		*imaptestBinary = imaptestGlobal
	}

	var err error
	scriptsDir, err = filepath.Abs(scriptsDir)
	if err != nil {
		t.Fatal(err)
	}

	scriptedFiles, err := os.ReadDir(scriptsDir)
	if err != nil {
		t.Fatal(err)
	}
	tests := make(map[string]*scriptedTest, len(scriptedFiles))
	// Collect test files.
	for _, file := range scriptedFiles {
		if file.IsDir() {
			continue
		}
		ext := filepath.Ext(file.Name())
		if ext != "" {
			continue
		}

		mboxPath := filepath.Join(scriptsDir, file.Name()+".mbox")
		_, err := os.Stat(mboxPath)
		if err != nil {
			if os.IsNotExist(err) {
				mboxPath = filepath.Join(scriptsDir, "default.mbox")
			} else {
				t.Fatal(err)
			}
		}

		tests[file.Name()] = &scriptedTest{
			Name:     file.Name(),
			TestFile: filepath.Join(scriptsDir, file.Name()),
			MboxFile: mboxPath,
		}
	}
	// Override mbox files if relevant
	for _, file := range scriptedFiles {
		if file.IsDir() {
			continue
		}
		ext := filepath.Ext(file.Name())
		if ext == ".mbox" {
			test, ok := tests[file.Name()]
			if !ok {
				continue
			}
			test.MboxFile = filepath.Join(scriptsDir, file.Name())
		}
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			t.Log("Test temporary directory:", dir)

			if err := os.Mkdir(filepath.Join(dir, "test"), 0777); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(test.TestFile, filepath.Join(dir, "test", test.Name)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(test.MboxFile, filepath.Join(dir, "test", test.Name+".mbox")); err != nil {
				t.Fatal(err)
			}

			srv := utils.TestServer(t)
			port := srv.RunTCP()
			defer srv.Close()
			username, password := srv.Account()

			args := []string{
				"host=127.0.0.1",
				"port=" + strconv.Itoa(port),
				"user=" + username,
				"pass=" + password,
				"test=" + filepath.Join(dir, "test"),
			}
			if *imaptestRawLog {
				args = append(args, "rawlog")
			}

			var imaptestOut bytes.Buffer
			cmd := exec.Command(*imaptestBinary, args...)
			// imaptest writes its rawlog files into its working directory.
			// Scope that to the child process instead of calling os.Chdir,
			// which would change the CWD of the whole test process and race
			// with the other parallel subtests.
			cmd.Dir = dir
			cmd.Stdout = &imaptestOut
			cmd.Stderr = utils.TestLogWriter(t, "imaptest")
			t.Log("running", cmd.Path, cmd.Args)
			if err := cmd.Run(); err != nil {
				t.Error(err)
			}

			t.Log(imaptestOut.String())

			if strings.Contains(imaptestOut.String(), "base protocol: 0/0 individual commands failed") &&
				strings.Contains(imaptestOut.String(), "extensions: 0/0 individual commands failed") {

				t.Skip("Empty test, probably missing capacility")
			}

			if *imaptestRawLog {
				dirContents, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range dirContents {
					if f.IsDir() {
						continue
					}
					if strings.HasPrefix(f.Name(), "rawlog") {
						t.Log(f.Name(), "contents:")
						rawLogBlob, err := os.ReadFile(filepath.Join(dir, f.Name()))
						if err != nil {
							t.Fatal(err)
						}
						t.Log(string(rawLogBlob))
					}
				}
			}
		})
	}
}
