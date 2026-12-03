package accountcore

import (
	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
)

func OrderKey(o account.Order) j.OrderByClause {
	switch o {
	case account.OrderID:
		return table.Accounts.ID.ASC()
	case account.OrderName:
		return table.Accounts.Name.ASC()
	default:
		panic("unknown order key")
	}
}
