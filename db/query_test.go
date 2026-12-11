package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

func titles(t *testing.T, q *db.Query) []string {
	t.Helper()

	got, err := q.Pluck[string](t.Context(), "title")
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestScopedKeepsAnOrAmongTheConditionsItAdds(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn)
		draftOrPopular := func(q *db.Query) *db.Query {
			return q.Where("title", "=", "Draft").OrWhere("votes", "=", 99)
		}

		if got := titles(t, posts.Scope(draftOrPopular).WhereNotNull("published_at")); !slices.Equal(got, []string{"Popular"}) {
			t.Errorf("a condition after the scope kept %v, want Popular", got)
		}
		if got := titles(t, posts.Where("votes", "<", 100).Scope(draftOrPopular)); !slices.Equal(got, []string{"Popular"}) {
			t.Errorf("a condition before the scope kept %v, want Popular", got)
		}
	})
}

func TestNestedScopesPreserveConditionsAndOuterVisibility(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn)
		onlyPublished := func(q *db.Query) *db.Query {
			return q.WhereNotNull("published_at")
		}
		hasVotes := func(q *db.Query) *db.Query {
			return q.Where("votes", ">", 0)
		}

		draftOrHello := posts.Where("title", "=", "Draft").OrWhere("title", "=", "Hello")

		for _, c := range []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{
				"inner scope followed by condition",
				draftOrHello.Scope(func(q *db.Query) *db.Query {
					return q.Scope(onlyPublished).Where("votes", ">", 0)
				}),
				[]string{"Hello"},
			},
			{
				"composed inner scopes",
				draftOrHello.Scope(func(q *db.Query) *db.Query {
					return q.Scope(onlyPublished).Scope(hasVotes)
				}),
				[]string{"Hello"},
			},
			{
				"inner scope followed by or after three top-level conditions",
				posts.Where("title", "=", "Hello").OrWhere("votes", "=", 12).OrWhere("votes", "=", 0).
					Scope(func(q *db.Query) *db.Query {
						return q.Scope(onlyPublished).OrWhere("title", "=", "Draft")
					}),
				[]string{"Hello"},
			},
			{
				"condition before inner scope",
				draftOrHello.Scope(func(q *db.Query) *db.Query {
					return q.Where("votes", "<", 100).Scope(hasVotes)
				}),
				[]string{"Hello"},
			},
			{
				"or inside outer scope before inner scope",
				posts.Where("votes", "<", 100).Scope(func(q *db.Query) *db.Query {
					return q.Where("title", "=", "Hello").OrWhere("title", "=", "Draft").Scope(hasVotes)
				}),
				[]string{"Hello"},
			},
			{
				"scope adding only order and limit preserves prior wheres",
				posts.WhereNotNull("published_at").Scope(func(q *db.Query) *db.Query {
					return q.OrderByDesc("votes").Limit(1)
				}),
				[]string{"Popular"},
			},
			{
				"subquery derived from q inside scope keeps outer wheres",
				posts.WhereNotNull("published_at").Scope(func(q *db.Query) *db.Query {
					return q.WhereIn("votes", q.SelectRaw("max(votes)"))
				}),
				[]string{"Popular"},
			},
			{
				"union derived from q inside scope keeps outer wheres and groups prior OR",
				posts.Select("title").Where("title", "=", "Draft").OrWhere("title", "=", "Popular").
					Scope(func(q *db.Query) *db.Query {
						return q.Where("votes", "=", 99).Union(q.Where("votes", "<", 100))
					}).OrderBy("title"),
				[]string{"Popular"},
			},
			{
				"scope returning a fresh query preserves outer wheres",
				posts.WhereNotNull("published_at").Scope(func(*db.Query) *db.Query {
					return db.Table("dbtest_posts").On(conn).Where("votes", ">", 50)
				}),
				[]string{"Popular"},
			},
		} {
			if got := titles(t, c.query); !slices.Equal(got, c.want) {
				t.Errorf("%s: kept %v, want %v", c.name, got, c.want)
			}
		}

		failed := posts.Where("votes", "~~", 1).Scope(func(*db.Query) *db.Query {
			return db.Table("dbtest_posts").On(conn).Where("votes", ">", 50)
		})
		if _, err := failed.Count(t.Context()); err == nil {
			t.Error("scope returning a fresh query dropped an earlier error")
		}
	})
}

func TestUnionsCombineRowsUnderTheFirstQuerysOrderAndLimit(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).Select("title", "votes")
		few := posts.Where("votes", "<", 20)
		many := posts.Where("votes", ">", 400)

		type postVotes struct {
			Title string
			Votes int64
		}
		got, err := few.Union(many).OrderByDesc("votes").Get[postVotes](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Title != "Draft" || got[1].Title != "Hello" {
			t.Errorf("Union read %+v, want Draft then Hello", got)
		}

		if got, err = few.Union(many).OrderBy("votes").Limit(1).Get[postVotes](ctx); err != nil || len(got) != 1 || got[0].Title != "Hello" {
			t.Errorf("Limit on a union read %+v (%v), want Hello alone", got, err)
		}
		// The union's rows have no table, so MySQL refuses a table in its order.
		if got, err = few.Union(many).OrderByDesc("dbtest_posts.votes").Get[postVotes](ctx); err != nil || len(got) != 2 || got[0].Title != "Draft" {
			t.Errorf("a union ordered by a qualified column read %+v (%v), want Draft first", got, err)
		}

		all := db.Table("dbtest_posts").On(conn).Select("title")
		if count, err := all.Union(all).Count(ctx); err != nil || count != 3 {
			t.Errorf("Union with itself counts %d (%v), want 3 distinct rows", count, err)
		}
		if count, err := all.UnionAll(all).Count(ctx); err != nil || count != 6 {
			t.Errorf("UnionAll with itself counts %d (%v), want 6", count, err)
		}
		if exists, err := few.Union(many).Exists(ctx); err != nil || !exists {
			t.Errorf("Exists on a union = %t (%v), want true", exists, err)
		}

		if _, _, err := few.Union(many).LockForUpdate().ToSQL(ctx); err == nil {
			t.Error("a locked union compiled, want an error")
		}
	})
}

func TestDateClausesCompareParts(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn).OrderBy("id")
		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"date as text", posts.WhereDate("published_at", "=", "2026-11-10"), []string{"Hello", "Popular"}},
			{"date from a time", posts.WhereDate("published_at", "=", time.Date(2026, 11, 10, 23, 59, 0, 0, time.UTC)), []string{"Hello", "Popular"}},
			{"date before", posts.WhereDate("published_at", "<", "2026-11-10"), []string{}},
			{"time", posts.WhereTime("published_at", ">=", "12:00:00"), []string{"Hello", "Popular"}},
			{"time after", posts.WhereTime("published_at", ">", "12:00:00"), []string{}},
			{"year", posts.WhereYear("published_at", "=", 2026), []string{"Hello", "Popular"}},
			{"month", posts.WhereMonth("published_at", "=", 11), []string{"Hello", "Popular"}},
			{"another month", posts.WhereMonth("published_at", "=", 10), []string{}},
			{"day", posts.WhereDay("published_at", ">", 9), []string{"Hello", "Popular"}},
		}
		for _, c := range cases {
			if diff := cmp.Diff(c.want, titles(t, c.query)); diff != "" {
				t.Errorf("%s: titles differ (-want +got):\n%s", c.name, diff)
			}
		}
	})
}

func TestCountDistinctAndInsertUsing(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		other := insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})
		insert(t, conn, "dbtest_posts", db.Values{"user_id": other, "title": "Second", "votes": 12})

		posts := db.Table("dbtest_posts").On(conn)
		if count, err := posts.CountDistinct(ctx, "user_id"); err != nil || count != 2 {
			t.Errorf("CountDistinct(user_id) = %d (%v), want 2", count, err)
		}
		if count, err := posts.CountDistinct(ctx, "votes"); err != nil || count != 3 {
			t.Errorf("CountDistinct(votes) = %d (%v), want 3", count, err)
		}
		if count, err := posts.Distinct().Select("votes").CountDistinct(ctx, "votes"); err != nil || count != 3 {
			t.Errorf("CountDistinct on a distinct query = %d (%v), want 3", count, err)
		}

		popular := posts.Select("user_id", "title", "votes").Where("votes", ">", 90)
		n, err := posts.InsertUsing(ctx, []string{"user_id", "title", "votes"}, popular)
		if err != nil || n != 2 {
			t.Fatalf("InsertUsing inserted %d (%v), want 2", n, err)
		}
		if diff := cmp.Diff([]string{"Draft", "Draft", "Popular", "Popular"}, titles(t, posts.Where("votes", ">", 90).OrderBy("title"))); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}

		every := posts.SelectRaw("id + 100, user_id, title, body, votes, published_at").Where("title", "=", "Hello")
		if n, err := posts.InsertUsing(ctx, nil, every); err != nil || n != 1 {
			t.Fatalf("InsertUsing without columns inserted %d (%v), want 1", n, err)
		}
		if count, err := posts.Where("title", "=", "Hello").Count(ctx); err != nil || count != 2 {
			t.Errorf("there are %d posts titled Hello (%v), want 2", count, err)
		}
	})
}

func TestInsertsAndTruncatesOnAnAliasedTable(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		users := db.Table("dbtest_users as u").On(conn)

		if err := users.Insert(ctx, db.Values{"name": "Abigail", "email": "abigail@laravel.com"}); err != nil {
			t.Fatal(err)
		}
		if _, err := users.InsertGetID(ctx, db.Values{"name": "Jess", "email": "jess@laravel.com"}); err != nil {
			t.Fatal(err)
		}
		if n, err := users.InsertOrIgnore(ctx, db.Values{"name": "Again", "email": "jess@laravel.com"}); err != nil || n != 0 {
			t.Errorf("InsertOrIgnore inserted %d (%v), want 0", n, err)
		}
		_, err := users.Upsert(ctx, []db.Values{{"name": "Taylor Otwell", "email": "taylor@laravel.com"}}, []string{"email"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nuno := db.Table("dbtest_users").On(conn).SelectRaw("'Nuno', 'nuno@laravel.com'").Limit(1)
		if _, err := users.InsertUsing(ctx, []string{"name", "email"}, nuno); err != nil {
			t.Fatal(err)
		}
		names, err := users.OrderBy("u.name").Pluck[string](ctx, "u.name")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Jess", "Nuno", "Taylor Otwell"}, names); diff != "" {
			t.Errorf("names differ (-want +got):\n%s", diff)
		}

		posts := db.Table("dbtest_posts as p").On(conn)
		if err := posts.Truncate(ctx); err != nil {
			t.Fatal(err)
		}
		insert(t, conn, "dbtest_posts", db.Values{"user_id": 1, "title": "First again"})
		id, err := posts.Value[int64](ctx, "p.id")
		if err != nil || id != 1 {
			t.Errorf("after the truncate, the first post's id is %d (%v), want 1", id, err)
		}
	})
}

type Setting struct {
	ID      int64
	Name    string
	Options string
}

func TestJSONPathsReadCompareAndWriteDocuments(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_settings", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.JSON("options").Nullable()
		})
		settings := db.Table("dbtest_settings").On(conn)
		err := settings.Insert(ctx,
			db.Values{"name": "taylor", "options": `{"language": "en", "languages": ["en", "de"], "size": 3, "notifications": {"mentions": true}, "theme": "dark"}`},
			db.Values{"name": "abigail", "options": `{"language": "fr", "languages": ["fr"], "size": 12, "notifications": {"mentions": false}}`},
		)
		if err != nil {
			t.Fatal(err)
		}

		names := func(q *db.Query) []string {
			t.Helper()
			got, err := q.OrderBy("id").Pluck[string](ctx, "name")
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"a key", settings.Where("options->language", "=", "en"), []string{"taylor"}},
			{"an element", settings.Where("options->languages[0]", "=", "fr"), []string{"abigail"}},
			{"a nested boolean", settings.Where("options->notifications->mentions", "=", true), []string{"taylor"}},
			{"a number", settings.Where("options->size", ">", 5), []string{"abigail"}},
			{"a number equal", settings.Where("options->size", "=", 3), []string{"taylor"}},
			{"a missing key", settings.WhereNull("options->theme"), []string{"abigail"}},
			{"a list", settings.WhereIn("options->language", []string{"fr", "de"}), []string{"abigail"}},
			{"a range", settings.WhereBetween("options->size", 10, 20), []string{"abigail"}},
			{"contains", settings.WhereJSONContains("options->languages", "de"), []string{"taylor"}},
			{"contains each", settings.WhereJSONContains("options->languages", []string{"de", "en"}), []string{"taylor"}},
			{"contains some", settings.WhereJSONContains("options->languages", []string{"de", "fr"}), []string{}},
			{"an array contains no values", settings.WhereJSONContains("options->languages", []string{}), []string{"taylor", "abigail"}},
			{"a missing path contains no values", settings.WhereJSONContains("options->missing", []string{}), []string{}},
			{"doesn't contain", settings.WhereJSONDoesntContain("options->languages", "de"), []string{"abigail"}},
			{"a missing path doesn't contain", settings.WhereJSONDoesntContain("options->missing", "de"), []string{"taylor", "abigail"}},
			{"length", settings.WhereJSONLength("options->languages", ">", 1), []string{"taylor"}},
			{"has a key", settings.WhereJSONContainsKey("options->theme"), []string{"taylor"}},
			{"has a nested key", settings.WhereJSONContainsKey("options->notifications->mentions"), []string{"taylor", "abigail"}},
			{"has an element", settings.WhereJSONContainsKey("options->languages[1]"), []string{"taylor"}},
			{"a key of a missing object", settings.WhereJSONContainsKey("options->missing->theme"), []string{}},
			{"a key of a string", settings.WhereJSONContainsKey("options->language->theme"), []string{}},
			{"doesn't have a key", settings.WhereJSONDoesntContainKey("options->theme"), []string{"abigail"}},
			{"doesn't have an element", settings.WhereJSONDoesntContainKey("options->languages[1]"), []string{"abigail"}},
			{"ordered by a key", settings.OrderByDesc("options->language"), []string{"abigail", "taylor"}},
			// MySQL's JSON functions return text in a binary collation.
			{"like on a key ignores case", settings.WhereLike("options->theme", "DARK", false), []string{"taylor"}},
			{"not like on a key ignores case", settings.WhereNotLike("options->language", "EN", false), []string{"abigail"}},
		}
		for _, c := range cases {
			if diff := cmp.Diff(c.want, names(c.query)); diff != "" {
				t.Errorf("%s: names differ (-want +got):\n%s", c.name, diff)
			}
		}

		// SQLite has no containment, so it can't tell that one object holds
		// another's keys.
		mentioned, err := settings.WhereJSONContains("options->notifications", map[string]any{"mentions": true}).Count(ctx)
		if conn.Dialect() == db.SQLite {
			if err == nil || !strings.Contains(err.Error(), "SQLite") {
				t.Errorf("an object's containment on SQLite counted %d (%v), want an error that names SQLite", mentioned, err)
			}
		} else if err != nil || mentioned != 1 {
			t.Errorf("an object's containment counted %d (%v), want 1", mentioned, err)
		}

		// MariaDB keeps JSON as text, so it sorts 12 before 3.
		if conn.Dialect() != db.MariaDB {
			if diff := cmp.Diff([]string{"abigail", "taylor"}, names(settings.OrderByDesc("options->size"))); diff != "" {
				t.Errorf("ordered by a number: names differ (-want +got):\n%s", diff)
			}
		}

		languages, err := settings.OrderBy("id").Pluck[string](ctx, "options->language")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"en", "fr"}, languages); diff != "" {
			t.Errorf("languages differ (-want +got):\n%s", diff)
		}
		type langRow struct{ Language string }
		if selected, err := settings.Select("options->language as language").OrderBy("id").Get[langRow](ctx); err != nil || len(selected) != 2 || selected[1].Language != "fr" {
			t.Errorf("selected %+v (%v), want an alias holding fr", selected, err)
		}

		n, err := settings.Where("name", "=", "taylor").Update(ctx, db.Values{"options->language": "es", "options->size": 4, "options->notifications->mentions": false, "name": "otwell"})
		if err != nil || n != 1 {
			t.Fatalf("Update matched %d (%v), want 1", n, err)
		}
		if diff := cmp.Diff([]string{"otwell"}, names(settings.Where("options->language", "=", "es").Where("options->size", "=", 4).Where("options->notifications->mentions", "=", false).WhereJSONContains("options->languages", "de"))); diff != "" {
			t.Errorf("after Update, names differ (-want +got):\n%s", diff)
		}

		err = settings.Insert(ctx,
			db.Values{"name": "null", "options": nil},
			db.Values{"name": "empty", "options": "{}"},
		)
		if err != nil {
			t.Fatal(err)
		}
		unset := settings.WhereIn("name", []string{"null", "empty"})
		n, err = unset.Update(ctx, db.Values{"options->theme": "dark", "options->size": 5})
		if err != nil || n != 2 {
			t.Fatalf("Update on null and empty matched %d (%v), want 2", n, err)
		}
		if diff := cmp.Diff([]string{"null", "empty"}, names(unset.Where("options->theme", "=", "dark").Where("options->size", "=", 5))); diff != "" {
			t.Errorf("after Update on null and empty, names differ (-want +got):\n%s", diff)
		}

		if _, err := settings.Where("options->bad key", "=", 1).Count(ctx); err == nil || !strings.Contains(err.Error(), "bad key") {
			t.Errorf("a key with a space counted with %v, want an error that names it", err)
		}
	})
}

func TestJSONNullReadsAsNullOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if conn.Dialect() == db.MySQL {
			var supported int
			err := conn.QueryRowContext(ctx, "select count(*) from information_schema.collations where collation_name = 'utf8mb4_0900_bin'").Scan(&supported)
			if err != nil {
				t.Fatal(err)
			}
			if supported > 0 {
				conn.Pool().SetMaxOpenConns(1)
				if _, err := conn.Exec(ctx, "set names utf8mb4 collate utf8mb4_0900_bin"); err != nil {
					t.Fatal(err)
				}
			}
		}
		create(t, conn, "dbtest_json_nulls", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.JSON("options")
		})
		settings := db.Table("dbtest_json_nulls").On(conn)
		err := settings.Insert(ctx,
			db.Values{"name": "null", "options": `{"theme": null, "size": null, "enabled": null}`},
			db.Values{"name": "text", "options": `{"theme": "null", "size": 2, "enabled": false}`},
			db.Values{"name": "missing", "options": `{}`},
		)
		if err != nil {
			t.Fatal(err)
		}

		names := func(q *db.Query) []string {
			t.Helper()
			got, err := q.OrderBy("id").Pluck[string](ctx, "name")
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		if diff := cmp.Diff([]string{"null", "missing"}, names(settings.WhereNull("options->theme"))); diff != "" {
			t.Errorf("WhereNull differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereNotNull("options->theme"))); diff != "" {
			t.Errorf("WhereNotNull differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"null", "missing"}, names(settings.Where("options->theme", "=", nil))); diff != "" {
			t.Errorf("Where = nil differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereNe("options->size", 3))); diff != "" {
			t.Errorf("WhereNe number differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereLt("options->size", 3))); diff != "" {
			t.Errorf("WhereLt number differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereNotIn("options->size", []int{3}))); diff != "" {
			t.Errorf("WhereNotIn number differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereNe("options->enabled", true))); diff != "" {
			t.Errorf("WhereNe bool differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"text"}, names(settings.WhereLt("options->enabled", true))); diff != "" {
			t.Errorf("WhereLt bool differs (-want +got):\n%s", diff)
		}

		themes, err := settings.OrderBy("id").Pluck[*string](ctx, "options->theme")
		if err != nil {
			t.Fatal(err)
		}
		if len(themes) != 3 || themes[0] != nil || themes[1] == nil || *themes[1] != "null" || themes[2] != nil {
			t.Errorf("themes are %v, want nil, null, and nil", themes)
		}
	})
}

func TestGroupingAndOrderingByTheSameJSONPath(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_json_groups", func(table *db.Blueprint) {
			table.ID()
			table.JSON("options")
		})
		settings := db.Table("dbtest_json_groups").On(conn)
		err := settings.Insert(ctx,
			db.Values{"options": `{"language": "fr", "size": 12}`},
			db.Values{"options": `{"language": "en", "size": 3}`},
			db.Values{"options": `{"language": "fr", "size": 12}`},
		)
		if err != nil {
			t.Fatal(err)
		}

		type langGroup struct {
			Language string
			Total    int64
		}
		languages, err := settings.Select("options->language as language").SelectRaw("count(*) as total").
			GroupBy("options->language").OrderBy("options->language").Get[langGroup](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]langGroup{{"en", 1}, {"fr", 2}}, languages); diff != "" {
			t.Errorf("groups differ (-want +got):\n%s", diff)
		}

		// Without a group, a number still sorts as a number, except on
		// MariaDB, which sorts the JSON's text.
		sizes, err := settings.Select("id").OrderByDesc("options->size").OrderBy("id").Pluck[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		if want := []int64{1, 3, 2}; conn.Dialect() != db.MariaDB && !slices.Equal(sizes, want) {
			t.Errorf("ids by size are %v, want %v", sizes, want)
		}
	})
}

func TestFullTextSearchesFindAndRankWords(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		search := db.FullText{Columns: []string{"title", "body"}, Terms: "database"}
		if conn.Dialect() == db.SQLite {
			if _, err := db.Table("articles").On(conn).WhereFullText(search).Count(ctx); err == nil || !strings.Contains(err.Error(), "not SQLite") {
				t.Errorf("a search on SQLite ran with %v, want an error", err)
			}
			err := conn.Schema().Create(ctx, "dbtest_articles", func(table *db.Blueprint) { table.FullText("title") })
			if err == nil || !strings.Contains(err.Error(), "not SQLite") {
				t.Errorf("a full-text index on SQLite was created with %v, want an error", err)
			}
			return
		}

		create(t, conn, "dbtest_articles", func(table *db.Blueprint) {
			table.ID()
			table.String("title")
			table.Text("body").Nullable()
			table.FullText("title", "body")
		})
		articles := db.Table("dbtest_articles").On(conn)
		err := articles.Insert(ctx,
			db.Values{"title": "Gardening", "body": "Tomatoes need sun and water"},
			db.Values{"title": "Database tips", "body": "Index the database columns that your database queries filter"},
			db.Values{"title": "Cooking", "body": "A database of recipes"},
			db.Values{"title": "Nothing", "body": nil},
		)
		if err != nil {
			t.Fatal(err)
		}

		if diff := cmp.Diff([]string{"Database tips", "Cooking"}, titles(t, articles.WhereFullText(search).OrderByRelevance(search))); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}

		other := db.WebSearch
		if conn.Dialect() != db.Postgres {
			other = db.Boolean
		}
		mode := db.FullText{Columns: []string{"title", "body"}, Terms: "database -recipes", Mode: other}
		if diff := cmp.Diff([]string{"Database tips"}, titles(t, articles.WhereFullText(mode))); diff != "" {
			t.Errorf("%v titles differ (-want +got):\n%s", other, diff)
		}

		wrong := db.Boolean
		if conn.Dialect() != db.Postgres {
			wrong = db.WebSearch
		}
		if _, err := articles.WhereFullText(db.FullText{Columns: []string{"title"}, Terms: "x", Mode: wrong}).Count(ctx); err == nil || !strings.Contains(err.Error(), "search mode runs on") {
			t.Errorf("another database's mode ran with %v, want an error", err)
		}
	})
}

func TestJoinsAndSubqueriesAsSourcesAndColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})
		users := db.Table("dbtest_users").On(conn)
		posts := db.Table("dbtest_posts").On(conn)

		type row struct {
			Name  string
			Title *string
		}
		got, err := posts.RightJoin("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id").
			Select("dbtest_users.name", "dbtest_posts.title").
			OrderBy("dbtest_users.id").OrderBy("dbtest_posts.id").
			Get[row](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 4 || got[3].Name != "Abigail" || got[3].Title != nil {
			t.Errorf("RightJoin read %+v, want Taylor's three posts and Abigail with none", got)
		}

		if n, err := users.CrossJoin("dbtest_posts").Count(ctx); err != nil || n != 6 {
			t.Errorf("CrossJoin counted %d (%v), want 2 users × 3 posts", n, err)
		}

		var popular []string
		popular, err = users.JoinOn("dbtest_posts as p", func(q *db.Query) *db.Query {
			return q.WhereColumn("p.user_id", "=", "dbtest_users.id").Where("p.votes", ">", 50)
		}).OrderBy("p.votes").Pluck[string](ctx, "p.title")
		if diff := cmp.Diff([]string{"Popular", "Draft"}, popular); err != nil || diff != "" {
			t.Errorf("JoinOn read %v (%v), want the posts with more than 50 votes", popular, err)
		}

		everyone, err := users.LeftJoinOn("dbtest_posts as p", func(q *db.Query) *db.Query {
			return q.WhereColumn("p.user_id", "=", "dbtest_users.id").Where("p.title", "=", "Hello")
		}).Select("name", "p.title").OrderBy("dbtest_users.id").Get[row](ctx)
		if err != nil || len(everyone) != 2 || *everyone[0].Title != "Hello" || everyone[1].Title != nil {
			t.Errorf("LeftJoinOn read %+v (%v), want Taylor with Hello and Abigail with none", everyone, err)
		}

		if _, err := users.JoinOn("dbtest_posts", func(q *db.Query) *db.Query { return q }).Count(ctx); err == nil {
			t.Error("a JoinOn without a condition counted, want an error")
		}

		most := posts.Select("user_id").SelectRaw("max(votes) as most").GroupBy("user_id")
		type bestRow struct {
			Name string
			Most int64
		}
		best, err := users.JoinSub(most, "most", "most.user_id", "=", "dbtest_users.id").Select("name", "most.most").Get[bestRow](ctx)
		if err != nil || len(best) != 1 || best[0].Name != "Taylor" || best[0].Most != 500 {
			t.Errorf("JoinSub read %+v (%v), want Taylor with 500", best, err)
		}
		type allRow struct {
			Name string
			Most *int64
		}
		all, err := users.LeftJoinSub(most, "most", "most.user_id", "=", "dbtest_users.id").Select("name", "most.most").OrderBy("name").Get[allRow](ctx)
		if err != nil || len(all) != 2 || all[0].Most != nil || *all[1].Most != 500 {
			t.Errorf("LeftJoinSub read %+v (%v), want Abigail without a most and Taylor with 500", all, err)
		}

		totals := posts.Select("user_id").SelectRaw("sum(votes) as total").GroupBy("user_id")
		big, err := db.TableSub(totals, "totals").On(conn).Where("total", ">", 600).Pluck[int64](ctx, "user_id")
		if err != nil || len(big) != 1 {
			t.Errorf("TableSub read %v (%v), want Taylor's id", big, err)
		}
		if _, err := db.TableSub(totals, "totals").On(conn).Delete(ctx); err == nil {
			t.Error("a delete from a subquery ran, want an error")
		}

		counted := posts.SelectRaw("count(*)").WhereColumn("dbtest_posts.user_id", "=", "dbtest_users.id")
		type countRow struct {
			Name       string
			PostsCount int64
		}
		if counts, err := users.Select("name").SelectSub(counted, "posts_count").OrderBy("id").Get[countRow](ctx); err != nil || len(counts) != 2 || counts[0].PostsCount != 3 || counts[1].PostsCount != 0 {
			t.Errorf("SelectSub read %+v (%v), want 3 for Taylor and 0 for Abigail", counts, err)
		}
	})
}

func TestExistsAndSubqueryComparisons(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})
		users := db.Table("dbtest_users").On(conn)
		authored := db.Table("dbtest_posts").WhereColumn("dbtest_posts.user_id", "=", "dbtest_users.id")

		names := func(q *db.Query) []string {
			t.Helper()
			got, err := q.OrderBy("id").Pluck[string](ctx, "name")
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		if diff := cmp.Diff([]string{"Taylor"}, names(users.WhereExists(authored))); diff != "" {
			t.Errorf("WhereExists names differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"Abigail"}, names(users.WhereNotExists(authored))); diff != "" {
			t.Errorf("WhereNotExists names differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"Taylor"}, names(users.WhereExists(authored.Where("votes", ">", 400)))); diff != "" {
			t.Errorf("WhereExists with a value names differ (-want +got):\n%s", diff)
		}

		most := db.Table("dbtest_posts").SelectRaw("max(votes)").WhereColumn("dbtest_posts.user_id", "=", "dbtest_users.id")
		if diff := cmp.Diff([]string{"Taylor"}, names(users.WhereSub(most, ">=", 500))); diff != "" {
			t.Errorf("WhereSub names differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"Abigail"}, names(users.WhereSub(most, "=", nil))); diff != "" {
			t.Errorf("WhereSub with nil names differ (-want +got):\n%s", diff)
		}
	})
}

func TestHavingFiltersGroupsByAggregates(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		abigail := insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})
		insert(t, conn, "dbtest_posts", db.Values{"user_id": abigail, "title": "First", "votes": 700})
		byUser := db.Table("dbtest_posts").On(conn).Select("user_id").GroupBy("user_id").OrderBy("user_id")

		authors := func(q *db.Query) int {
			t.Helper()
			ids, err := q.Pluck[int64](ctx, "user_id")
			if err != nil {
				t.Fatal(err)
			}
			return len(ids)
		}
		cases := []struct {
			name  string
			query *db.Query
			want  int
		}{
			{"count", byUser.Having("count(*)", "=", 3), 1},
			{"sum", byUser.Having("sum(votes)", ">", 600), 2},
			{"sum above both", byUser.Having("SUM( votes )", ">", 700), 0},
			{"min", byUser.Having("min(votes)", ">=", 700), 1},
			{"count distinct", byUser.Having("count(distinct title)", ">", 1), 1},
			{"a grouped column", byUser.Having("user_id", "=", abigail), 1},
			{"or", byUser.Having("max(votes)", "=", 500).OrHaving("max(votes)", "=", 700), 2},
		}
		for _, c := range cases {
			if got := authors(c.query); got != c.want {
				t.Errorf("%s: %d groups, want %d", c.name, got, c.want)
			}
		}

		if _, err := byUser.Having("sum(*)", ">", 1).Count(ctx); err == nil {
			t.Error("sum(*) counted, want an error")
		}

		// Counting grouped or aggregate Having queries without an explicit Select
		// must not project * inside the grouped subquery.
		grouped := db.Table("dbtest_posts").On(conn).GroupBy("user_id")
		countCases := []struct {
			name  string
			query *db.Query
			want  int
		}{
			{"grouped having count", grouped.Having("count(*)", "=", 3), 1},
			{"grouped having sum", grouped.Having("sum(votes)", ">", 600), 2},
			{"grouped having column", grouped.Having("user_id", "=", abigail), 1},
			{"grouped having raw", grouped.HavingRaw("sum(votes) > ?", 600), 2},
		}
		if conn.Dialect() != db.SQLite {
			countCases = append(countCases,
				struct {
					name  string
					query *db.Query
					want  int
				}{"ungrouped having aggregate match", db.Table("dbtest_posts").On(conn).Having("sum(votes)", ">", 600), 1},
				struct {
					name  string
					query *db.Query
					want  int
				}{"ungrouped having aggregate miss", db.Table("dbtest_posts").On(conn).Having("sum(votes)", ">", 100000), 0},
			)
		}
		for _, c := range countCases {
			got, err := c.query.Count(ctx)
			if err != nil || got != c.want {
				t.Errorf("%s: Count = (%d, %v), want (%d, nil)", c.name, got, err, c.want)
			}
		}
	})
}

func TestOrderingByListsRandomlyAndAgain(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn)
		page := posts.OrderByDesc("id").ForPage(2, 1)
		feed := db.TableSub(posts.Select("title").SelectRaw("-votes as created_at"), "feed").On(conn)
		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"latest", feed.Latest(), []string{"Hello", "Popular", "Draft"}},
			{"oldest", feed.Oldest(), []string{"Draft", "Popular", "Hello"}},
			{"latest by votes", posts.Latest("votes"), []string{"Draft", "Popular", "Hello"}},
			{"oldest by votes", posts.Oldest("votes"), []string{"Hello", "Popular", "Draft"}},
			{"in order of", posts.InOrderOf("title", "Draft", "Hello").OrderBy("id"), []string{"Draft", "Hello", "Popular"}},
			{"in order of nothing", posts.InOrderOf("title").OrderByDesc("id"), []string{"Draft", "Popular", "Hello"}},
			{"in order of null", posts.InOrderOf("published_at", nil).OrderBy("id"), []string{"Draft", "Hello", "Popular"}},
			{"reorder", posts.Latest("votes").Reorder().OrderBy("title"), []string{"Draft", "Hello", "Popular"}},
			{"for page", posts.OrderBy("id").ForPage(2, 2), []string{"Draft"}},
			{"for page zero", posts.OrderBy("id").ForPage(0, 2), []string{"Hello", "Popular"}},
			{"without limit", page.WithoutLimit(), []string{"Popular", "Hello"}},
			{"without limit or offset", page.WithoutLimit().Offset(0), []string{"Draft", "Popular", "Hello"}},
			{"original page", page, []string{"Popular"}},
			{"direction", posts.OrderByDirection("votes", db.Desc), []string{"Draft", "Popular", "Hello"}},
		}
		for _, c := range cases {
			if diff := cmp.Diff(c.want, titles(t, c.query)); diff != "" {
				t.Errorf("%s: titles differ (-want +got):\n%s", c.name, diff)
			}
		}

		if got := titles(t, posts.InRandomOrder()); len(got) != 3 {
			t.Errorf("InRandomOrder read %v, want every post", got)
		}
	})
}

func TestNullsSortInTheSamePlaceOnEveryDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_due_tasks", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.Integer("due_in").Nullable()
		})
		tasks := db.Table("dbtest_due_tasks").On(conn)
		err := tasks.Insert(ctx,
			db.Values{"name": "Plan", "due_in": 3},
			db.Values{"name": "Someday", "due_in": nil},
			db.Values{"name": "Ship", "due_in": 1},
		)
		if err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"nulls first, ascending", tasks.OrderByNullsFirst("due_in", db.Asc), []string{"Someday", "Ship", "Plan"}},
			{"nulls first, descending", tasks.OrderByNullsFirst("due_in", db.Desc), []string{"Someday", "Plan", "Ship"}},
			{"nulls last, ascending", tasks.OrderByNullsLast("due_in", db.Asc), []string{"Ship", "Plan", "Someday"}},
			{"nulls last, descending", tasks.OrderByNullsLast("due_in", db.Desc), []string{"Plan", "Ship", "Someday"}},
			{"qualified", tasks.OrderByNullsLast("dbtest_due_tasks.due_in", db.Asc), []string{"Ship", "Plan", "Someday"}},
		}
		for _, c := range cases {
			got, err := c.query.Pluck[string](ctx, "name")
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if diff := cmp.Diff(c.want, got); diff != "" {
				t.Errorf("%s: names differ (-want +got):\n%s", c.name, diff)
			}
		}
	})
}

func TestParseDirectionRejectsAnythingButAscAndDesc(t *testing.T) {
	for input, want := range map[string]db.Direction{"asc": db.Asc, "DESC": db.Desc, "Desc": db.Desc} {
		if got, err := db.ParseDirection(input); err != nil || got != want {
			t.Errorf("ParseDirection(%q) = %v (%v), want %v", input, got, err, want)
		}
	}
	for _, input := range []string{"", "descending", "desc;drop table users", " asc"} {
		_, err := db.ParseDirection(input)
		directionErr, ok := errors.AsType[*db.DirectionError](err)
		if !ok || directionErr.StatusCode() != 400 {
			t.Errorf("ParseDirection(%q) = %v, want a 400 DirectionError", input, err)
		}
	}
}

func TestRelativeDatesCompareWithNowWhenTheQueryRuns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		now := time.Now().UTC()
		if now.Add(-time.Minute).Day() != now.Day() || now.Add(time.Minute).Day() != now.Day() {
			t.Skip("today is about to change, so today's rows are ambiguous")
		}
		users := db.Table("dbtest_users").On(conn)
		taylor, err := users.Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		insert(t, conn, "dbtest_posts", db.Values{"user_id": taylor, "title": "Today", "published_at": now.Add(-time.Second)})
		insert(t, conn, "dbtest_posts", db.Values{"user_id": taylor, "title": "Soon", "published_at": now.Add(48 * time.Hour)})
		posts := db.Table("dbtest_posts").On(conn).OrderBy("id")

		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"past", posts.WherePast("published_at"), []string{"Hello", "Popular", "Today"}},
			{"now or past", posts.WhereNowOrPast("published_at"), []string{"Hello", "Popular", "Today"}},
			{"future", posts.WhereFuture("published_at"), []string{"Soon"}},
			{"now or future", posts.WhereNowOrFuture("published_at"), []string{"Soon"}},
			{"today", posts.WhereToday("published_at"), []string{"Today"}},
			{"before today", posts.WhereBeforeToday("published_at"), []string{"Hello", "Popular"}},
			{"today or before", posts.WhereTodayOrBefore("published_at"), []string{"Hello", "Popular", "Today"}},
			{"after today", posts.WhereAfterToday("published_at"), []string{"Soon"}},
			{"today or after", posts.WhereTodayOrAfter("published_at"), []string{"Today", "Soon"}},
			{"in a subquery", posts.WhereIn("id", db.Table("dbtest_posts").Select("id").WhereFuture("published_at")), []string{"Soon"}},
		}
		for _, c := range cases {
			if diff := cmp.Diff(c.want, titles(t, c.query)); diff != "" {
				t.Errorf("%s: titles differ (-want +got):\n%s", c.name, diff)
			}
		}

		_, args, err := posts.WhereToday("published_at").WherePast("published_at").ToSQL(ctx)
		if err != nil || len(args) != 2 || args[0] != now.Format(time.DateOnly) {
			t.Fatalf("ToSQL bound %#v (%v), want today's date and the time", args, err)
		}
		if bound, ok := args[1].(time.Time); !ok || bound.Before(now) || bound.Location() != time.UTC {
			t.Errorf("ToSQL bound %#v for now, want the time in UTC when it ran", args[1])
		}
	})
}

func TestOptionalFiltersAndLiteralSubstrings(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn).OrderBy("id")
		user, err := db.Table("dbtest_users").On(conn).Value[int64](t.Context(), "id")
		if err != nil {
			t.Fatal(err)
		}
		for _, title := range []string{`Save 50%_\today`, `Save 500A\today`, `Save 50%x\today`} {
			insert(t, conn, "dbtest_posts", db.Values{"user_id": user, "title": title})
		}
		matches := posts.WhereContainsIf(true, "title", `VE 50%_\T`).WhereEqIf(false, "votes", 99)
		if got := titles(t, matches); !slices.Equal(got, []string{`Save 50%_\today`}) {
			t.Errorf("literal substring matched %v", got)
		}
		if got := titles(t, posts.WhereEqIf(true, "votes", 0)); !slices.Equal(got, []string{`Save 50%_\today`, `Save 500A\today`, `Save 50%x\today`}) {
			t.Errorf("zero votes matched %v", got)
		}
		all := posts.WhereEqIf(false, "votes", 0).WhereContainsIf(false, "title", "Save")
		if got := titles(t, all); len(got) != 6 {
			t.Errorf("omitted filters matched %v", got)
		}
	})
}

func TestNullSafeComparisonsAndCaseSensitiveLikes(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).OrderBy("id")
		if _, err := posts.Reorder().Where("title", "=", "Hello").Update(ctx, db.Values{"body": "x"}); err != nil {
			t.Fatal(err)
		}
		taylor, err := db.Table("dbtest_users").On(conn).Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		insert(t, conn, "dbtest_posts", db.Values{"user_id": taylor, "title": "Why?"})
		insert(t, conn, "dbtest_posts", db.Values{"user_id": taylor, "title": "Whyx"})

		cases := []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"distinct from a value", posts.WhereDistinctFrom("body", "x"), []string{"Popular", "Draft", "Why?", "Whyx"}},
			{"distinct from null", posts.WhereDistinctFrom("body", nil), []string{"Hello"}},
			{"not distinct from a value", posts.WhereNotDistinctFrom("body", "x"), []string{"Hello"}},
			{"not distinct from null", posts.WhereNotDistinctFrom("body", nil), []string{"Popular", "Draft", "Why?", "Whyx"}},
			{"like ignores case", posts.WhereLike("title", "hel%", false), []string{"Hello"}},
			{"or like ignores case", posts.WhereLike("title", "hel%", false).OrWhereLike("title", "dra%", false), []string{"Hello", "Draft"}},
			{"or like with case", posts.WhereLike("title", "hel%", true).OrWhereLike("title", "Dra%", true), []string{"Draft"}},
			{"like with case", posts.WhereLike("title", "hel%", true), []string{}},
			{"like with the right case", posts.WhereLike("title", "Hel_o", true), []string{"Hello"}},
			{"not like with case", posts.WhereNotLike("title", "%o%", true), []string{"Draft", "Why?", "Whyx"}},
			{"not like ignores case", posts.WhereNotLike("title", "%H%", false), []string{"Popular", "Draft"}},
			{"or not like ignores case", posts.WhereLike("title", "hel%", false).OrWhereNotLike("title", "%h%", false), []string{"Hello", "Popular", "Draft"}},
			{"a question mark is literal", posts.WhereLike("title", "Why?", true), []string{"Why?"}},
			{"a star is literal", posts.WhereLike("title", "Why*", true), []string{}},
		}
		for _, c := range cases {
			if diff := cmp.Diff(c.want, titles(t, c.query)); diff != "" {
				t.Errorf("%s: titles differ (-want +got):\n%s", c.name, diff)
			}
		}
	})
}

func TestWhereLikeOverridesAMySQLCaseSensitiveCollation(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		if conn.Dialect() != db.MySQL && conn.Dialect() != db.MariaDB {
			t.Skip("uses a MySQL and MariaDB collation")
		}
		ctx := conn.Context(t.Context())
		create(t, conn, "querytest_coupons", func(table *db.Blueprint) {
			table.String("code").Charset("utf8mb4").Collation("utf8mb4_bin")
		})
		coupons := db.Table("querytest_coupons").OrderBy("code")
		if err := coupons.Insert(ctx, db.Values{"code": "SUMMER25"}, db.Values{"code": "winter25"}); err != nil {
			t.Fatal(err)
		}

		codes, err := coupons.WhereLike("code", "summer%", false).Pluck[string](ctx, "code")
		if err != nil || !slices.Equal(codes, []string{"SUMMER25"}) {
			t.Errorf("case-insensitive matches = %v, %v; want [SUMMER25]", codes, err)
		}
		codes, err = coupons.WhereNotLike("code", "summer%", false).Pluck[string](ctx, "code")
		if err != nil || !slices.Equal(codes, []string{"winter25"}) {
			t.Errorf("case-insensitive non-matches = %v, %v; want [winter25]", codes, err)
		}
	})
}

func TestUpdateOrInsertUpdatesTheMatchOrInsertsOne(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		users := db.Table("dbtest_users").On(conn)

		if err := users.UpdateOrInsert(ctx, db.Values{"email": "taylor@laravel.com"}, db.Values{"name": "Otwell"}); err != nil {
			t.Fatal(err)
		}
		if err := users.UpdateOrInsert(ctx, db.Values{"email": "jess@laravel.com"}, db.Values{"name": "Jess"}); err != nil {
			t.Fatal(err)
		}
		if err := users.UpdateOrInsert(ctx, db.Values{"email": "jess@laravel.com"}, db.Values{}); err != nil {
			t.Fatal(err)
		}
		if err := users.Where("email", "=", "joe@laravel.com").UpdateOrInsert(ctx, nil, db.Values{"email": "joe@laravel.com", "name": "Joe"}); err != nil {
			t.Fatal(err)
		}
		for _, empty := range []db.Values{nil, {}} {
			if err := users.UpdateOrInsert(ctx, empty, db.Values{"name": "Overwritten"}); err == nil {
				t.Errorf("UpdateOrInsert(%#v) without Where succeeded, want an error", empty)
			}
		}

		type userSummary struct{ Name, Email string }
		got, err := users.Select("name", "email").OrderBy("id").Get[userSummary](ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []userSummary{{"Otwell", "taylor@laravel.com"}, {"Jess", "jess@laravel.com"}, {"Joe", "joe@laravel.com"}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("users differ (-want +got):\n%s", diff)
		}
	})
}

func TestReturningWritesScanTheRowsTheyWrote(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		mariadb := conn.Dialect() == db.MariaDB
		if mariadb && os.Getenv("LARAVEL_TEST_MARIADB_URL") == "" {
			t.Skip("the MariaDB run uses a MySQL server, which has no returning clause")
		}
		users := db.Table("dbtest_users").On(conn)

		if conn.Dialect() == db.MySQL {
			type idRow struct{ ID int64 }
			_, err := users.InsertReturning[idRow](ctx, db.Values{"name": "Jess", "email": "jess@laravel.com"})
			if err == nil || !strings.Contains(err.Error(), "MySQL") {
				t.Errorf("InsertReturning on MySQL returned %v, want an error that names MySQL", err)
			}
			return
		}

		type user struct {
			ID    int64
			Name  string
			Email string
		}
		jess, err := users.InsertReturning[user](ctx, db.Values{"name": "Jess", "email": "jess@laravel.com"})
		if err != nil {
			t.Fatal(err)
		}
		if jess.ID == 0 || jess.Name != "Jess" {
			t.Errorf("InsertReturning scanned %+v, want Jess with an id", jess)
		}

		ids, err := users.Select("id").InsertReturning[[]int64](ctx, db.Values{"name": "A", "email": "a@laravel.com"}, db.Values{"name": "B", "email": "b@laravel.com"})
		if err != nil || len(ids) != 2 || ids[0] <= jess.ID {
			t.Errorf("InsertReturning into a slice scanned %v (%v), want two new ids", ids, err)
		}

		if !mariadb {
			if renamed, err := users.WhereIn("id", ids).UpdateReturning[[]user](ctx, db.Values{"name": "Renamed"}); err != nil || len(renamed) != 2 || renamed[0].Name != "Renamed" {
				t.Errorf("UpdateReturning scanned %+v (%v), want two renamed users", renamed, err)
			}
			if _, err := users.Where("id", "=", -1).UpdateReturning[user](ctx, db.Values{"name": "Nobody"}); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("UpdateReturning with no match returned %v, want a not found error", err)
			}
		}

		if deleted, err := users.Where("id", "=", jess.ID).DeleteReturning[user](ctx); err != nil || deleted != jess {
			t.Errorf("DeleteReturning scanned %+v (%v), want %+v", deleted, err, jess)
		}
		if n, err := users.Where("id", "=", jess.ID).Count(ctx); err != nil || n != 0 {
			t.Errorf("Jess is still there: %d (%v)", n, err)
		}
	})
}

func TestChunkingInTheQuerysOrderAndBackwards(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)

		var pages [][]string
		for page, err := range posts.Select("title").OrderByDesc("votes").Chunk[string](ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, page)
		}
		if diff := cmp.Diff([][]string{{"Draft", "Popular"}, {"Hello"}}, pages); diff != "" {
			t.Errorf("Chunk pages differ (-want +got):\n%s", diff)
		}

		pages = nil
		for page, err := range posts.Select("title").OrderBy("id").Offset(1).Limit(2).Chunk[string](ctx, 1) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, page)
		}
		if diff := cmp.Diff([][]string{{"Popular"}, {"Draft"}}, pages); diff != "" {
			t.Errorf("Chunk within a limit and offset differs (-want +got):\n%s", diff)
		}

		for _, err := range posts.Chunk[Post](ctx, 2) {
			if err == nil || !strings.Contains(err.Error(), "order") {
				t.Errorf("Chunk without an order yielded %v, want an error that asks for one", err)
			}
		}

		var newest [][]string
		for page, err := range posts.Where("votes", "<", 400).OrWhere("title", "=", "Draft").ChunkByIDDesc[Post](ctx, 2, "id") {
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, post := range page {
				names = append(names, post.Title)
			}
			newest = append(newest, names)
		}
		if diff := cmp.Diff([][]string{{"Draft", "Popular"}, {"Hello"}}, newest); diff != "" {
			t.Errorf("ChunkByIDDesc pages differ (-want +got):\n%s", diff)
		}

		// The query's limit counts every page's rows, and its offset skips
		// rows before the first page only.
		for _, c := range []struct {
			name  string
			query *db.Query
			want  [][]string
		}{
			{"a limit", posts.Limit(2), [][]string{{"Hello"}, {"Popular"}}},
			{"an offset", posts.Offset(1), [][]string{{"Popular"}, {"Draft"}}},
			{"both", posts.Offset(1).Limit(1), [][]string{{"Popular"}}},
		} {
			var pages [][]string
			for page, err := range c.query.ChunkByID[Post](ctx, 1, "id") {
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, post := range page {
					names = append(names, post.Title)
				}
				pages = append(pages, names)
			}
			if diff := cmp.Diff(c.want, pages); diff != "" {
				t.Errorf("ChunkByID with %s differs (-want +got):\n%s", c.name, diff)
			}
		}

		var lazy []string
		for post, err := range posts.LazyByIDDesc[Post](ctx, 1, "id") {
			if err != nil {
				t.Fatal(err)
			}
			if lazy = append(lazy, post.Title); len(lazy) == 2 {
				break
			}
		}
		if diff := cmp.Diff([]string{"Draft", "Popular"}, lazy); diff != "" {
			t.Errorf("LazyByIDDesc differs (-want +got):\n%s", diff)
		}
	})
}

func TestCursorYieldsEveryRowOfOneQuery(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).OrderBy("id")

		var got []string
		for post, err := range posts.Cursor[Post](ctx) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, post.Title)
		}
		if diff := cmp.Diff([]string{"Hello", "Popular", "Draft"}, got); diff != "" {
			t.Errorf("Cursor differs (-want +got):\n%s", diff)
		}

		for votes, err := range posts.Select("votes").Cursor[int64](ctx) {
			if err != nil || votes != 12 {
				t.Errorf("Cursor of one column yielded %d (%v), want 12 first", votes, err)
			}
			break
		}
		if n, err := posts.Count(ctx); err != nil || n != 3 {
			t.Errorf("after a broken loop, Count = %d (%v): the cursor's connection wasn't released", n, err)
		}

		for _, err := range db.Table("dbtest_posts").On(conn).Select("title").Cursor[struct{ Missing string }](ctx) {
			if err != nil {
				t.Errorf("a cursor of a struct without the read column failed: %v", err)
			}
		}
		for _, err := range db.Table("dbtest_missing").On(conn).Cursor[Post](ctx) {
			if err == nil {
				t.Error("a cursor on a missing table yielded no error")
			}
		}
	})
}

func TestCountReadsNoColumnsItDoesntNeed(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)

		// Both tables have an id, which MySQL refuses twice in a subquery.
		joined := posts.Join("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id")
		if count, err := joined.OrderBy("dbtest_posts.id").Limit(2).Count(ctx); err != nil || count != 2 {
			t.Errorf("Count of a limited join = %d (%v), want 2", count, err)
		}
		if count, err := posts.GroupBy("user_id").Count(ctx); err != nil || count != 1 {
			t.Errorf("Count of a grouped query without a select = %d (%v), want 1 group", count, err)
		}
	})
}

func TestAggregatesOfASubqueryNameColumnsWithATable(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)
		joined := posts.Join("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id")
		aliased := db.Table("dbtest_posts as p").On(conn)

		for _, c := range []struct {
			name   string
			query  *db.Query
			fn     func(*db.Query, context.Context, string) (int64, error)
			column string
			expect int64
		}{
			{"limited", posts.OrderBy("dbtest_posts.id").Limit(2), (*db.Query).Sum[int64], "dbtest_posts.votes", 111},
			// Both tables have an id, which MySQL refuses twice in a subquery.
			{"limited join", joined.OrderBy("dbtest_posts.id").Limit(2), (*db.Query).Sum[int64], "dbtest_posts.votes", 111},
			{"offset join max", joined.OrderBy("dbtest_posts.id").Offset(1), (*db.Query).Max[int64], "dbtest_posts.votes", 500},
			{"distinct select", posts.Select("dbtest_posts.title", "dbtest_posts.votes").Distinct(), (*db.Query).Sum[int64], "dbtest_posts.votes", 611},
			{"grouped", posts.Select("dbtest_posts.user_id").SelectRaw("sum(votes) as votes").GroupBy("dbtest_posts.user_id"), (*db.Query).Sum[int64], "dbtest_posts.votes", 611},
			{"union, the first query's table", posts.Select("dbtest_posts.votes").Where("votes", "<", 50).Union(aliased.Select("p.votes").Where("p.votes", ">", 400)), (*db.Query).Sum[int64], "dbtest_posts.votes", 512},
			{"union, the second query's table", posts.Select("dbtest_posts.votes").Where("votes", "<", 50).Union(aliased.Select("p.votes").Where("p.votes", ">", 400)), (*db.Query).Max[int64], "p.votes", 500},
			{"union, a joined table", joined.Select("dbtest_posts.votes").Where("votes", "<", 50).Union(posts.Select("votes").Where("votes", ">", 400)), (*db.Query).Min[int64], "dbtest_posts.votes", 12},
		} {
			if got, err := c.fn(c.query, ctx, c.column); err != nil || got != c.expect {
				t.Errorf("%s = %d (%v), want %d", c.name, got, err, c.expect)
			}
		}

		if n, err := joined.OrderBy("dbtest_posts.id").Limit(2).CountDistinct(ctx, "dbtest_posts.user_id"); err != nil || n != 1 {
			t.Errorf("CountDistinct of a limited join = %d (%v), want 1", n, err)
		}
		avg, err := posts.Where("votes", ">", 1000).Limit(1).Avg[*float64](ctx, "dbtest_posts.votes")
		if err != nil || avg != nil {
			t.Errorf("Avg of no rows = %v (%v), want nil", avg, err)
		}
	})
}

func TestPluckAndValueReadOneColumnOfAUnion(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)
		union := posts.Where("votes", "<", 50).Union(posts.Where("votes", ">", 400))

		for _, c := range []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"qualified order", union.OrderBy("dbtest_posts.votes"), []string{"Hello", "Draft"}},
			{"limit", union.OrderByDesc("dbtest_posts.votes").Limit(1), []string{"Draft"}},
			{"offset", union.OrderBy("votes").Offset(1).Limit(5), []string{"Draft"}},
			{"raw order binds after the union", union.OrderByRaw("case when title = ? then 0 else 1 end", "Draft"), []string{"Draft", "Hello"}},
		} {
			titles, err := c.query.Pluck[string](ctx, "dbtest_posts.title")
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			if diff := cmp.Diff(c.want, titles); diff != "" {
				t.Errorf("%s (-want +got):\n%s", c.name, diff)
			}
		}

		title, err := union.OrderByDesc("dbtest_posts.votes").Value[string](ctx, "title")
		if err != nil || title != "Draft" {
			t.Errorf("Value of a union = %q (%v), want Draft", title, err)
		}
		_, err = posts.Where("votes", "<", 0).Union(posts.Where("votes", ">", 1000)).Value[string](ctx, "title")
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("Value of an empty union: %v, want no rows", err)
		}
	})
}

func TestUpsertSetComputesValuesFromTheIncomingAndCurrentRow(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_page_views", func(table *db.Blueprint) {
			table.ID()
			table.String("path").Unique()
			table.Integer("views")
		})
		views := db.Table("dbtest_page_views")
		count := func(path string, n int) {
			t.Helper()
			_, err := views.UpsertSet(ctx,
				[]db.Values{{"path": path, "views": n}},
				[]string{"path"},
				db.Values{"views": db.Raw("dbtest_page_views.views + ?", db.Excluded("views"))},
			)
			if err != nil {
				t.Fatal(err)
			}
		}
		count("/", 1)
		count("/", 2)
		count("/about", 5)
		count("/", 4)

		type viewRow struct {
			Path  string
			Views int64
		}
		got, err := views.Select("path", "views").OrderBy("path").Get[viewRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []viewRow{{"/", 7}, {"/about", 5}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("views differ (-want +got):\n%s", diff)
		}

		if _, err := views.UpsertSet(ctx, []db.Values{{"path": "/", "views": 100}}, []string{"path"}, db.Values{}); err != nil {
			t.Fatal(err)
		}
		root, err := views.Where("path", "=", "/").Value[int64](ctx, "views")
		if err != nil || root != 7 {
			t.Errorf("an empty set changed / to %d (%v), want it left at 7", root, err)
		}

		if _, err := views.Where("path", "=", db.Excluded("path")).Count(ctx); err == nil || !strings.Contains(err.Error(), "only for Query.UpsertSet") {
			t.Errorf("Excluded outside an upsert failed with %v, want an error naming UpsertSet", err)
		}
	})
}

func TestIncrementTakesIntegersFloatsAndDecimals(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_accounts", func(table *db.Blueprint) {
			table.ID()
			table.Decimal("balance", 12, 2)
			table.Double("score")
			table.Integer("logins")
		})
		accounts := db.Table("dbtest_accounts")
		if err := accounts.Insert(ctx, db.Values{"balance": numeric.MustParse("10.10"), "score": 1.5, "logins": 0}); err != nil {
			t.Fatal(err)
		}
		if _, err := accounts.Increment(ctx, "balance", numeric.MustParse("0.25")); err != nil {
			t.Fatal(err)
		}
		if _, err := accounts.Decrement(ctx, "balance", numeric.MustParse("5.05")); err != nil {
			t.Fatal(err)
		}
		if _, err := accounts.Increment(ctx, "score", 0.25); err != nil {
			t.Fatal(err)
		}
		if _, err := accounts.Increment(ctx, "logins", int32(3)); err != nil {
			t.Fatal(err)
		}

		type accountRow struct {
			Balance numeric.Decimal
			Score   float64
			Logins  int64
		}
		got, err := accounts.Select("balance", "score", "logins").First[accountRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Balance.Equal(numeric.MustParse("5.30")) || got.Score != 1.75 || got.Logins != 3 {
			t.Errorf("read %v, %v, %v, want 5.30, 1.75, 3", got.Balance, got.Score, got.Logins)
		}
	})
}

func TestRawCursorYieldsRowsUntilTheLoopStops(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		var seen []string
		for post, err := range db.Cursor[Post](ctx, "select * from dbtest_posts where votes > ? order by votes desc", 10) {
			if err != nil {
				t.Fatal(err)
			}
			seen = append(seen, post.Title)
			if len(seen) == 2 {
				break
			}
		}
		if !slices.Equal(seen, []string{"Draft", "Popular"}) {
			t.Errorf("the cursor yielded %v, want Draft then Popular", seen)
		}

		// The break released the connection, so the query after it runs.
		if _, err := db.Table("dbtest_posts").Count(ctx); err != nil {
			t.Fatal(err)
		}
		for _, err := range db.Cursor[string](ctx, "select title from dbtest_posts where id in (?)", db.In([]int{})) {
			if err == nil || !strings.Contains(err.Error(), "empty slice") {
				t.Errorf("an empty list yielded %v, want the In error", err)
			}
		}
	})
}

func TestOrderBySubSortsBySubqueryValue(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})
		jess := insert(t, conn, "dbtest_users", db.Values{"name": "Jess", "email": "jess@laravel.com"})
		insert(t, conn, "dbtest_posts", db.Values{"user_id": jess, "title": "Viral", "votes": 1000})

		mostVotes := db.Table("dbtest_posts").SelectRaw("max(votes)").WhereColumn("dbtest_posts.user_id", "=", "dbtest_users.id")
		var desc, asc []string
		users := db.Table("dbtest_users").On(conn)
		desc, err := users.OrderBySubDesc(mostVotes).OrderBy("name").Pluck[string](ctx, "name")
		if err != nil {
			t.Fatal(err)
		}
		asc, err = users.WhereNotNull("id").OrderBySub(mostVotes.Where("votes", ">", 0)).Limit(2).Pluck[string](ctx, "name")
		if err != nil {
			t.Fatal(err)
		}
		// NULL sorts first ascending on SQLite and MySQL, and last on
		// PostgreSQL, so compare the users who have posts.
		if i, j := slices.Index(desc, "Jess"), slices.Index(desc, "Taylor"); i < 0 || j < 0 || i > j {
			t.Errorf("descending by most votes read %v, want Jess before Taylor", desc)
		}
		if len(asc) != 2 {
			t.Errorf("ascending with a limit read %v, want 2 names", asc)
		}
	})
}

func TestFailuresClassifyCheckViolations(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_prices", func(table *db.Blueprint) {
			table.ID()
			table.Integer("price")
			table.Check("dbtest_prices_price_check", "price >= 0")
		})
		err := db.Table("dbtest_prices").Insert(ctx, db.Values{"price": -1})
		if got := db.FailureOf(err); got != db.CheckViolation {
			t.Errorf("a negative price failed as %v (%v), want CheckViolation", got, err)
		}
		err = db.Table("dbtest_prices").Insert(ctx, db.Values{"price": 1, "id": 1})
		if err != nil {
			t.Fatal(err)
		}
		if got := db.FailureOf(db.Table("dbtest_prices").Insert(ctx, db.Values{"price": 1, "id": 1})); got != db.UniqueViolation {
			t.Errorf("a duplicate key failed as %v, want UniqueViolation", got)
		}
	})
}

func TestListenersSeeTheConnectionsName(t *testing.T) {
	var names []string
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", Name: "reporting", Listener: func(_ context.Context, q db.ExecutedQuery) {
		names = append(names, q.Connection)
	}}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx := conn.Context(t.Context())
	err = db.Transaction(ctx, func(ctx context.Context) error {
		_, err := db.Exec(ctx, "select 1")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"reporting", "reporting", "reporting"}) {
		t.Errorf("the listener saw connections %v, want reporting for the begin, the query, and the commit", names)
	}
}

func TestWhereComparisonShorthands(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts := db.Table("dbtest_posts").On(conn).OrderBy("votes")
		for _, tc := range []struct {
			name  string
			query *db.Query
			want  []string
		}{
			{"WhereEq", posts.WhereEq("votes", 12), []string{"Hello"}},
			{"WhereNe", posts.WhereNe("votes", 12), []string{"Popular", "Draft"}},
			{"WhereGt", posts.WhereGt("votes", 99), []string{"Draft"}},
			{"WhereGe", posts.WhereGe("votes", 99), []string{"Popular", "Draft"}},
			{"WhereLt", posts.WhereLt("votes", 99), []string{"Hello"}},
			{"WhereLe", posts.WhereLe("votes", 99), []string{"Hello", "Popular"}},
			{"OrWhereEq", posts.WhereEq("votes", 12).OrWhereEq("votes", 500), []string{"Hello", "Draft"}},
			{"OrWhereGt", posts.WhereLt("votes", 20).OrWhereGt("votes", 200), []string{"Hello", "Draft"}},
			{"OrWhereGe", posts.WhereLe("votes", 12).OrWhereGe("votes", 500), []string{"Hello", "Draft"}},
			{"OrWhereLt", posts.WhereEq("votes", 500).OrWhereLt("votes", 20), []string{"Hello", "Draft"}},
			{"OrWhereLe", posts.WhereEq("votes", 500).OrWhereLe("votes", 12), []string{"Hello", "Draft"}},
			{"OrWhereNe", posts.WhereEq("votes", 12).OrWhereNe("title", "Popular"), []string{"Hello", "Draft"}},
		} {
			if got := titles(t, tc.query); !slices.Equal(got, tc.want) {
				t.Errorf("%s returned %v, want %v", tc.name, got, tc.want)
			}
		}
	})
}

func TestSometimesValuesAreUnwrappedAndOmittedInDBWrites(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)

		changed, err := posts.WhereEq("title", "Hello").Update(ctx, db.Values{
			"title": validation.Sometimes[string]{},
			"votes": validation.Sometimes[int]{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if changed != 0 {
			t.Fatalf("empty update changed %d rows, want 0", changed)
		}

		_, err = posts.WhereEq("title", "Hello").Update(ctx, db.Values{
			"title": validation.Sometimes[string]{Value: "Updated", Present: true},
			"votes": validation.Sometimes[int]{Value: 999, Present: false},
		})
		if err != nil {
			t.Fatal(err)
		}

		votes, err := posts.WhereEq("title", "Updated").Value[int](ctx, "votes")
		if err != nil {
			t.Fatal(err)
		}
		if votes != 12 {
			t.Errorf("votes = %d, want 12 (absent Sometimes should not have written)", votes)
		}

		err = posts.Insert(ctx, db.Values{
			"user_id": 1,
			"title":   validation.Sometimes[string]{Value: "Inserted", Present: true},
			"votes":   validation.Sometimes[int]{Value: 7, Present: true},
			"body":    validation.Sometimes[string]{Present: false},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := posts.WhereEq("title", "Inserted").Value[int](ctx, "votes"); err != nil || got != 7 {
			t.Errorf("inserted row votes = %d (%v), want 7", got, err)
		}
	})
}

func TestLockedAggregatesLockTheRowsTheyRead(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		published := func(q *db.DB) *db.Query {
			return db.Table("dbtest_posts").On(q).WhereNotNull("published_at")
		}
		assertLocked := func(t *testing.T, label string) {
			t.Helper()
			if conn.Dialect() == db.SQLite {
				return
			}
			other, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Rollback(ctx)
			if _, err := published(other).LockForUpdate().NoWait().Count(ctx); db.FailureOf(err) != db.LockTimeout {
				t.Errorf("%s: competing NoWait Count returned %v, want LockTimeout", label, err)
			}
		}

		// Each aggregate runs in its own transaction so its lock is tested on its own.
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if count, err := published(tx).LockForUpdate().Count(ctx); err != nil || count != 2 {
			t.Errorf("LockForUpdate Count = (%d, %v), want 2", count, err)
		}
		assertLocked(t, "Count")
		_ = tx.Rollback(ctx)

		tx, err = conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if maxVotes, err := published(tx).LockForUpdate().Max[*int64](ctx, "votes"); err != nil || maxVotes == nil || *maxVotes != 99 {
			t.Errorf("LockForUpdate Max = (%v, %v), want 99", maxVotes, err)
		}
		assertLocked(t, "Max")
		_ = tx.Rollback(ctx)

		tx, err = conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if distinctVotes, err := published(tx).LockForUpdate().CountDistinct(ctx, "votes"); err != nil || distinctVotes != 2 {
			t.Errorf("LockForUpdate CountDistinct = (%d, %v), want 2", distinctVotes, err)
		}
		assertLocked(t, "CountDistinct")
		_ = tx.Rollback(ctx)

		tx, err = conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sumVotes, err := published(tx).SharedLock().Sum[int64](ctx, "votes"); err != nil || sumVotes != 111 {
			t.Errorf("SharedLock Sum = (%d, %v), want 111", sumVotes, err)
		}
		if conn.Dialect() != db.SQLite {
			other, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A shared lock allows another shared lock without waiting.
			if count, err := published(other).SharedLock().Count(ctx); err != nil || count != 2 {
				t.Errorf("competing SharedLock Count = (%d, %v), want 2", count, err)
			}
			if _, err := published(other).LockForUpdate().NoWait().Count(ctx); db.FailureOf(err) != db.LockTimeout {
				t.Errorf("SharedLock Sum: competing LockForUpdate returned %v, want LockTimeout", err)
			}
			_ = other.Rollback(ctx)
		}
		_ = tx.Rollback(ctx)

		// Prior Select projections must not change what a plain locked aggregate reads.
		tx, err = conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if maxVotes, err := published(tx).Select("id").LockForUpdate().Max[*int64](ctx, "votes"); err != nil || maxVotes == nil || *maxVotes != 99 {
			t.Errorf("Select(id) LockForUpdate Max = (%v, %v), want 99", maxVotes, err)
		}
		if maxVotes, err := published(tx).Select("id as votes").LockForUpdate().Max[*int64](ctx, "votes"); err != nil || maxVotes == nil || *maxVotes != 99 {
			t.Errorf("Select(id as votes) LockForUpdate Max = (%v, %v), want 99", maxVotes, err)
		}
		if count, err := published(tx).SelectRaw("sum(votes) as total").LockForUpdate().Count(ctx); err != nil || count != 2 {
			t.Errorf("SelectRaw(sum) LockForUpdate Count = (%d, %v), want 2", count, err)
		}
	})
}

func TestLockedAggregatesKeepTheLockOnDerivedQueries(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		// Limited locked count locks only the limited rows.
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if count, err := db.Table("dbtest_posts").On(tx).OrderBy("id").Limit(2).LockForUpdate().Count(ctx); err != nil || count != 2 {
			t.Errorf("limited LockForUpdate Count = (%d, %v), want 2", count, err)
		}
		if conn.Dialect() != db.SQLite {
			other, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if count, err := db.Table("dbtest_posts").On(other).WhereEq("id", 3).LockForUpdate().NoWait().Count(ctx); err != nil || count != 1 {
				t.Errorf("row 3 past the limit returned (%d, %v), want 1", count, err)
			}
			if _, err := db.Table("dbtest_posts").On(other).WhereEq("id", 1).LockForUpdate().NoWait().Count(ctx); db.FailureOf(err) != db.LockTimeout {
				t.Errorf("row 1 should be locked by limited Count, got %v", err)
			}
			_ = other.Rollback(ctx)
		}
		_ = tx.Rollback(ctx)

		grouped := func(q *db.DB) *db.Query { return db.Table("dbtest_posts").On(q).GroupBy("user_id").LockForUpdate() }
		distinct := func(q *db.DB) *db.Query {
			return db.Table("dbtest_posts").On(q).Select("user_id").Distinct().SharedLock()
		}
		having := func(q *db.DB) *db.Query {
			return db.Table("dbtest_posts").On(q).SelectRaw("sum(votes) as total").Having("sum(votes)", ">", 100).LockForUpdate()
		}

		if conn.Dialect() == db.Postgres {
			// PostgreSQL rejects row locks with GROUP BY, DISTINCT, and HAVING, just as on Get.
			for name, q := range map[string]*db.Query{
				"grouped":  grouped(conn),
				"distinct": distinct(conn),
				"having":   having(conn),
			} {
				if _, err := q.Count(ctx); err == nil {
					t.Errorf("%s locked Count succeeded on PostgreSQL, want an error", name)
				}
			}
		} else {
			for _, tc := range []struct {
				name  string
				query func(*db.DB) *db.Query
				want  int
			}{
				{"grouped", grouped, 1},
				{"distinct", distinct, 1},
				{"having", having, 1},
			} {
				tx, err := conn.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := tc.query(tx).Count(ctx); err != nil || got != tc.want {
					t.Errorf("%s locked Count = (%d, %v), want %d", tc.name, got, err, tc.want)
				}
				if conn.Dialect() != db.SQLite {
					other, err := conn.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.Table("dbtest_posts").On(other).WhereEq("id", 1).LockForUpdate().NoWait().Count(ctx); db.FailureOf(err) != db.LockTimeout {
						t.Errorf("%s locked Count did not lock row 1: %v", tc.name, err)
					}
					_ = other.Rollback(ctx)
				}
				_ = tx.Rollback(ctx)
			}
		}

		// Union queries can't lock rows on any dialect, including SQLite.
		a := db.Table("dbtest_posts").On(conn).Select("id").WhereLt("votes", 50)
		b := db.Table("dbtest_posts").On(conn).Select("id").WhereGt("votes", 100)
		if _, err := a.Union(b).LockForUpdate().Count(ctx); err == nil || !strings.Contains(err.Error(), "can't lock its rows") {
			t.Errorf("locked union Count returned %v, want union lock error", err)
		}
	})
}
