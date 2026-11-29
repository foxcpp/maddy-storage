package imap2

import (
	"testing"

	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

func TestCondStoreCapability(t *testing.T) {
	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	c := s.Conn()
	defer c.Close()
	c.ExpectPattern(`\* *`)
	c.Login(username, password)

	c.Writeln(". CAPABILITY")
	line := c.ExpectPattern(`\* CAPABILITY *`)
	require.Contains(t, line, "CONDSTORE")
	c.ExpectOK()
}
