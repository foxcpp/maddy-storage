package foldersqlite_test

import (
	"fmt"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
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
		// it to check the schema default that the migration defines. The two
		// migration trees spell the bytea literal differently (X'..' versus a
		// bound bytea), so the statement is issued against the raw driver pool
		// and picked by the concrete handle type rather than by -test.db.
		other := f.mkFolder(f.acct, nil, "Other")

		switch db := f.db.(type) {
		case sqlite.DB:
			_, err := db.SQL().ExecContext(f.ctx,
				fmt.Sprintf(`INSERT INTO imap_folders(folder_id) VALUES (X'%x')`, other.ID[:]))
			require.NoError(t, err)
		case postgres.DB:
			_, err := db.SQL().ExecContext(f.ctx,
				`INSERT INTO imap_folders(folder_id) VALUES ($1)`, other.ID[:])
			require.NoError(t, err)
		default:
			t.Fatalf("unexpected db type %T", f.db)
		}

		got, err := f.imap.GetIMAPFolder(f.ctx, other.ID)
		require.NoError(t, err)
		require.Equal(t, folder.ModSeq(1), got.HighestModSeq)
	})
}
