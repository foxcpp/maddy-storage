package foldercore

import (
	"strings"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	j "github.com/go-jet/jet/v2/sqlite"
)

// EscapeLike escapes the LIKE metacharacters in a literal that is about to be
// embedded in a prefix pattern. Callers append "%" after it.
var EscapeLike = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// FilterConds translates a folder filter to the list of ANDed predicates. It
// returns nil when the filter constrains nothing, never a tautology: nil means
// "no clause", and WHERE(nil) omits it, whereas j.Bool(true) would serialize a
// stray placeholder.
func FilterConds(f *folder.Filter, c FoldersColumns, k Kernel) []j.BoolExpression {
	// regexp is handled in GetByAccount

	var conds []j.BoolExpression

	if f.NameContains != nil {
		conds = append(conds, k.LikeEscape(c.Name, "%"+EscapeLike.Replace(*f.NameContains)+"%", `\`))
	}
	if f.Path != nil {
		conds = append(conds, c.Path.EQ(j.String(*f.Path)))
	}
	if f.PathPrefix != nil {
		conds = append(conds, k.LikeEscape(c.Path, EscapeLike.Replace(*f.PathPrefix)+"%", `\`))
	}
	if f.ParentID != nil {
		conds = append(conds, c.ParentID.EQ(k.ULID(*f.ParentID)))
	}
	if f.ParentPath != nil {
		conds = append(conds, k.LikeEscape(c.Path, EscapeLike.Replace(*f.ParentPath)+folder.PathSeparator+"%", `\`))
	}
	if f.Subscribed != nil {
		subNum := int64(0)
		if *f.Subscribed {
			subNum = 1
		}
		conds = append(conds, c.Subscribed.EQ(j.Int(subNum)))
	}
	if f.HasRole != nil {
		if *f.HasRole {
			conds = append(conds, c.Role.IS_NOT_NULL())
		} else {
			conds = append(conds, c.Role.IS_NULL())
		}
	}
	if f.Role != nil {
		conds = append(conds, c.Role.EQ(j.String(string(*f.Role))))
	}

	return conds
}

// AccountWhere scopes a query to one account and ANDs the filter's predicates
// and any extra predicate on top.
func AccountWhere(accountID uuid.UUID, f *folder.Filter, c FoldersColumns, k Kernel, extra ...j.BoolExpression) j.BoolExpression {
	where := c.AccountID.EQ(k.ULID(accountID))
	for _, cond := range extra {
		where = where.AND(cond)
	}
	for _, cond := range FilterConds(f, c, k) {
		where = where.AND(cond)
	}
	return where
}

// OrderKey returns the ORDER BY clauses for a folder order.
//
// OrderBySortOrderDesc deliberately sorts sort_order ASCENDING with the name
// DESC; this mirrors the pre-existing repository behaviour (its
// folder.Order.Compare/Less are what MOVE and delivery use) and is not fixed
// here.
func OrderKey(o folder.Order, c FoldersColumns) []j.OrderByClause {
	switch o {
	case folder.OrderBySortOrder:
		return []j.OrderByClause{c.SortOrder.ASC(), c.Name.ASC()}
	case folder.OrderBySortOrderDesc:
		return []j.OrderByClause{c.SortOrder.ASC(), c.Name.DESC()}
	case folder.OrderByCreatedAt:
		return []j.OrderByClause{c.CreatedAt.ASC(), c.Name.ASC()}
	case folder.OrderByCreatedAtDesc:
		return []j.OrderByClause{c.CreatedAt.DESC(), c.Name.DESC()}
	case folder.OrderByName:
		return []j.OrderByClause{c.Name.ASC()}
	case folder.OrderByNameDesc:
		return []j.OrderByClause{c.Name.DESC()}
	default:
		panic("unknown sort order")
	}
}

// IsAnchored reports whether the pattern starts with "^" and ends with "$"
// (unescaped).
func IsAnchored(pattern string) bool {
	if !strings.HasPrefix(pattern, "^") || !strings.HasSuffix(pattern, "$") {
		return false
	}

	backslashes := 0
	for i := len(pattern) - 2; i >= 0 && pattern[i] == '\\'; i-- {
		backslashes++
	}
	return backslashes%2 == 0
}

// RangeConds returns nil if the range does not limit anything. An explicitly
// empty Values set (non-nil, zero length) matches nothing and renders
// j.Bool(false) -- identical in both dialects, so no kernel is needed.
//
// col is the column the range applies to. Callers resolve it: folder_entries.uid
// for a UID range, or the seqnums.seq column when rang.SeqNum asks for a
// sequence-number range. Keeping the choice at the call site is what lets this
// function stay dialect-neutral (it never names table.FolderEntries).
func RangeConds(rang folder.Range, col j.ColumnInteger) j.BoolExpression {
	var conds []j.BoolExpression
	if len(rang.Values) != 0 {
		vals := make([]j.Expression, len(rang.Values))
		for i, v := range rang.Values {
			vals[i] = j.Int(int64(v))
		}
		conds = append(conds, col.IN(vals...))
	}
	for _, inter := range rang.Intervals {
		conds = append(conds, col.BETWEEN(j.Int(int64(inter.Since)), j.Int(int64(inter.Until))))
	}

	switch {
	case len(conds) == 0 && rang.Values != nil:
		// Explicitly empty set matches nothing. Do not rely on "IN (NULL)"
		// here as it is NULL (not false) and so survives no negation.
		return j.Bool(false)
	case len(conds) == 0:
		return nil
	}

	cond := conds[0]
	for _, c := range conds[1:] {
		cond = cond.OR(c)
	}
	return cond
}
