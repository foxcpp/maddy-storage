package imap2

import (
	"io"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

func TestUIDExpunge(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	appendCmd := cl.Append(folder.FolderINBOX, int64(len(testMessage1)), nil)
	_, err := io.WriteString(appendCmd, testMessage1)
	require.NoError(t, err)
	require.NoError(t, appendCmd.Close())
	appendRes, err := appendCmd.Wait()
	require.NoError(t, err)

	_, err = cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	err = cl.Store(imap.UIDSetNum(appendRes.UID), &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}, nil).Close()
	require.NoError(t, err)

	expungeRes, err := cl.UIDExpunge(imap.UIDSetNum(appendRes.UID)).Collect()
	require.NoError(t, err)

	require.Equal(t, []uint32{uint32(appendRes.UID)}, expungeRes)
}
