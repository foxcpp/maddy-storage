package storagecli

import (
	"fmt"
	"strconv"

	"github.com/urfave/cli/v2"
)

// inheritKeyword is the argument that clears an override again.
const inheritKeyword = "default"

func (a AppProvider) showQuota(c *cli.Context) error {
	app, err := a(c)
	if err != nil {
		return err
	}

	if c.NArg() != 1 {
		return cli.Exit("Account name is required", 2)
	}

	acct, err := app.Accounts.GetByName(c.Context, c.Args().First())
	if err != nil {
		return err
	}

	overrides, err := app.Quota.GetAccountQuota(c.Context, acct.ID)
	if err != nil {
		return err
	}
	eff, err := app.Quota.GetQuotaAtFolder(c.Context, acct.ID, "")
	if err != nil {
		return err
	}
	usage, err := app.Quota.GetUsage(c.Context, acct.ID)
	if err != nil {
		return err
	}

	fmt.Printf("%-18s %s\n", "Max messages:",
		limitString(uint64(eff.MaxMessagesCount), overrides.MaxMessagesCount != nil))
	fmt.Printf("%-18s %s\n", "Max storage bytes:",
		limitString(eff.MaxStorageBytes, overrides.MaxStorageBytes != nil))
	fmt.Printf("%-18s %d messages, %d bytes\n", "Usage:", usage.MessagesCount, usage.StorageBytes)

	return nil
}

// limitString renders a limit the way an operator reasons about it: zero is
// not a limit of zero but the absence of a limit.
func limitString(v uint64, override bool) string {
	origin := "default"
	if override {
		origin = "override"
	}

	if v == 0 {
		return fmt.Sprintf("unlimited (%s)", origin)
	}
	return fmt.Sprintf("%d (%s)", v, origin)
}

func (a AppProvider) setQuotaMaxMessages(c *cli.Context) error {
	app, err := a(c)
	if err != nil {
		return err
	}

	if c.NArg() != 2 {
		return cli.Exit("Account name and message count are required", 2)
	}

	limit, err := parseLimit(c.Args().Get(1), 32)
	if err != nil {
		return err
	}

	acct, err := app.Accounts.GetByName(c.Context, c.Args().First())
	if err != nil {
		return err
	}

	var value *uint32
	if limit != nil {
		v := uint32(*limit)
		value = &v
	}
	if err := app.Quota.SetMaxMessageCount(c.Context, acct.ID, value); err != nil {
		return err
	}

	printLimit("Max messages", limit)
	return nil
}

func (a AppProvider) setQuotaMaxTotalSize(c *cli.Context) error {
	app, err := a(c)
	if err != nil {
		return err
	}

	if c.NArg() != 2 {
		return cli.Exit("Account name and total size are required", 2)
	}

	limit, err := parseLimit(c.Args().Get(1), 64)
	if err != nil {
		return err
	}

	acct, err := app.Accounts.GetByName(c.Context, c.Args().First())
	if err != nil {
		return err
	}

	if err := app.Quota.SetMaxStorageBytes(c.Context, acct.ID, limit); err != nil {
		return err
	}

	printLimit("Max storage bytes", limit)
	return nil
}

// parseLimit reads a setter argument. The inherit keyword yields a nil limit,
// which clears the override; anything else must be a decimal number.
func parseLimit(arg string, bits int) (*uint64, error) {
	if arg == inheritKeyword || arg == "unset" {
		return nil, nil
	}

	v, err := strconv.ParseUint(arg, 10, bits)
	if err != nil {
		return nil, cli.Exit(fmt.Sprintf("invalid number: %q", arg), 2)
	}

	return &v, nil
}

func printLimit(name string, limit *uint64) {
	if limit == nil {
		fmt.Printf("%s: %s\n", name, inheritKeyword)
		return
	}
	fmt.Printf("%s: %d\n", name, *limit)
}
