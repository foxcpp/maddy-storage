package storagecli

import (
	"github.com/urfave/cli/v2"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
)

type AppProvider func(ctx *cli.Context) (App, error)

type App struct {
	Accounts accountusecase.Account
	Folders  folderusecase.Folder
	Message  messageusecase.Usecase
	Quota    *quotausecase.Usecase

	DB sqlcommon.DB
}

func BuildCommands(provider AppProvider) cli.Commands {
	return cli.Commands{
		{
			Name:  "db",
			Usage: "Global DB management commands",
			Subcommands: []*cli.Command{
				{
					Name:   "migrations-up",
					Usage:  "Update DB schema to the latest revision (logs nothing on success)",
					Action: provider.migrationsUp,
				},
				{
					Name:   "migrations-down",
					Usage:  "Update DB schema to the previous revision",
					Action: provider.migrationsDown,
				},
			},
		},
		{
			Name:  "account",
			Usage: "Storage account management",
			Subcommands: []*cli.Command{
				{
					Name:   "list",
					Usage:  "List existing accounts",
					Action: provider.listAccounts,
				},
				{
					Name:      "create",
					Usage:     "Create new account",
					Args:      true,
					ArgsUsage: "<account name>",
					Action:    provider.createAccount,
				},
				{
					Name:      "delete",
					Usage:     "Delete an account",
					Args:      true,
					ArgsUsage: "<account name>",
					Action:    provider.deleteAccount,
				},
			},
		},
		{
			Name:  "folder",
			Usage: "Folders management",
			Subcommands: []*cli.Command{
				{
					Name:      "list",
					Usage:     "List account's folders",
					Args:      true,
					ArgsUsage: "<account name>",
					Action:    provider.listFolders,
				},
				{
					Name:      "create",
					Usage:     "Create new folder",
					Args:      true,
					ArgsUsage: "<account name> <folder name> [role]",
					Flags: []cli.Flag{
						&cli.BoolFlag{
							Name:    "parent",
							Aliases: []string{"p"},
							Usage:   "Create parent directories if necessary",
						},
					},
					Action: provider.createFolder,
				},
				{
					Name:      "rename",
					Usage:     "Rename a folder",
					Args:      true,
					ArgsUsage: "<account name> <old path> <new path>",
					Flags: []cli.Flag{
						&cli.BoolFlag{
							Name:    "parent",
							Aliases: []string{"p"},
							Usage:   "Create parent directories if necessary",
						},
					},
					Action: provider.renameFolder,
				},
				{
					Name:      "delete",
					Usage:     "Delete a folder",
					Args:      true,
					ArgsUsage: "<account name> <folder name>",
					Flags: []cli.Flag{
						&cli.BoolFlag{
							Name:    "recursive",
							Aliases: []string{"r"},
							Usage:   "Also delete children folders",
						},
					},
					Action: provider.deleteFolder,
				},
			},
		},
		{
			Name:  "quotas",
			Usage: "Account quota management",
			Subcommands: []*cli.Command{
				{
					Name:      "show",
					Usage:     "Show effective limits and current usage",
					Args:      true,
					ArgsUsage: "<account name>",
					Action:    provider.showQuota,
				},
				{
					Name:      "set-max-messages",
					Usage:     "Set the account's message count limit",
					Args:      true,
					ArgsUsage: "<account name> <count|default>",
					Action:    provider.setQuotaMaxMessages,
				},
				{
					Name:      "set-max-total-size",
					Usage:     "Set the account's total storage limit in bytes",
					Args:      true,
					ArgsUsage: "<account name> <bytes|default>",
					Action:    provider.setQuotaMaxTotalSize,
				},
			},
		},
		{
			Name:        "messages",
			Usage:       "Messages management",
			Subcommands: []*cli.Command{},
		},
	}
}
