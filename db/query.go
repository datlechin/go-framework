package db

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.laravel.com/internal/queryarg"
)

// Query builds and executes SQL queries against a table or subquery, started
// with [Table] or [TableSub]. Every builder method returns a new Query rather
// than mutating the receiver, so you can store a base query, branch from it,
// and run it repeatedly against different contexts:
//
//	active := db.Table("users").Where("active", "=", true)
//	total, err := active.Count(ctx)
//	users, err := active.OrderBy("name").Limit(20).Get[User](ctx)
//
// [Query.Get] and [Query.First] scan rows into structs by matching each
// exported field's snake-case name (or its `db:"..."` tag) to a column name.
// Extra columns are ignored, and SQL NULL scans into pointer fields as nil.
// When a query reads every column (no [Query.Select], or whole-table selections
// such as "posts.*"), any struct field without a matching column returns an
// error so misspelled tags fail immediately.
//
// Query binds all values as parameters and quotes table and column identifiers.
// Never pass untrusted user input as an operator or raw SQL expression. Any
// invalid clause, such as an unrecognized operator, defers its error until a
// terminal method runs.
type Query struct {
	// db is the connection from On, or nil for the connection of the ctx
	// that runs the query.
	db    *DB
	table string
	// from is the subquery that TableSub reads from, under the alias in
	// table, or nil for the table itself.
	from     fragment
	distinct bool
	columns  []selected
	joins    []fragment
	// joined are the tables that joins read, as in "users as u", in order,
	// with "" for a subquery.
	joined []string
	wheres []condition
	// scope is the active Scope call's floor in wheres, or nil outside Scope.
	scope *scopeFrame
	// groups are the columns that GroupBy groups by.
	groups  []string
	havings []condition
	orders  []order
	// limit is the most rows to read when hasLimit is true.
	limit    int
	hasLimit bool
	offset   int
	// limitPer is the column whose groups limit and offset count, or "" for
	// every row together.
	limitPer string
	lock     string
	// wait is what a locking read does about rows that another
	// transaction locked: "" waits, and "nowait" and "skip locked" don't.
	wait   string
	unions []union
	// keys are the columns a page of ChunkByID or CursorPaginate reads its
	// keys from, or nil for another query.
	keys *pageKeys
	err  error
}

// A union is another query whose rows a query adds to its own.
type union struct {
	query *Query
	all   bool
}

// A fragment is a clause's SQL, which it writes for the dialect of the
// connection that runs the query.
type fragment func(conn *DB) (Expr, error)

// A selected is an item of a query's select list: the column that Select
// names, as in "posts.id" or "users.name as author", or "" for raw SQL or a
// subquery, and its SQL.
type selected struct {
	name string
	sql  fragment
}

// named returns the select list item for column, as Select names it.
func named(column string) selected {
	return selected{name: column}
}

// unnamed returns the select list item for sql, which names no column.
func unnamed(sql fragment) selected {
	return selected{sql: sql}
}

// fragments returns the SQL of each item of columns.
func fragments(columns []selected) []fragment {
	out := make([]fragment, len(columns))
	for i, column := range columns {
		if column.sql != nil {
			out[i] = column.sql
		} else {
			col := column.name
			out[i] = func(conn *DB) (Expr, error) {
				sql, err := conn.dialect.selected(col)
				return Expr{SQL: sql}, err
			}
		}
	}

	return out
}

// fixed returns a fragment that's the same SQL on every dialect.
func fixed(sql string, args ...any) fragment {
	expr := expanded(sql, args)

	return func(*DB) (Expr, error) { return expr, expr.err }
}

// quoted returns a fragment that's an identifier, quoted for the dialect.
func quoted(identifier string) fragment {
	return func(conn *DB) (Expr, error) { return Expr{SQL: conn.quote(identifier)}, nil }
}

type condKind uint8

const (
	condFragment condKind = iota
	condCompare
	condIn
)

type condition struct {
	boolean string
	kind    condKind
	sql     fragment
	column  string
	op      string
	value   any
	values  []any
}

// An order sorts the rows by its SQL. For cursor pagination, column and
// desc name what an OrderBy sorts by. A raw order has no column.
type order struct {
	column string
	desc   bool
	sql    fragment
}

// Expr holds a raw SQL fragment and the parameter values bound to its ?
// placeholders. Write ?? for a literal question mark.
type Expr struct {
	// SQL is the raw SQL fragment with ? placeholders.
	SQL string
	// Args holds the parameter values bound to SQL's placeholders.
	Args []any
	// err is why the expression can't be written, such as an empty [In].
	err error
}

// Raw constructs an [Expr] from raw SQL and bound arguments for use as a
// column, condition, or update value:
//
//	db.Table("posts").Update(ctx, db.Values{"views": db.Raw("views + ?", 1)})
//
// Any argument that is itself an [Expr], such as one returned by [In], expands
// its SQL and arguments inline at its ? placeholder.
func Raw(sql string, args ...any) Expr {
	return expanded(sql, args)
}

// Values maps column names to values for inserts and updates. A value may be a
// Go scalar, a [database/sql/driver.Valuer], or a raw [Expr].
type Values map[string]any

// On returns a copy of the query bound to conn instead of using the connection
// carried by ctx. Use On when working with a standalone [*DB] from [Open]:
//
//	users, err := db.Table("users").On(conn).Get[User](ctx)
func (q *Query) On(conn *DB) *Query {
	c := q.clone()
	c.db = conn

	return c
}

// conn returns the connection the query runs on with ctx.
func (q *Query) conn(ctx context.Context) *DB {
	if q.db != nil {
		return q.db
	}

	return connection(ctx, "a db.Table query")
}

func (q *Query) clone() *Query {
	c := *q
	c.columns = slices.Clip(q.columns)
	c.joins = slices.Clip(q.joins)
	c.joined = slices.Clip(q.joined)
	c.wheres = slices.Clip(q.wheres)
	c.groups = slices.Clip(q.groups)
	c.havings = slices.Clip(q.havings)
	c.orders = slices.Clip(q.orders)
	c.unions = slices.Clip(q.unions)

	return &c
}

func (q *Query) fail(err error) *Query {
	c := q.clone()
	if c.err == nil {
		c.err = err
	}

	return c
}

// Select appends columns to the select list. Column names may include aliases
// (such as "users.name as author"), JSON paths (such as "options->language as
// language"), and aggregate expressions (such as "max(posts.id) as latest_id").
// Without Select, the query reads every column (*).
func (q *Query) Select(columns ...string) *Query {
	c := q.clone()
	c.columns = slices.Grow(c.columns, len(columns))
	for _, column := range columns {
		c.columns = append(c.columns, named(column))
	}

	return c
}

// Reselect replaces any previously selected columns with columns, using the
// same syntax as [Query.Select].
func (q *Query) Reselect(columns ...string) *Query {
	c := q.clone()
	c.columns = nil

	return c.Select(columns...)
}

// SelectRaw appends a raw SQL expression to the select list, such as
// "count(*) as total".
func (q *Query) SelectRaw(sql string, args ...any) *Query {
	c := q.clone()
	c.columns = append(c.columns, unnamed(fixed(sql, args...)))

	return c
}

// Distinct returns only unique rows from the query. On PostgreSQL, selecting a
// json column with Distinct fails because json has no equality operator; use
// jsonb columns instead.
func (q *Query) Distinct() *Query {
	c := q.clone()
	c.distinct = true

	return c
}

// SelectSub appends a scalar subquery to the select list under alias:
//
//	posts := db.Table("posts").SelectRaw("count(*)").WhereColumn("posts.user_id", "=", "users.id")
//	users, err := db.Table("users").Select("name").SelectSub(posts, "posts_count").Get[User](ctx)
func (q *Query) SelectSub(sub *Query, alias string) *Query {
	c := q.clone()
	c.columns = append(c.columns, unnamed(subquery(sub, alias)))

	return c
}

// SelectExists appends a boolean EXISTS subquery to the select list under alias:
//
//	posts := db.Table("posts").SelectRaw("1").WhereColumn("posts.user_id", "=", "users.id")
//	users, err := db.Table("users").Select("name").SelectExists(posts, "has_posts").Get[User](ctx)
func (q *Query) SelectExists(sub *Query, alias string) *Query {
	c := q.clone()
	c.columns = append(c.columns, unnamed(func(conn *DB) (Expr, error) {
		sql, args, err := sub.compileSelect(conn)
		return Expr{SQL: "exists (" + sql + ") as " + conn.dialect.quotePart(alias), Args: args}, err
	}))

	return c
}

// TableSub starts a [Query] that selects from the result set of subquery sub
// under alias, analogous to [Table]:
//
//	totals := db.Table("orders").Select("user_id").SelectRaw("sum(total) as spent").GroupBy("user_id")
//	customers, err := db.TableSub(totals, "totals").Where("spent", ">", 1000).Get[Customer](ctx)
//
// Queries started with TableSub are read-only; calling insert, update, delete,
// or truncate methods on them returns an error.
func TableSub(sub *Query, alias string) *Query {
	return &Query{table: alias, from: subquery(sub, alias)}
}

// subquery returns the fragment for a subquery under alias, as in
// (select ...) as "alias".
func subquery(sub *Query, alias string) fragment {
	return func(conn *DB) (Expr, error) {
		sql, args, err := sub.compileSelect(conn)
		return Expr{SQL: "(" + sql + ") as " + conn.dialect.quotePart(alias), Args: args}, err
	}
}

// Join adds an inner join between the query and table, such as
// Join("posts", "posts.user_id", "=", "users.id").
func (q *Query) Join(table, first, operator, second string) *Query {
	return q.join("inner join", table, first, operator, second)
}

// LeftJoin adds a left outer join, keeping unmatched rows from the main query
// with NULL in the joined columns.
func (q *Query) LeftJoin(table, first, operator, second string) *Query {
	return q.join("left join", table, first, operator, second)
}

// RightJoin adds a right outer join, keeping unmatched rows from table with
// NULL in the main query's columns.
func (q *Query) RightJoin(table, first, operator, second string) *Query {
	return q.join("right join", table, first, operator, second)
}

// CrossJoin adds a cross join, producing the Cartesian product of the query
// and table.
func (q *Query) CrossJoin(table string) *Query {
	c := q.clone()
	c.joined = append(c.joined, table)
	c.joins = append(c.joins, func(conn *DB) (Expr, error) {
		return Expr{SQL: "cross join " + conn.quote(table)}, nil
	})

	return c
}

// JoinOn adds an inner join using custom join conditions built inside on with
// [Query.WhereColumn] and other Where methods:
//
//	q.LeftJoinOn("refunds as r", func(q *db.Query) *db.Query {
//		return q.WhereColumn("r.order_id", "=", "o.id").Where("r.status", "=", "approved")
//	})
//
// Leaving on empty causes the query to return an error; use [Query.CrossJoin]
// when no join condition is needed.
func (q *Query) JoinOn(table string, on func(q *Query) *Query) *Query {
	return q.joinOn("inner join", table, quoted(table), on)
}

// LeftJoinOn adds a left outer join using custom join conditions built inside
// on, as in [Query.JoinOn].
func (q *Query) LeftJoinOn(table string, on func(q *Query) *Query) *Query {
	return q.joinOn("left join", table, quoted(table), on)
}

// RightJoinOn adds a right outer join using custom join conditions built inside
// on, as in [Query.JoinOn].
func (q *Query) RightJoinOn(table string, on func(q *Query) *Query) *Query {
	return q.joinOn("right join", table, quoted(table), on)
}

// JoinSub adds an inner join against the result set of subquery sub under
// alias:
//
//	latest := db.Table("posts").Select("user_id").SelectRaw("max(created_at) as last_posted_at").GroupBy("user_id")
//	q := db.Table("users").JoinSub(latest, "latest", "latest.user_id", "=", "users.id")
func (q *Query) JoinSub(sub *Query, alias, first, operator, second string) *Query {
	return q.joinOn("inner join", "", subquery(sub, alias), onColumns(first, operator, second))
}

// JoinSubOn adds an inner join against the result set of subquery sub under
// alias, using custom join conditions built inside on as in [Query.JoinOn].
func (q *Query) JoinSubOn(sub *Query, alias string, on func(q *Query) *Query) *Query {
	return q.joinOn("inner join", "", subquery(sub, alias), on)
}

// LeftJoinSub adds a left outer join against the result set of subquery sub
// under alias.
func (q *Query) LeftJoinSub(sub *Query, alias, first, operator, second string) *Query {
	return q.joinOn("left join", "", subquery(sub, alias), onColumns(first, operator, second))
}

func (q *Query) join(kind, table, first, operator, second string) *Query {
	return q.joinOn(kind, table, quoted(table), onColumns(first, operator, second))
}

// onColumns returns the condition of a join that compares two columns.
func onColumns(first, operator, second string) func(q *Query) *Query {
	return func(q *Query) *Query { return q.WhereColumn(first, operator, second) }
}

// joinOn adds a join of source, which reads table, or a subquery when
// table is "".
func (q *Query) joinOn(kind, table string, source fragment, on func(q *Query) *Query) *Query {
	inner := on(&Query{table: q.table})
	if inner.err != nil {
		return q.fail(inner.err)
	}
	if len(inner.wheres) == 0 {
		return q.fail(fmt.Errorf("db: a %s needs a condition: add one in the function, or use CrossJoin", kind))
	}

	c := q.clone()
	c.joined = append(c.joined, table)
	c.joins = append(c.joins, func(conn *DB) (Expr, error) {
		table, err := source(conn)
		if err != nil {
			return Expr{}, err
		}
		condition, args, err := conditionSQL(conn, inner.wheres)

		return Expr{SQL: kind + " " + table.SQL + " on " + condition, Args: append(table.Args, args...)}, err
	})

	return c
}

var operators = []string{"=", "<>", "!=", "<", "<=", ">", ">=", "like", "not like"}

func checkOperator(operator string) (string, error) {
	if slices.Contains(operators, operator) {
		return operator, nil
	}
	op := strings.ToLower(strings.TrimSpace(operator))
	if !slices.Contains(operators, op) {
		return "", fmt.Errorf("db: %q isn't an operator: use one of %s", operator, strings.Join(operators, ", "))
	}

	return op, nil
}

// Where adds an AND condition comparing column with value using operator, such
// as Where("votes", ">", 100). Comparing with nil or a nil pointer translates
// "=" to IS NULL and "<>" or "!=" to IS NOT NULL. value may also be a raw
// [Expr] or a scalar subquery.
//
// column may include a JSON path such as "options->language" or
// "options->languages[0]". Pass a Go value matching the JSON type: a number for
// JSON numbers, a bool for JSON booleans, and a string for JSON strings.
func (q *Query) Where(column, operator string, value any) *Query {
	return q.where("and", column, operator, value)
}

// OrWhere adds an OR condition comparing column with value using operator, as
// in [Query.Where].
func (q *Query) OrWhere(column, operator string, value any) *Query {
	return q.where("or", column, operator, value)
}

// WhereEq adds an AND equality condition (column = value), as in [Query.Where].
func (q *Query) WhereEq(column string, value any) *Query { return q.where("and", column, "=", value) }

// WhereEqIf adds [Query.WhereEq] only when condition is true.
func (q *Query) WhereEqIf(condition bool, column string, value any) *Query {
	if !condition {
		return q
	}

	return q.WhereEq(column, value)
}

// WhereNe adds an AND inequality condition (column != value), as in [Query.Where].
func (q *Query) WhereNe(column string, value any) *Query { return q.where("and", column, "!=", value) }

// WhereGt adds an AND greater-than condition (column > value), as in [Query.Where].
func (q *Query) WhereGt(column string, value any) *Query { return q.where("and", column, ">", value) }

// WhereGe adds an AND greater-than-or-equal condition (column >= value), as in
// [Query.Where].
func (q *Query) WhereGe(column string, value any) *Query { return q.where("and", column, ">=", value) }

// WhereLt adds an AND less-than condition (column < value), as in [Query.Where].
func (q *Query) WhereLt(column string, value any) *Query { return q.where("and", column, "<", value) }

// WhereLe adds an AND less-than-or-equal condition (column <= value), as in
// [Query.Where].
func (q *Query) WhereLe(column string, value any) *Query { return q.where("and", column, "<=", value) }

// OrWhereEq adds an OR equality condition (column = value), as in [Query.OrWhere].
func (q *Query) OrWhereEq(column string, value any) *Query { return q.where("or", column, "=", value) }

// OrWhereNe adds an OR inequality condition (column != value), as in [Query.OrWhere].
func (q *Query) OrWhereNe(column string, value any) *Query { return q.where("or", column, "!=", value) }

// OrWhereGt adds an OR greater-than condition (column > value), as in [Query.OrWhere].
func (q *Query) OrWhereGt(column string, value any) *Query { return q.where("or", column, ">", value) }

// OrWhereGe adds an OR greater-than-or-equal condition (column >= value), as in
// [Query.OrWhere].
func (q *Query) OrWhereGe(column string, value any) *Query { return q.where("or", column, ">=", value) }

// OrWhereLt adds an OR less-than condition (column < value), as in [Query.OrWhere].
func (q *Query) OrWhereLt(column string, value any) *Query { return q.where("or", column, "<", value) }

// OrWhereLe adds an OR less-than-or-equal condition (column <= value), as in
// [Query.OrWhere].
func (q *Query) OrWhereLe(column string, value any) *Query { return q.where("or", column, "<=", value) }

func (q *Query) where(boolean, column, operator string, value any) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}

	c := q.clone()
	c.wheres = append(c.wheres, condition{
		boolean: boolean,
		kind:    condCompare,
		column:  column,
		op:      op,
		value:   value,
	})

	return c
}

// operand returns the SQL for a value: a placeholder, a raw expression, a
// subquery, or a vector.
func (d *DB) operand(value any) (Expr, error) {
	switch v := value.(type) {
	case Expr:
		return v, v.err
	case *Query:
		sql, args, err := v.compileSelect(d)
		return Expr{SQL: "(" + sql + ")", Args: args}, err
	case Vector:
		return vectorValue(d.dialect, v)
	}

	return Expr{SQL: "?", Args: []any{value}}, nil
}

func (q *Query) add(boolean string, sql fragment) *Query {
	c := q.clone()
	c.wheres = append(c.wheres, condition{boolean: boolean, sql: sql})

	return c
}

// WhereGroup wraps the conditions built inside group in parentheses and joins
// them to prior conditions with AND:
//
//	q.WhereGroup(func(q *db.Query) *db.Query {
//		return q.Where("role", "=", "admin").OrWhere("votes", ">", 100)
//	})
func (q *Query) WhereGroup(group func(q *Query) *Query) *Query {
	return q.group("and", group)
}

// OrWhereGroup wraps the conditions built inside group in parentheses and joins
// them to prior conditions with OR.
func (q *Query) OrWhereGroup(group func(q *Query) *Query) *Query {
	return q.group("or", group)
}

func (q *Query) group(boolean string, group func(q *Query) *Query) *Query {
	inner := group(&Query{table: q.table})
	if inner.err != nil {
		return q.fail(inner.err)
	}
	if len(inner.wheres) == 0 {
		return q
	}

	return q.add(boolean, parenthesized(inner.wheres))
}

// WhereGroupOn defers building a parenthesized AND condition group until the
// query runs so group can inspect the active [*DB], such as its registered
// [DB.Morphs].
func (q *Query) WhereGroupOn(group func(conn *DB, q *Query) *Query) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		inner := group(conn, &Query{table: q.table})
		if inner.err != nil {
			return Expr{}, inner.err
		}
		if len(inner.wheres) == 0 {
			return Expr{SQL: "1 = 1"}, nil
		}

		return parenthesized(inner.wheres)(conn)
	})
}

// A scopeFrame marks where an active [Query.Scope] call's own conditions start
// in Query.wheres, so nested scopes only regroup conditions inside their
// enclosing scope and Scope can tell whether its callback built on base.
type scopeFrame struct {
	floor int
}

// Scope applies scope to q and parenthesizes any conditions scope adds so an
// [Query.OrWhere] inside scope cannot broaden conditions outside it. If q
// already contains top-level OR conditions, Scope parenthesizes them too so
// the scoped conditions constrain all prior branches.
func (q *Query) Scope(scope func(q *Query) *Query) *Query {
	parentFloor := 0
	if q.scope != nil {
		parentFloor = q.scope.floor
	}

	before := slices.Clone(q.wheres)
	segment := before[parentFloor:]
	if slices.ContainsFunc(segment[min(1, len(segment)):], func(c condition) bool { return c.boolean == "or" }) {
		before = append(before[:parentFloor:parentFloor], condition{boolean: "and", sql: parenthesized(segment)})
	}

	frame := &scopeFrame{floor: len(before)}
	base := q.clone()
	base.wheres = before
	base.scope = frame

	scoped := scope(base)
	if q.err != nil {
		return q
	}
	if scoped.err != nil {
		return scoped
	}

	added := scoped.wheres
	if scoped.scope == frame {
		added = scoped.wheres[frame.floor:]
	}

	c := scoped.clone()
	c.scope = q.scope
	if len(added) == 0 {
		c.wheres = slices.Clone(q.wheres)

		return c
	}

	c.wheres = append(slices.Clone(before), condition{boolean: "and", sql: parenthesized(slices.Clone(added))})

	return c
}

// parenthesized returns the conditions as one, in parentheses.
func parenthesized(conditions []condition) fragment {
	return func(conn *DB) (Expr, error) {
		sql, args, err := conditionSQL(conn, conditions)
		return Expr{SQL: "(" + sql + ")", Args: args}, err
	}
}

// WhereIn filters rows where column matches any element of values, which must
// be a slice, an array, or a [*Query] subquery. An empty slice matches no rows.
// Passing any other type causes the query to return an error.
func (q *Query) WhereIn(column string, values any) *Query {
	return q.whereIn(column, "in", values)
}

// WhereNotIn filters rows where column does not match any element of values,
// which must be a slice, an array, or a [*Query] subquery. An empty slice
// matches every row.
func (q *Query) WhereNotIn(column string, values any) *Query {
	return q.whereIn(column, "not in", values)
}

func (q *Query) whereIn(column, operator string, values any) *Query {
	if sub, ok := values.(*Query); ok {
		return q.add("and", func(conn *DB) (Expr, error) {
			d := conn.dialect
			left, err := d.column(column)
			if err != nil {
				return Expr{}, err
			}
			operand, err := conn.operand(sub)

			return Expr{SQL: left + " " + operator + " " + operand.SQL, Args: operand.Args}, err
		})
	}

	args, ok := elements(values)
	switch {
	case !ok:
		return q.fail(fmt.Errorf("db: WhereIn needs a slice or a subquery, but it was given %T", values))
	case len(args) == 0 && operator == "in":
		return q.add("and", fixed("0 = 1"))
	case len(args) == 0:
		return q.add("and", fixed("1 = 1"))
	}

	c := q.clone()
	c.wheres = append(c.wheres, condition{
		boolean: "and",
		kind:    condIn,
		column:  column,
		op:      operator,
		values:  args,
	})

	return c
}

// WhereNull filters rows where column is NULL.
func (q *Query) WhereNull(column string) *Query {
	return q.addColumn(column, "%s is null")
}

// WhereNotNull filters rows where column is not NULL.
func (q *Query) WhereNotNull(column string) *Query {
	return q.addColumn(column, "%s is not null")
}

// addColumn adds a condition on a column, which format places.
func (q *Query) addColumn(column, format string) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		sql, err := d.column(column)
		return Expr{SQL: fmt.Sprintf(format, sql)}, err
	})
}

// WhereBetween filters rows where column is between low and high, inclusive.
func (q *Query) WhereBetween(column string, low, high any) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		left, bind, err := d.compared(column, low, high)
		if err != nil {
			return Expr{}, err
		}
		from, err := conn.operand(bind(low))
		if err != nil {
			return Expr{}, err
		}
		to, err := conn.operand(bind(high))

		return Expr{SQL: left + " between " + from.SQL + " and " + to.SQL, Args: append(slices.Clone(from.Args), to.Args...)}, err
	})
}

// WhereColumn filters rows by comparing two columns using operator, such as
// WhereColumn("updated_at", ">", "created_at").
func (q *Query) WhereColumn(first, operator, second string) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		left, err := d.column(first)
		if err != nil {
			return Expr{}, err
		}
		right, err := d.column(second)

		return Expr{SQL: left + " " + op + " " + right}, err
	})
}

// WhereExists filters rows for which subquery sub returns at least one row.
// Qualify outer columns with their table name when correlating sub:
//
//	orders := db.Table("orders").WhereColumn("orders.user_id", "=", "users.id")
//	customers := db.Table("users").WhereExists(orders)
func (q *Query) WhereExists(sub *Query) *Query {
	return q.exists("exists", sub)
}

// WhereNotExists filters rows for which subquery sub returns no rows.
func (q *Query) WhereNotExists(sub *Query) *Query {
	return q.exists("not exists", sub)
}

func (q *Query) exists(operator string, sub *Query) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		sql, args, err := sub.compileSelect(conn)
		return Expr{SQL: operator + " (" + sql + ")", Args: args}, err
	})
}

// WhereSub filters rows by comparing the scalar result of subquery sub against
// value using operator:
//
//	plan := db.Table("plans").Select("name").WhereColumn("plans.id", "=", "users.plan_id")
//	pro := db.Table("users").WhereSub(plan, "=", "Pro")
//
// Comparing with nil translates "=" to IS NULL and "<>" or "!=" to IS NOT NULL,
// matching [Query.Where].
func (q *Query) WhereSub(sub *Query, operator string, value any) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		left, err := conn.operand(sub)
		if err != nil {
			return Expr{}, err
		}

		return comparison(conn, left, op, value)
	})
}

// comparison returns the condition that left compares with value, where
// nil, or a nil pointer such as (*int)(nil), is NULL.
func comparison(conn *DB, left Expr, op string, value any) (Expr, error) {
	if isNilValue(value) {
		switch op {
		case "=":
			return Expr{SQL: left.SQL + " is null", Args: left.Args}, nil
		case "<>", "!=":
			return Expr{SQL: left.SQL + " is not null", Args: left.Args}, nil
		}
	}
	operand, err := conn.operand(value)

	return Expr{SQL: left.SQL + " " + op + " " + operand.SQL, Args: append(slices.Clone(left.Args), operand.Args...)}, err
}

// WhereDistinctFrom filters rows where column differs from value using
// null-safe comparison, so a NULL column matches a non-nil value instead of
// being dropped as it would with [Query.Where] and "<>":
//
//	q.WhereDistinctFrom("team_id", teamID)
func (q *Query) WhereDistinctFrom(column string, value any) *Query {
	return q.distinctFrom(column, value, false)
}

// WhereNotDistinctFrom filters rows where column equals value using null-safe
// comparison, so SQL NULL matches nil.
func (q *Query) WhereNotDistinctFrom(column string, value any) *Query {
	return q.distinctFrom(column, value, true)
}

func (q *Query) distinctFrom(column string, value any, negated bool) *Query {
	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		left, bind, err := d.compared(column, value)
		if err != nil {
			return Expr{}, err
		}
		operand, err := conn.operand(bind(value))
		if err != nil {
			return Expr{}, err
		}

		var sql string
		switch {
		case d == Postgres && negated:
			sql = left + " is not distinct from " + operand.SQL
		case d == Postgres:
			sql = left + " is distinct from " + operand.SQL
		case d == SQLite && negated:
			sql = left + " is " + operand.SQL
		case d == SQLite:
			sql = left + " is not " + operand.SQL
		case negated:
			sql = left + " <=> " + operand.SQL
		default:
			sql = "not (" + left + " <=> " + operand.SQL + ")"
		}

		return Expr{SQL: sql, Args: operand.Args}, nil
	})
}

// WhereContains matches a literal substring ignoring case. Unlike [Query.WhereLike],
// it treats % and _ as ordinary characters.
func (q *Query) WhereContains(column, text string) *Query {
	pattern := "%" + queryarg.Literal(text) + "%"

	return q.add("and", func(conn *DB) (Expr, error) {
		left, err := conn.dialect.column(column)
		if err != nil {
			return Expr{}, err
		}

		return Expr{SQL: "lower(" + left + ") like lower(?) escape ?", Args: []any{pattern, queryarg.Escape}}, nil
	})
}

// WhereContainsIf adds [Query.WhereContains] only when condition is true.
func (q *Query) WhereContainsIf(condition bool, column, text string) *Query {
	if !condition {
		return q
	}

	return q.WhereContains(column, text)
}

// WhereLike filters rows where column matches a SQL LIKE pattern, where %
// matches any sequence of characters and _ matches any single character. When
// caseSensitive is false, matching ignores case across every dialect. When
// caseSensitive is true, matching distinguishes case regardless of the
// column's collation:
//
//	db.Table("coupons").WhereLike("code", "SUMMER%", true)
func (q *Query) WhereLike(column, pattern string, caseSensitive bool) *Query {
	return q.like("and", column, pattern, caseSensitive, false)
}

// OrWhereLike adds an OR condition where column matches a SQL LIKE pattern,
// using the same case-sensitivity behavior as [Query.WhereLike].
func (q *Query) OrWhereLike(column, pattern string, caseSensitive bool) *Query {
	return q.like("or", column, pattern, caseSensitive, false)
}

// WhereNotLike filters rows where column does not match a SQL LIKE pattern,
// using the same case-sensitivity behavior as [Query.WhereLike].
func (q *Query) WhereNotLike(column, pattern string, caseSensitive bool) *Query {
	return q.like("and", column, pattern, caseSensitive, true)
}

// OrWhereNotLike adds an OR condition where column does not match a SQL LIKE
// pattern, using the same case-sensitivity behavior as [Query.WhereLike].
func (q *Query) OrWhereNotLike(column, pattern string, caseSensitive bool) *Query {
	return q.like("or", column, pattern, caseSensitive, true)
}

func (q *Query) like(boolean, column, pattern string, caseSensitive, negated bool) *Query {
	not := ""
	if negated {
		not = " not"
	}

	return q.add(boolean, func(conn *DB) (Expr, error) {
		d := conn.dialect
		left, err := d.column(column)
		if err != nil {
			return Expr{}, err
		}

		switch {
		case d == Postgres && caseSensitive:
			return Expr{SQL: left + "::text" + not + " like ?", Args: []any{pattern}}, nil
		case d == Postgres:
			return Expr{SQL: left + "::text" + not + " ilike ?", Args: []any{pattern}}, nil
		case d == SQLite && caseSensitive:
			return Expr{SQL: left + not + " glob ?", Args: []any{globPattern(pattern)}}, nil
		case caseSensitive:
			return Expr{SQL: left + not + " like ? collate utf8mb4_bin", Args: []any{pattern}}, nil
		case d == MySQL || d == MariaDB:
			return Expr{SQL: "lower(" + left + ")" + not + " like lower(?)", Args: []any{pattern}}, nil
		}

		return Expr{SQL: left + not + " like ?", Args: []any{pattern}}, nil
	})
}

// globPattern returns a like pattern as SQLite's glob pattern, whose glob
// never ignores case.
func globPattern(pattern string) string {
	var sb strings.Builder
	for _, r := range pattern {
		switch r {
		case '%':
			sb.WriteByte('*')
		case '_':
			sb.WriteByte('?')
		case '*', '?', '[':
			sb.WriteString("[" + string(r) + "]")
		default:
			sb.WriteRune(r)
		}
	}

	return sb.String()
}

// WherePast filters rows where column is earlier than the current time, read
// from the execution context's clock when the query runs.
func (q *Query) WherePast(column string) *Query {
	return q.where("and", column, "<", clock{})
}

// WhereNowOrPast filters rows where column is at or earlier than the current
// time.
func (q *Query) WhereNowOrPast(column string) *Query {
	return q.where("and", column, "<=", clock{})
}

// WhereFuture filters rows where column is later than the current time.
func (q *Query) WhereFuture(column string) *Query {
	return q.where("and", column, ">", clock{})
}

// WhereNowOrFuture filters rows where column is at or later than the current
// time.
func (q *Query) WhereNowOrFuture(column string) *Query {
	return q.where("and", column, ">=", clock{})
}

// WhereToday filters rows where the date portion of column equals today's UTC
// date.
func (q *Query) WhereToday(column string) *Query {
	return q.wherePart(datePart, column, "=", clock{today: true})
}

// WhereBeforeToday filters rows where the date portion of column is before
// today's UTC date.
func (q *Query) WhereBeforeToday(column string) *Query {
	return q.wherePart(datePart, column, "<", clock{today: true})
}

// WhereTodayOrBefore filters rows where the date portion of column is on or
// before today's UTC date.
func (q *Query) WhereTodayOrBefore(column string) *Query {
	return q.wherePart(datePart, column, "<=", clock{today: true})
}

// WhereAfterToday filters rows where the date portion of column is after
// today's UTC date.
func (q *Query) WhereAfterToday(column string) *Query {
	return q.wherePart(datePart, column, ">", clock{today: true})
}

// WhereTodayOrAfter filters rows where the date portion of column is on or
// after today's UTC date.
func (q *Query) WhereTodayOrAfter(column string) *Query {
	return q.wherePart(datePart, column, ">=", clock{today: true})
}

// WhereDate filters rows by comparing the date portion of column against value,
// such as WhereDate("created_at", "=", "2026-10-31"). A [time.Time] value is
// formatted using its own location.
func (q *Query) WhereDate(column, operator string, value any) *Query {
	if t, ok := value.(time.Time); ok {
		value = t.Format(time.DateOnly)
	}

	return q.wherePart(datePart, column, operator, value)
}

// WhereTime filters rows by comparing the time-of-day portion of column against
// value, such as WhereTime("created_at", ">=", "17:00:00"). A [time.Time] value
// is formatted using its own location.
func (q *Query) WhereTime(column, operator string, value any) *Query {
	if t, ok := value.(time.Time); ok {
		value = t.Format(time.TimeOnly)
	}

	return q.wherePart(timePart, column, operator, value)
}

// WhereYear filters rows by comparing the calendar year of column against year,
// such as WhereYear("created_at", "=", 2026).
func (q *Query) WhereYear(column, operator string, year int) *Query {
	return q.wherePart(yearPart, column, operator, year)
}

// WhereMonth filters rows by comparing the calendar month of column (1 through
// 12) against month.
func (q *Query) WhereMonth(column, operator string, month int) *Query {
	return q.wherePart(monthPart, column, operator, month)
}

// WhereDay filters rows by comparing the day of the month of column against
// day.
func (q *Query) WhereDay(column, operator string, day int) *Query {
	return q.wherePart(dayPart, column, operator, day)
}

type part int

const (
	datePart part = iota
	timePart
	yearPart
	monthPart
	dayPart
)

func (q *Query) wherePart(p part, column, operator string, value any) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}

	return q.add("and", func(conn *DB) (Expr, error) {
		d := conn.dialect
		sql, err := d.column(column)
		if err != nil {
			return Expr{}, err
		}
		operand, err := conn.operand(value)

		return Expr{SQL: d.part(p, sql) + " " + op + " " + operand.SQL, Args: operand.Args}, err
	})
}

// part returns the SQL that takes part of a date and time.
func (d Dialect) part(p part, sql string) string {
	switch d {
	case Postgres:
		return [...]string{
			"(" + sql + ")::date",
			"(" + sql + ")::time",
			"extract(year from " + sql + ")::integer",
			"extract(month from " + sql + ")::integer",
			"extract(day from " + sql + ")::integer",
		}[p]
	case SQLite:
		return [...]string{
			"strftime('%Y-%m-%d', " + sql + ")",
			"strftime('%H:%M:%S', " + sql + ")",
			"cast(strftime('%Y', " + sql + ") as integer)",
			"cast(strftime('%m', " + sql + ") as integer)",
			"cast(strftime('%d', " + sql + ") as integer)",
		}[p]
	}

	return [...]string{"date(", "time(", "year(", "month(", "day("}[p] + sql + ")"
}

// WhereRaw adds a raw SQL condition wrapped in parentheses and joined with AND.
func (q *Query) WhereRaw(sql string, args ...any) *Query {
	return q.add("and", fixed("("+sql+")", args...))
}

// OrWhereRaw adds a raw SQL condition wrapped in parentheses and joined with
// OR.
func (q *Query) OrWhereRaw(sql string, args ...any) *Query {
	return q.add("or", fixed("("+sql+")", args...))
}

// GroupBy adds one or more columns to the GROUP BY clause.
func (q *Query) GroupBy(columns ...string) *Query {
	c := q.clone()
	c.groups = append(c.groups, columns...)

	return c
}

// HavingRaw adds a raw SQL condition to the HAVING clause, wrapped in
// parentheses and joined with AND.
func (q *Query) HavingRaw(sql string, args ...any) *Query {
	c := q.clone()
	c.havings = append(c.havings, condition{boolean: "and", sql: fixed("("+sql+")", args...)})

	return c
}

// Having adds an AND condition to the HAVING clause. column may be a grouped
// column or an aggregate expression: count(*), count(column),
// count(distinct column), sum(column), avg(column), min(column), or
// max(column):
//
//	db.Table("orders").Select("user_id").GroupBy("user_id").Having("sum(total)", ">=", 1000)
//
// Pass the aggregate expression rather than a select alias because PostgreSQL
// does not allow select aliases in HAVING.
func (q *Query) Having(column, operator string, value any) *Query {
	return q.having("and", column, operator, value)
}

// OrHaving adds an OR condition to the HAVING clause, using the same syntax as
// [Query.Having].
func (q *Query) OrHaving(column, operator string, value any) *Query {
	return q.having("or", column, operator, value)
}

func (q *Query) having(boolean, column, operator string, value any) *Query {
	op, err := checkOperator(operator)
	if err != nil {
		return q.fail(err)
	}

	c := q.clone()
	c.havings = append(c.havings, condition{boolean: boolean, sql: func(conn *DB) (Expr, error) {
		left, err := conn.dialect.aggregated(column)
		if err != nil {
			return Expr{}, err
		}

		return comparison(conn, Expr{SQL: left}, op, value)
	}})

	return c
}

var aggregate = regexp.MustCompile(`(?i)^(count|sum|avg|min|max)\(\s*(distinct\s+)?(.+?)\s*\)$`)

// selected returns the SQL for a column in a SELECT list: a column name, JSON
// path, or aggregate expression such as "max(posts.id) as latest_id".
func (d Dialect) selected(name string) (string, error) {
	if strings.Contains(name, "(") {
		if expr, alias, ok := cutAlias(name); ok {
			sql, err := d.aggregated(expr)
			return sql + " as " + d.quotePart(alias), err
		}

		return d.aggregated(name)
	}

	return d.column(name)
}

// aggregated returns the SQL for a column, or for an aggregate of one, as
// [Query.Having] takes it.
func (d Dialect) aggregated(column string) (string, error) {
	m := aggregate.FindStringSubmatch(strings.TrimSpace(column))
	if m == nil {
		return d.column(column)
	}
	function, distinct, inner := strings.ToLower(m[1]), strings.ToLower(m[2]), m[3]
	if inner == "*" {
		if function != "count" || distinct != "" {
			return "", fmt.Errorf("db: %s isn't an aggregate: only count takes *", column)
		}
		return "count(*)", nil
	}
	sql, err := d.column(inner)
	if distinct != "" {
		sql = "distinct " + sql
	}

	return function + "(" + sql + ")", err
}

// OrderBy appends an ascending ORDER BY clause on column. Additional calls
// break ties left to right. JSON paths sort numerically on PostgreSQL and
// MySQL, and lexicographically as text on MariaDB.
func (q *Query) OrderBy(column string) *Query {
	return q.orderBy(column, false)
}

// OrderByDesc appends a descending ORDER BY clause on column.
func (q *Query) OrderByDesc(column string) *Query {
	return q.orderBy(column, true)
}

func (q *Query) orderBy(column string, desc bool) *Query {
	return q.order(order{column: column, desc: desc})
}

// sortedBy returns the order by item that sorts by column.
func sortedBy(column string, desc bool) fragment {
	return func(conn *DB) (Expr, error) {
		sql, err := conn.dialect.ordered(column)
		return Expr{SQL: sql + directionSQL(desc)}, err
	}
}

// directionSQL returns the SQL of a sort's direction.
func directionSQL(desc bool) string {
	if desc {
		return " desc"
	}

	return " asc"
}

// Direction specifies the sort direction for [Query.OrderByDirection]: [Asc]
// for ascending or [Desc] for descending.
type Direction int

const (
	// Asc sorts rows from smallest to largest.
	Asc Direction = iota
	// Desc sorts rows from largest to smallest.
	Desc
)

// String returns "asc" or "desc".
func (d Direction) String() string {
	if d == Desc {
		return "desc"
	}

	return "asc"
}

// ParseDirection parses "asc" or "desc" (case-insensitively) from user input
// such as a query string parameter. Any other value, including "", returns a
// [*DirectionError], which maps to HTTP 400, so supply a default for optional
// parameters:
//
//	direction, err := db.ParseDirection(cmp.Or(filters.Direction, "asc"))
//	if err != nil {
//		return web.Fail(err)
//	}
//	q = q.OrderByDirection("name", direction)
func ParseDirection(s string) (Direction, error) {
	switch strings.ToLower(s) {
	case "asc":
		return Asc, nil
	case "desc":
		return Desc, nil
	}

	return Asc, &DirectionError{Input: s}
}

// DirectionError is returned by [ParseDirection] when input is neither "asc"
// nor "desc". It maps to HTTP 400.
type DirectionError struct {
	// Input is the invalid direction string passed to [ParseDirection].
	Input string
}

// Error returns a message describing the invalid sort direction.
func (e *DirectionError) Error() string {
	return fmt.Sprintf("db: the sort direction must be asc or desc, but it was %q", e.Input)
}

// StatusCode returns 400.
func (e *DirectionError) StatusCode() int { return 400 }

// OrderByDirection appends an ORDER BY clause on column in the given
// [Direction].
func (q *Query) OrderByDirection(column string, direction Direction) *Query {
	return q.orderBy(column, direction == Desc)
}

// OrderByNullsFirst appends an ORDER BY clause on column in the given
// [Direction] that puts NULLs before every other value. PostgreSQL sorts
// NULLs after other values and MySQL, MariaDB, and SQLite before them, so
// [Query.OrderBy] on a nullable column orders rows differently on each
// database, where OrderByNullsFirst gives the same order on all of them:
//
//	tasks, err := db.Table("tasks").OrderByNullsFirst("due_at", db.Asc).Get[Task](ctx)
//
// Like [Query.OrderByRaw], it cannot be combined with [Query.CursorPaginate].
func (q *Query) OrderByNullsFirst(column string, direction Direction) *Query {
	return q.orderByNulls(column, direction, false)
}

// OrderByNullsLast appends an ORDER BY clause on column in the given
// [Direction] that puts NULLs after every other value, on every database,
// like [Query.OrderByNullsFirst].
func (q *Query) OrderByNullsLast(column string, direction Direction) *Query {
	return q.orderByNulls(column, direction, true)
}

// orderByNulls sorts by whether column is NULL before sorting by column,
// since MySQL and MariaDB have no NULLS FIRST or NULLS LAST.
func (q *Query) orderByNulls(column string, direction Direction, last bool) *Query {
	null, value := 0, 1
	if last {
		null, value = 1, 0
	}
	nulls := q.order(order{sql: func(conn *DB) (Expr, error) {
		sql, err := conn.dialect.column(column)
		return Expr{SQL: fmt.Sprintf("case when %s is null then %d else %d end", sql, null, value)}, err
	}})

	return nulls.OrderByDirection(column, direction)
}

// InOrderOf sorts rows according to the explicit order of values in column,
// placing rows whose value does not appear in values last:
//
//	db.Table("tickets").InOrderOf("status", "escalated", "open", "pending").OrderBy("id")
//
// A nil entry matches SQL NULL, and passing no values leaves the query
// unchanged. InOrderOf cannot be combined with [Query.CursorPaginate] or
// [Query.Union].
func (q *Query) InOrderOf(column string, values ...any) *Query {
	if len(values) == 0 {
		return q
	}

	return q.order(order{sql: func(conn *DB) (Expr, error) {
		d := conn.dialect
		left, bind, err := d.compared(column, values...)
		if err != nil {
			return Expr{}, err
		}
		var sb strings.Builder
		var args []any
		sb.WriteString("case")
		for i, value := range values {
			if value == nil {
				fmt.Fprintf(&sb, " when %s is null then %d", left, i)
				continue
			}
			operand, err := conn.operand(bind(value))
			if err != nil {
				return Expr{}, err
			}
			fmt.Fprintf(&sb, " when %s = %s then %d", left, operand.SQL, i)
			args = append(args, operand.Args...)
		}
		fmt.Fprintf(&sb, " else %d end", len(values))

		return Expr{SQL: sb.String(), Args: args}, nil
	}})
}

// InRandomOrder sorts rows in random order using the database's random
// function.
func (q *Query) InRandomOrder() *Query {
	return q.order(order{sql: func(conn *DB) (Expr, error) {
		if conn.dialect == MySQL || conn.dialect == MariaDB {
			return Expr{SQL: "rand()"}, nil
		}
		return Expr{SQL: "random()"}, nil
	}})
}

// Reorder removes all existing ORDER BY clauses so subsequent [Query.OrderBy]
// calls replace the sort order:
//
//	newest := db.Table("posts").Latest()
//	byTitle := newest.Reorder().OrderBy("title")
func (q *Query) Reorder() *Query {
	c := q.clone()
	c.orders = nil

	return c
}

// OrderBySub sorts rows in ascending order by the scalar result of subquery
// sub.
func (q *Query) OrderBySub(sub *Query) *Query {
	return q.orderBySub(sub, false)
}

// OrderBySubDesc sorts rows in descending order by the scalar result of
// subquery sub:
//
//	lastLogin := db.Table("logins").SelectRaw("max(created_at)").WhereColumn("logins.user_id", "=", "users.id")
//	users, err := db.Table("users").OrderBySubDesc(lastLogin).Get[User](ctx)
func (q *Query) OrderBySubDesc(sub *Query) *Query {
	return q.orderBySub(sub, true)
}

func (q *Query) orderBySub(sub *Query, desc bool) *Query {
	return q.order(order{desc: desc, sql: func(conn *DB) (Expr, error) {
		sql, args, err := sub.compileSelect(conn)
		return Expr{SQL: "(" + sql + ")" + directionSQL(desc), Args: args}, err
	}})
}

// OrderByRaw appends a raw SQL expression to the ORDER BY clause.
func (q *Query) OrderByRaw(sql string, args ...any) *Query {
	return q.order(order{sql: fixed(sql, args...)})
}

// Latest sorts rows newest first by created_at or by one specified column.
func (q *Query) Latest(column ...string) *Query {
	return q.OrderByDesc(queryarg.Timestamp("db.Latest", column))
}

// Oldest sorts rows oldest first by created_at or by one specified column.
func (q *Query) Oldest(column ...string) *Query {
	return q.OrderBy(queryarg.Timestamp("db.Oldest", column))
}

func (q *Query) order(o order) *Query {
	c := q.clone()
	c.orders = append(c.orders, o)

	return c
}

// Limit restricts the query to at most n rows. Values less than or equal to
// zero return no rows.
func (q *Query) Limit(n int) *Query {
	c := q.clone()
	c.limit = max(n, 0)
	c.hasLimit = true

	return c
}

// WithoutLimit removes the row limit and keeps the offset. To read all
// matching rows from the start, use q.WithoutLimit().Offset(0).
func (q *Query) WithoutLimit() *Query {
	c := q.clone()
	c.limit, c.hasLimit = 0, false

	return c
}

// Offset skips the first n matching rows. Offset(0) clears the offset.
func (q *Query) Offset(n int) *Query {
	c := q.clone()
	c.offset = n

	return c
}

// ForPage applies offset and limit for 1-based page number page with perPage
// rows per page. For example, ForPage(3, 15) is equivalent to
// Limit(15).Offset(30). Page numbers below 1 are treated as page 1.
func (q *Query) ForPage(page, perPage int) *Query {
	return q.Offset((max(page, 1) - 1) * max(perPage, 0)).Limit(perPage)
}

// LimitPer applies [Query.Limit] and [Query.Offset] independently to each
// partition of rows sharing the same value in column, ordered by the query's
// ORDER BY clauses. For example, this query loads the three newest comments
// for each post:
//
//	db.Table("comments").WhereIn("post_id", ids).Latest("id").Limit(3).LimitPer("post_id")
func (q *Query) LimitPer(column string) *Query {
	c := q.clone()
	c.limitPer = column

	return c
}

// LockForUpdate acquires an exclusive row lock (FOR UPDATE) on selected rows
// until the current transaction ends, blocking concurrent updates and locks.
// On SQLite, LockForUpdate is a no-op because SQLite serializes writers at the
// database level.
func (q *Query) LockForUpdate() *Query {
	c := q.clone()
	c.lock = "update"

	return c
}

// SharedLock acquires a shared row lock on selected rows until the current
// transaction ends, allowing concurrent reads while blocking writes. On SQLite,
// SharedLock is a no-op.
func (q *Query) SharedLock() *Query {
	c := q.clone()
	c.lock = "share"

	return c
}

// SkipLocked skips rows already locked by another transaction instead of
// waiting, letting multiple workers claim distinct rows concurrently:
//
//	export, err := db.Table("exports").WhereNull("started_at").OrderBy("id").SkipLocked().First[Export](ctx)
//
// SkipLocked modifies the query's lock mode and defaults to FOR UPDATE when no
// lock was set. On SQLite, SkipLocked is a no-op.
func (q *Query) SkipLocked() *Query {
	return q.waiting("skip locked")
}

// NoWait fails immediately with a [LockTimeout] failure if another transaction
// holds a lock on a selected row instead of waiting. NoWait modifies the
// query's lock mode and defaults to FOR UPDATE when no lock was set. On SQLite,
// NoWait is a no-op.
func (q *Query) NoWait() *Query {
	return q.waiting("nowait")
}

func (q *Query) waiting(wait string) *Query {
	c := q.clone()
	c.wait = wait
	if c.lock == "" {
		c.lock = "update"
	}

	return c
}

// Union combines the results of q and other while removing duplicate rows. Both
// queries must select the same number of columns. Order, limit, and offset
// clauses on q apply to the combined result set:
//
//	unnamed := db.Table("users").WhereNull("first_name")
//	users, err := db.Table("users").WhereNull("last_name").Union(unnamed).OrderBy("id").Get[User](ctx)
func (q *Query) Union(other *Query) *Query {
	return q.union(other, false)
}

// UnionAll combines the results of q and other while keeping duplicate rows,
// otherwise behaving like [Query.Union].
func (q *Query) UnionAll(other *Query) *Query {
	return q.union(other, true)
}

func (q *Query) union(other *Query, all bool) *Query {
	c := q.clone()
	c.unions = append(c.unions, union{query: other, all: all})

	return c
}

// When applies fn to q only when condition is true, keeping conditional query
// building inline:
//
//	q = q.When(search != "", func(q *db.Query) *db.Query {
//		return q.Where("title", "like", "%"+search+"%")
//	})
func (q *Query) When(condition bool, fn func(q *Query) *Query) *Query {
	if !condition {
		return q
	}

	return fn(q)
}
