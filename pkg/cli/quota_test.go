package storagecli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	storagecli "github.com/foxcpp/maddy-storage/pkg/cli"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

// quotaCLI is a CLI wired to a real in-memory database, so the commands are
// exercised through the same use cases the server uses.
type quotaCLI struct {
	t   *testing.T
	ctx context.Context
	app *cli.App
	out *bytes.Buffer
}

func newQuotaCLI(t *testing.T, defaults quota.EffectiveQuota) *quotaCLI {
	t.Helper()

	db, rs := testrepos.Sqlite(t)
	t.Cleanup(func() { _ = db.Close() })

	acctUC := accountusecase.NewAccount(accountusecase.Cfg{}, rs, accountusecase.StubAuth{})
	quotaUC := quotausecase.New(quotausecase.Config{Default: defaults}, rs)

	_, err := acctUC.Create(context.Background(), "acct0")
	require.NoError(t, err)

	out := &bytes.Buffer{}
	app := cli.NewApp()
	// The real imapctl prints and exits on a usage error; tests only need the
	// returned error, so the default exiting handler is disabled here.
	app.ExitErrHandler = func(*cli.Context, error) {}
	app.Commands = storagecli.BuildCommands(func(*cli.Context) (storagecli.App, error) {
		return storagecli.App{Accounts: acctUC, Quota: quotaUC}, nil
	})

	return &quotaCLI{t: t, ctx: context.Background(), app: app, out: out}
}

// run executes the CLI with the given arguments and returns its error.
//
// The commands report through fmt.Printf, like the rest of the CLI, so stdout
// is captured rather than the app's writer.
func (q *quotaCLI) run(args ...string) error {
	q.t.Helper()

	q.out.Reset()

	r, w, err := os.Pipe()
	require.NoError(q.t, err)

	stdout := os.Stdout
	os.Stdout = w

	runErr := q.app.RunContext(q.ctx, append([]string{"imapctl"}, args...))

	os.Stdout = stdout
	require.NoError(q.t, w.Close())
	_, err = io.Copy(q.out, r)
	require.NoError(q.t, err)
	require.NoError(q.t, r.Close())

	return runErr
}

// mustRun executes the CLI and requires it to succeed, returning its output.
func (q *quotaCLI) mustRun(args ...string) string {
	q.t.Helper()

	require.NoError(q.t, q.run(args...))
	return q.out.String()
}

func testQuotaDefaults() quota.EffectiveQuota {
	return quota.EffectiveQuota{
		MaxMessageSize:   1000,
		MaxMessagesCount: 10,
	}
}

func TestQuotaShowReportsDefaults(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	out := q.mustRun("quotas", "show", "acct0")

	require.Contains(t, out, "Max messages:      10 (default)")
	require.Contains(t, out, "Max storage bytes: unlimited (default)")
	require.Contains(t, out, "Usage:             0 messages, 0 bytes")

	// The per-message cap is not an operator-settable quota: it belongs to the
	// configuration, so the settings listing must not offer it.
	require.NotContains(t, out, "message size")
	require.NotContains(t, out, "Max message size")
}

// TestQuotaShowHidesMessageSizeLimit pins the spec decision that the
// per-message cap is a configuration concern, absent from the operator surface.
func TestQuotaShowHidesMessageSizeLimit(t *testing.T) {
	q := newQuotaCLI(t, quota.EffectiveQuota{MaxMessageSize: 4096})

	out := q.mustRun("quotas", "show", "acct0")

	require.NotContains(t, out, "4096")
	require.NotContains(t, strings.ToLower(out), "size: ")
}

func TestQuotaSetMaxMessages(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	require.Contains(t, q.mustRun("quotas", "set-max-messages", "acct0", "50"), "50")

	require.Contains(t, q.mustRun("quotas", "show", "acct0"), "Max messages:      50 (override)")
}

func TestQuotaSetMaxMessagesDefaultRestoresInheritance(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	q.mustRun("quotas", "set-max-messages", "acct0", "50")
	require.Contains(t, q.mustRun("quotas", "set-max-messages", "acct0", "default"), "default")

	require.Contains(t, q.mustRun("quotas", "show", "acct0"), "Max messages:      10 (default)")
}

func TestQuotaSetMaxTotalSizePreservesOtherOverrides(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	q.mustRun("quotas", "set-max-messages", "acct0", "50")
	q.mustRun("quotas", "set-max-total-size", "acct0", "1048576")

	out := q.mustRun("quotas", "show", "acct0")
	require.Contains(t, out, "Max messages:      50 (override)")
	require.Contains(t, out, "Max storage bytes: 1048576 (override)")

	// Clearing one override must leave the other in place.
	q.mustRun("quotas", "set-max-messages", "acct0", "default")

	out = q.mustRun("quotas", "show", "acct0")
	require.Contains(t, out, "Max messages:      10 (default)")
	require.Contains(t, out, "Max storage bytes: 1048576 (override)")
}

func TestQuotaSetUnsetKeywordClearsOverride(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	q.mustRun("quotas", "set-max-total-size", "acct0", "4096")
	require.Contains(t, q.mustRun("quotas", "show", "acct0"), "Max storage bytes: 4096 (override)")

	q.mustRun("quotas", "set-max-total-size", "acct0", "unset")
	require.Contains(t, q.mustRun("quotas", "show", "acct0"), "Max storage bytes: unlimited (default)")
}

func TestQuotaMalformedNumberIsUsageError(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	err := q.run("quotas", "set-max-messages", "acct0", "notanumber")
	require.Error(t, err)

	var exitErr cli.ExitCoder
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 2, exitErr.ExitCode())

	// A usage error must not change anything.
	require.Contains(t, q.mustRun("quotas", "show", "acct0"), "Max messages:      10 (default)")
}

func TestQuotaUnknownAccount(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	require.True(t, errors.Is(q.run("quotas", "set-max-messages", "nonexistent", "5"), account.ErrNotFound))
}

func TestQuotaUnlimitedDefaultsRenderAsUnlimited(t *testing.T) {
	q := newQuotaCLI(t, quota.EffectiveQuota{})

	out := q.mustRun("quotas", "show", "acct0")

	for _, line := range []string{
		"Max messages:      unlimited (default)",
		"Max storage bytes: unlimited (default)",
	} {
		require.Contains(t, out, line)
	}
}

func TestQuotaShowRequiresAccountName(t *testing.T) {
	q := newQuotaCLI(t, testQuotaDefaults())

	var exitErr cli.ExitCoder
	require.ErrorAs(t, q.run("quotas", "show"), &exitErr)
	require.Equal(t, 2, exitErr.ExitCode())
}
