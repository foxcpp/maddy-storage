//go:build imaptest && imaptest_stress

package imap2

import (
	"testing"

	"github.com/foxcpp/go-imaptest"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"go.uber.org/zap"
)

func TestImaptestDefaultStress10sec(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("skipping stress testing in short mode")
	}

	if *imaptestMbox == "" {
		t.Skip("imaptest stress test needs a mbox file")
	}

	imaptest.RunStress(t, imaptest.StressCfg{
		ImaptestPath: *imaptestBinary,
		Server: provideImaptestServerWithOpts(func(s *utils.Server) {
			if !testing.Verbose() {
				s.Log = zap.NewNop() // silence noise unless verbose logging is requested
			}
		}),
		State:            nil, // default
		Clients:          4,
		SecondsToRun:     10,
		FailOnStateError: true,
		Additional: &imaptest.Args{
			Mbox: *imaptestMbox,
		},
	})
}
