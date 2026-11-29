package foldersqlite_test

import (
	"fmt"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/stretchr/testify/require"
)

func TestIMAPFolder_HighestModSeqStartsAtOne(t *testing.T) {
	f := newFixture(t)

	fld := f.mkFolder(f.acct, nil, "INBOX")

	// Creating a folder does not create the imap_folders row, the usecase does
	// that as a separate step.
	created, err := f.imap.CreateIMAPFolders(f.ctx, fld.ID)
	require.NoError(t, err)
	require.Len(t, created, 1)
	require.Equal(t, folder.ModSeq(1), created[0].HighestModSeq)

	got, err := f.imap.GetIMAPFolder(f.ctx, fld.ID)
	require.NoError(t, err)
	require.Equal(t, folder.ModSeq(1), got.HighestModSeq)

	t.Run("column default", func(t *testing.T) {
		// CreateIMAPFolders supplies the value explicitly, so insert without
		// it to check the schema default that the migration defines.
		other := f.mkFolder(f.acct, nil, "Other")

		_, err := f.db.SQL().ExecContext(f.ctx,
			fmt.Sprintf(`INSERT INTO imap_folders(folder_id) VALUES (X'%x')`, other.ID[:]))
		require.NoError(t, err)

		got, err := f.imap.GetIMAPFolder(f.ctx, other.ID)
		require.NoError(t, err)
		require.Equal(t, folder.ModSeq(1), got.HighestModSeq)
	})
}
