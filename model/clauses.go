package model

import (
	"context"
	"fmt"
	"iter"

	"go.laravel.com/db"
)

// RightJoin adds a RIGHT JOIN to table, as described by [db.Query.RightJoin].
func (b *Builder[T]) RightJoin(table, first, operator, second string) *Builder[T] {
	return b.withNonInline(b.query.RightJoin(table, b.schema.column(first), operator, b.schema.column(second)))
}

// CrossJoin adds a CROSS JOIN with table.
func (b *Builder[T]) CrossJoin(table string) *Builder[T] {
	return b.withNonInline(b.query.CrossJoin(table))
}

// JoinOn adds an INNER JOIN to table using the join conditions built by on, as
// described by [db.Query.JoinOn]. Column names inside on are not checked
// against T.
func (b *Builder[T]) JoinOn(table string, on func(q *db.Query) *db.Query) *Builder[T] {
	return b.withNonInline(b.query.JoinOn(table, on))
}

// LeftJoinOn adds a LEFT JOIN to table using the join conditions built by on.
func (b *Builder[T]) LeftJoinOn(table string, on func(q *db.Query) *db.Query) *Builder[T] {
	return b.withNonInline(b.query.LeftJoinOn(table, on))
}

// RightJoinOn adds a RIGHT JOIN to table using the join conditions built by on.
func (b *Builder[T]) RightJoinOn(table string, on func(q *db.Query) *db.Query) *Builder[T] {
	return b.withNonInline(b.query.RightJoinOn(table, on))
}

// WhereExists keeps models for which sub returns at least one row, as
// described by [db.Query.WhereExists].
func (b *Builder[T]) WhereExists(sub *db.Query) *Builder[T] {
	return b.with(b.query.WhereExists(sub))
}

// WhereNotExists keeps models for which sub returns no rows.
func (b *Builder[T]) WhereNotExists(sub *db.Query) *Builder[T] {
	return b.with(b.query.WhereNotExists(sub))
}

// WhereSub compares the scalar value returned by sub against value using
// operator, as described by [db.Query.WhereSub].
func (b *Builder[T]) WhereSub(sub *db.Query, operator string, value any) *Builder[T] {
	return b.with(b.query.WhereSub(sub, operator, value))
}

// WherePast keeps models whose column timestamp is before the application's
// current time.
func (b *Builder[T]) WherePast(column string) *Builder[T] {
	return b.with(b.query.WherePast(b.schema.column(column)))
}

// WhereFuture keeps models whose column timestamp is after the application's
// current time.
func (b *Builder[T]) WhereFuture(column string) *Builder[T] {
	return b.with(b.query.WhereFuture(b.schema.column(column)))
}

// WhereNowOrPast keeps models whose column timestamp is at or before the
// application's current time.
func (b *Builder[T]) WhereNowOrPast(column string) *Builder[T] {
	return b.with(b.query.WhereNowOrPast(b.schema.column(column)))
}

// WhereNowOrFuture keeps models whose column timestamp is at or after the
// application's current time.
func (b *Builder[T]) WhereNowOrFuture(column string) *Builder[T] {
	return b.with(b.query.WhereNowOrFuture(b.schema.column(column)))
}

// WhereToday keeps models whose column falls on today's UTC date.
func (b *Builder[T]) WhereToday(column string) *Builder[T] {
	return b.with(b.query.WhereToday(b.schema.column(column)))
}

// WhereBeforeToday keeps models whose column falls before today's UTC date.
func (b *Builder[T]) WhereBeforeToday(column string) *Builder[T] {
	return b.with(b.query.WhereBeforeToday(b.schema.column(column)))
}

// WhereAfterToday keeps models whose column falls after today's UTC date.
func (b *Builder[T]) WhereAfterToday(column string) *Builder[T] {
	return b.with(b.query.WhereAfterToday(b.schema.column(column)))
}

// WhereTodayOrBefore keeps models whose column falls on or before today's UTC
// date.
func (b *Builder[T]) WhereTodayOrBefore(column string) *Builder[T] {
	return b.with(b.query.WhereTodayOrBefore(b.schema.column(column)))
}

// WhereTodayOrAfter keeps models whose column falls on or after today's UTC
// date.
func (b *Builder[T]) WhereTodayOrAfter(column string) *Builder[T] {
	return b.with(b.query.WhereTodayOrAfter(b.schema.column(column)))
}

// WhereJSONContainsKey keeps models whose JSON column contains the given key
// path, such as "options->language".
func (b *Builder[T]) WhereJSONContainsKey(column string) *Builder[T] {
	return b.with(b.query.WhereJSONContainsKey(b.schema.column(column)))
}

// WhereJSONDoesntContainKey keeps models whose JSON column does not contain
// the given key path.
func (b *Builder[T]) WhereJSONDoesntContainKey(column string) *Builder[T] {
	return b.with(b.query.WhereJSONDoesntContainKey(b.schema.column(column)))
}

// WhereDistinctFrom keeps models whose column differs from value using
// null-safe comparison (IS DISTINCT FROM), as described by
// [db.Query.WhereDistinctFrom].
func (b *Builder[T]) WhereDistinctFrom(column string, value any) *Builder[T] {
	return b.with(b.query.WhereDistinctFrom(b.schema.column(column), value))
}

// WhereNotDistinctFrom keeps models whose column equals value using null-safe
// comparison (IS NOT DISTINCT FROM).
func (b *Builder[T]) WhereNotDistinctFrom(column string, value any) *Builder[T] {
	return b.with(b.query.WhereNotDistinctFrom(b.schema.column(column), value))
}

// WhereContains matches a literal substring ignoring case, as [db.Query.WhereContains] does.
func (b *Builder[T]) WhereContains(column, text string) *Builder[T] {
	return b.with(b.query.WhereContains(b.schema.column(column), text))
}

// WhereContainsIf adds [Builder.WhereContains] only when condition is true.
func (b *Builder[T]) WhereContainsIf(condition bool, column, text string) *Builder[T] {
	if !condition {
		return b
	}

	return b.WhereContains(column, text)
}

// WhereLike keeps models whose column matches the SQL LIKE pattern, as
// described by [db.Query.WhereLike].
func (b *Builder[T]) WhereLike(column, pattern string, caseSensitive bool) *Builder[T] {
	return b.with(b.query.WhereLike(b.schema.column(column), pattern, caseSensitive))
}

// OrWhereLike keeps models whose column matches the SQL LIKE pattern, joined
// with OR.
func (b *Builder[T]) OrWhereLike(column, pattern string, caseSensitive bool) *Builder[T] {
	return b.with(b.query.OrWhereLike(b.schema.column(column), pattern, caseSensitive))
}

// WhereNotLike keeps models whose column does not match the SQL LIKE pattern.
func (b *Builder[T]) WhereNotLike(column, pattern string, caseSensitive bool) *Builder[T] {
	return b.with(b.query.WhereNotLike(b.schema.column(column), pattern, caseSensitive))
}

// OrWhereNotLike keeps models whose column does not match the SQL LIKE pattern,
// joined with OR.
func (b *Builder[T]) OrWhereNotLike(column, pattern string, caseSensitive bool) *Builder[T] {
	return b.with(b.query.OrWhereNotLike(b.schema.column(column), pattern, caseSensitive))
}

// Having adds a HAVING condition on grouped rows, as described by
// [db.Query.Having].
func (b *Builder[T]) Having(column, operator string, value any) *Builder[T] {
	return b.withNonInline(b.query.Having(column, operator, value))
}

// OrHaving adds a HAVING condition on grouped rows joined with OR.
func (b *Builder[T]) OrHaving(column, operator string, value any) *Builder[T] {
	return b.withNonInline(b.query.OrHaving(column, operator, value))
}

// InOrderOf sorts models by column matching the order of values, placing rows
// whose column value is not listed last.
func (b *Builder[T]) InOrderOf(column string, values ...any) *Builder[T] {
	return b.with(b.query.InOrderOf(b.orderColumn(column), values...))
}

// InRandomOrder sorts matching models in random order.
func (b *Builder[T]) InRandomOrder() *Builder[T] {
	return b.with(b.query.InRandomOrder())
}

// OrderByDirection sorts models by column in the given [db.Direction], such as
// one parsed with [db.ParseDirection].
func (b *Builder[T]) OrderByDirection(column string, direction db.Direction) *Builder[T] {
	return b.with(b.query.OrderByDirection(b.orderColumn(column), direction))
}

// OrderByNullsFirst sorts models by column in the given [db.Direction] with
// NULLs first on every database, like [db.Query.OrderByNullsFirst].
func (b *Builder[T]) OrderByNullsFirst(column string, direction db.Direction) *Builder[T] {
	return b.with(b.query.OrderByNullsFirst(b.orderColumn(column), direction))
}

// OrderByNullsLast sorts models by column in the given [db.Direction] with
// NULLs last on every database, like [db.Query.OrderByNullsLast].
func (b *Builder[T]) OrderByNullsLast(column string, direction db.Direction) *Builder[T] {
	return b.with(b.query.OrderByNullsLast(b.orderColumn(column), direction))
}

// Reorder clears any previously added ORDER BY clauses so subsequent ordering
// calls start fresh.
func (b *Builder[T]) Reorder() *Builder[T] {
	return b.with(b.query.Reorder())
}

// ForPage sets OFFSET and LIMIT for a 1-based page number of size perPage.
func (b *Builder[T]) ForPage(page, perPage int) *Builder[T] {
	return b.with(b.query.ForPage(page, perPage))
}

// ChunkByIDDesc iterates over matching models in batches of size ordered by
// descending primary key, loading any relationships requested via
// [Builder.With] for each batch.
func (b *Builder[T]) ChunkByIDDesc(ctx context.Context, size int) iter.Seq2[[]T, error] {
	ctx = b.context(ctx)

	return b.loaded(ctx, b.query.ChunkByIDDescFunc(ctx, size, b.schema.key.Column, b.get))
}

// LazyByIDDesc iterates over matching models one by one, fetching batches of
// size ordered by descending primary key like [Builder.ChunkByIDDesc].
func (b *Builder[T]) LazyByIDDesc(ctx context.Context, size int) iter.Seq2[T, error] {
	return oneByOne(b.ChunkByIDDesc(ctx, size))
}

// Cursor executes a single streaming query and yields matching models one by
// one without eager loading relationships. Cursor returns an error for
// join-row wrapper types; use [Builder.LazyByID] for those.
func (b *Builder[T]) Cursor(ctx context.Context) iter.Seq2[T, error] {
	if b.schema.join != nil {
		return func(yield func(T, error) bool) {
			var zero T
			yield(zero, fmt.Errorf("model: Cursor can't read the join-row columns of %T; use LazyByID", zero))
		}
	}

	return b.query.Cursor[T](b.context(ctx))
}
