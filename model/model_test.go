package model_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/event"
	"go.laravel.com/internal/scope"
	"go.laravel.com/model"
	"go.laravel.com/validation"
)

type Post struct {
	ID          int64
	Title       string
	Slug        string
	Body        *string
	Votes       int64
	Status      string `db:",default"`
	PublishedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   *time.Time
}

func (Post) TableName() string { return "modeltest_posts" }

// each runs test on SQLite in memory, and on PostgreSQL, MySQL, and
// MariaDB's dialect when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are
// set. The MariaDB run uses the MySQL server. Each run starts with three
// posts: Hello (12 votes), Popular (99), and Draft (500, unpublished).
func each(t *testing.T, test func(t *testing.T, conn *db.DB)) {
	t.Helper()
	eachWithListener(t, func(t *testing.T, conn *db.DB, _ func(fn func() error) ([]string, error)) {
		test(t, conn)
	})
}

func eachWithListener(t *testing.T, test func(t *testing.T, conn *db.DB, capture func(fn func() error) ([]string, error))) {
	t.Helper()

	mysqlURL := os.Getenv("LARAVEL_TEST_MYSQL_URL")
	urls := []struct{ name, url string }{
		{"sqlite", "sqlite::memory:"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", mysqlURL},
		{"mariadb", strings.Replace(mysqlURL, "mysql://", "mariadb://", 1)},
	}

	for _, u := range urls {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}

			var recorded []string
			recording := false
			conn, err := db.Open(db.Config{
				URL: u.url,
				Listener: func(_ context.Context, q db.ExecutedQuery) {
					if recording {
						recorded = append(recorded, strings.ToLower(q.SQL))
					}
				},
			}, postgres.Driver, mysql.Driver, sqlite.Driver)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			id, timestamp := dialectColumns(conn)
			for _, statement := range []string{
				"drop table if exists modeltest_posts",
				"create table modeltest_posts (id " + id + ", title varchar(255) not null, slug varchar(255) not null unique, body text null, votes integer not null default 0, status varchar(20) not null default 'draft', published_at " + timestamp + " null, created_at " + timestamp + " null, updated_at " + timestamp + " null)",
				"drop table if exists modeltest_follows",
				"create table modeltest_follows (id " + id + ", user_id integer not null, followed_id integer not null, created_at " + timestamp + " null, unique (user_id, followed_id))",
				"drop table if exists modeltest_tickets",
				"create table modeltest_tickets (id " + id + ", priority integer not null default 3)",
			} {
				if _, err := conn.Exec(conn.Context(t.Context()), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}

			for _, post := range []Post{
				{Title: "Hello", Slug: "hello", Votes: 12, PublishedAt: &published},
				{Title: "Popular", Slug: "popular", Votes: 99, PublishedAt: &published},
				{Title: "Draft", Slug: "draft", Votes: 500},
			} {
				if err := model.Create(conn.Context(t.Context()), &post); err != nil {
					t.Fatal(err)
				}
			}

			capture := func(fn func() error) ([]string, error) {
				recorded = nil
				recording = true
				err := fn()
				recording = false
				return slices.Clone(recorded), err
			}

			test(t, conn, capture)
		})
	}
}

func dialectColumns(conn *db.DB) (id, timestamp string) {
	switch conn.Dialect() {
	case db.Postgres:
		return "bigserial primary key", "timestamp(6)"
	case db.MySQL, db.MariaDB:
		return "bigint unsigned auto_increment primary key", "datetime(6)"
	default:
		return "integer primary key autoincrement", "datetime"
	}
}

var published = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

func Published(q *model.Builder[Post]) *model.Builder[Post] {
	return q.WhereNotNull("published_at")
}

func titles(posts []Post) []string {
	out := make([]string, len(posts))
	for i, post := range posts {
		out[i] = post.Title
	}

	return out
}

func find(t *testing.T, conn *db.DB, slug string) Post {
	t.Helper()

	post, err := model.Query[Post]().Where("slug", "=", slug).First(conn.Context(t.Context()))
	if err != nil {
		t.Fatal(err)
	}

	return post
}

func TestQueriesReturnModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		posts, err := model.Query[Post]().Scope(Published).OrderByDesc("votes").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Popular", "Hello"}, titles(posts)); diff != "" {
			t.Errorf("published posts differ (-want +got):\n%s", diff)
		}
		if !posts[0].PublishedAt.Equal(published) || posts[0].Votes != 99 || posts[0].Status != "draft" {
			t.Errorf("the popular post read as %+v", posts[0])
		}

		grouped, err := model.Query[Post]().
			Where("votes", ">", 50).
			WhereGroup(func(q *model.Builder[Post]) *model.Builder[Post] {
				return q.WhereNull("published_at").OrWhere("title", "=", "Popular")
			}).
			OrderBy("title").
			Pluck[string](ctx, "title")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Draft", "Popular"}, grouped); diff != "" {
			t.Errorf("grouped titles differ (-want +got):\n%s", diff)
		}

		first, err := model.Query[Post]().Latest("votes").First(ctx)
		if err != nil || first.Title != "Draft" {
			t.Errorf("First returned %q (%v), want Draft", first.Title, err)
		}

		count, err := model.Query[Post]().Where("votes", ">=", 99).Count(ctx)
		if err != nil || count != 2 {
			t.Errorf("counted %d (%v), want 2", count, err)
		}

		var lazy []string
		for post, err := range model.Query[Post]().Where("votes", "<", 100).LazyByID(ctx, 1) {
			if err != nil {
				t.Fatal(err)
			}
			lazy = append(lazy, post.Title)
		}
		if diff := cmp.Diff([]string{"Hello", "Popular"}, lazy); diff != "" {
			t.Errorf("lazy titles differ (-want +got):\n%s", diff)
		}

		none, err := model.Query[Post]().Where("votes", ">", 1000).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if encoded, _ := json.Marshal(none); string(encoded) != "[]" {
			t.Errorf("no posts encoded as %s, want []", encoded)
		}
	})
}

func TestModelQueriesHaveTheQueryBuildersClauses(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if _, err := db.Table("modeltest_posts").On(conn).Where("title", "=", "Popular").Update(ctx, db.Values{"published_at": published.AddDate(-1, 0, 0)}); err != nil {
			t.Fatal(err)
		}

		for name, test := range map[string]struct {
			query *model.Builder[Post]
			want  []string
		}{
			"WhereContainsIf": {model.Query[Post]().WhereContainsIf(true, "title", "OPU").WhereContainsIf(false, "title", "Hello"), []string{"Popular"}},
			"WhereEqIf":       {model.Query[Post]().WhereEqIf(true, "votes", 12).WhereEqIf(false, "votes", 0), []string{"Hello"}},
			"WhereYear":       {model.Query[Post]().WhereYear("published_at", "=", 2026), []string{"Hello"}},
			"WhereMonth":      {model.Query[Post]().WhereMonth("published_at", "=", 11), []string{"Hello", "Popular"}},
			"WhereDay":        {model.Query[Post]().WhereDay("published_at", "<>", 11), []string{"Hello", "Popular"}},
			"WhereDate":       {model.Query[Post]().WhereDate("published_at", "<", "2026-01-01"), []string{"Popular"}},
			"WhereTime":       {model.Query[Post]().WhereTime("published_at", "=", "12:00:00"), []string{"Hello", "Popular"}},
			"Union": {
				model.Query[Post]().Where("votes", ">", 400).Union(model.Query[Post]().Where("title", "=", "Hello")).OrderBy("title"),
				[]string{"Draft", "Hello"},
			},
			"UnionAll": {
				model.Query[Post]().Where("votes", ">", 400).UnionAll(model.Query[Post]().Where("votes", ">", 400)),
				[]string{"Draft", "Draft"},
			},
			"LimitPer": {
				model.Query[Post]().OrderByDesc("votes").Limit(1).LimitPer("status"),
				[]string{"Draft"},
			},
			"Distinct": {
				model.Query[Post]().Join("modeltest_posts as others", "others.votes", ">=", "votes").Distinct().OrderBy("title"),
				[]string{"Draft", "Hello", "Popular"},
			},
			"WherePast":         {model.Query[Post]().WherePast("published_at"), []string{"Hello", "Popular"}},
			"WhereLike":         {model.Query[Post]().WhereLike("title", "%o%", false), []string{"Hello", "Popular"}},
			"OrWhereLike":       {model.Query[Post]().WhereLike("title", "hel%", false).OrWhereLike("title", "dra%", false).OrderBy("title"), []string{"Draft", "Hello"}},
			"OrWhereNotLike":    {model.Query[Post]().WhereLike("title", "hel%", false).OrWhereNotLike("title", "%o%", false).OrderBy("title"), []string{"Draft", "Hello"}},
			"ForPage":           {model.Query[Post]().OrderBy("votes").ForPage(2, 1), []string{"Popular"}},
			"WithoutLimit":      {model.Query[Post]().OrderBy("votes").Offset(1).Limit(0).WithoutLimit(), []string{"Draft", "Popular"}},
			"Reorder":           {model.Query[Post]().OrderBy("title").Reorder().OrderByDesc("votes").Limit(1), []string{"Draft"}},
			"WhereDistinctFrom": {model.Query[Post]().WhereDistinctFrom("published_at", nil), []string{"Hello", "Popular"}},
			"WhereExists": {
				model.Query[Post]().WhereExists(db.Table("modeltest_posts as others").WhereColumn("others.votes", ">", "modeltest_posts.votes")),
				[]string{"Hello", "Popular"},
			},
			"InOrderOf": {
				model.Query[Post]().InOrderOf("title", "Popular", "Draft", "Hello"),
				[]string{"Popular", "Draft", "Hello"},
			},
			"OrderByNullsFirst": {
				model.Query[Post]().OrderByNullsFirst("published_at", db.Desc),
				[]string{"Draft", "Hello", "Popular"},
			},
			"OrderByNullsLast": {
				model.Query[Post]().OrderByNullsLast("published_at", db.Asc),
				[]string{"Popular", "Hello", "Draft"},
			},
			"GroupBy": {
				model.Query[Post]().
					Join("modeltest_posts as others", "others.votes", ">=", "votes").
					GroupBy("id", "title", "slug", "body", "votes", "status", "published_at", "created_at", "updated_at").
					HavingRaw("count(*) >= ?", 2).
					OrderBy("title"),
				[]string{"Hello", "Popular"},
			},
		} {
			t.Run(name, func(t *testing.T) {
				posts, err := test.query.Get(ctx)
				if err != nil {
					t.Fatal(err)
				}
				got := titles(posts)
				if !slices.Contains([]string{"Union", "Distinct", "GroupBy", "InOrderOf", "OrderByNullsFirst", "OrderByNullsLast"}, name) {
					slices.Sort(got)
				}
				if diff := cmp.Diff(test.want, got); diff != "" {
					t.Errorf("titles differ (-want +got):\n%s", diff)
				}
			})
		}
	})
}

func TestModelQueriesAggregateAColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := model.Query[Post]()

		if sum, err := posts.Sum[int64](ctx, "votes"); err != nil || sum != 611 {
			t.Errorf("the sum is %d (%v), want 611", sum, err)
		}
		if sum, err := posts.Where("votes", ">", 1000).Sum[int64](ctx, "votes"); err != nil || sum != 0 {
			t.Errorf("the sum of no posts is %d (%v), want 0", sum, err)
		}
		if avg, err := posts.Scope(Published).Avg[float64](ctx, "votes"); err != nil || avg != 55.5 {
			t.Errorf("the average is %v (%v), want 55.5", avg, err)
		}
		if avg, err := posts.Where("votes", ">", 1000).Avg[*float64](ctx, "votes"); err != nil || avg != nil {
			t.Errorf("the average of no posts is %v (%v), want nil", avg, err)
		}
		if lowest, err := posts.Min[int64](ctx, "votes"); err != nil || lowest != 12 {
			t.Errorf("the smallest is %d (%v), want 12", lowest, err)
		}
		if highest, err := posts.Scope(Published).Max[int64](ctx, "votes"); err != nil || highest != 99 {
			t.Errorf("the largest published is %d (%v), want 99", highest, err)
		}
		if latest, err := posts.Max[*time.Time](ctx, "published_at"); err != nil || latest == nil || !latest.Equal(published) {
			t.Errorf("the latest publication is %v (%v), want %v", latest, err, published)
		}
		if title, err := posts.Latest("votes").Value[string](ctx, "title"); err != nil || title != "Draft" {
			t.Errorf("the most-voted title is %q (%v), want Draft", title, err)
		}
		if _, err := posts.Where("votes", ">", 1000).Value[string](ctx, "title"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the value of no post returned %v, want a not-found error", err)
		}
		if statuses, err := posts.CountDistinct(ctx, "status"); err != nil || statuses != 1 {
			t.Errorf("the posts have %d statuses (%v), want 1", statuses, err)
		}
	})
}

func TestModelQueryClausesCheckAndQualifyTheirColumns(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "postgres://127.0.0.1:1/laravel"}, postgres.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := conn.Context(t.Context())
	search := db.FullText{Columns: []string{"title", "body"}, Terms: "laravel"}

	for name, test := range map[string]struct {
		query *model.Builder[Post]
		want  string
	}{
		"WhereJSONContains":      {model.Query[Post]().WhereJSONContains("body->tags", "go"), `"modeltest_posts"."body"`},
		"WhereJSONLength":        {model.Query[Post]().WhereJSONLength("body->tags", ">", 1), `jsonb_array_length(("modeltest_posts"."body"::jsonb->'tags')) > $1`},
		"WhereJSONDoesntContain": {model.Query[Post]().WhereJSONDoesntContain("body", "go"), `"modeltest_posts"."body"`},
		"OrderByJSONPath":        {model.Query[Post]().OrderBy("body->rank"), `order by ("modeltest_posts"."body"::jsonb->'rank') asc`},
		"WhereFullText":          {model.Query[Post]().WhereFullText(search).OrderByRelevance(search), `"modeltest_posts"."title"`},
		"OrderByVectorDistance":  {model.Query[Post]().OrderByVectorDistance("body", db.Vector{1, 0}), `"modeltest_posts"."body"`},
		"GroupBy":                {model.Query[Post]().GroupBy("id"), `group by "modeltest_posts"."id"`},
	} {
		t.Run(name, func(t *testing.T) {
			sql, _, err := test.query.ToSQL(ctx)
			if !strings.Contains(sql, test.want) {
				t.Errorf("the query is %s (%v), want it to contain %s", sql, err, test.want)
			}
		})
	}

	want := `model: Post has no column "titel": its columns are id, title, slug, body, votes, status, published_at, created_at, updated_at`
	for name, use := range map[string]func(){
		"WhereJSONContains": func() { model.Query[Post]().WhereJSONContains("titel->tags", "go") },
		"WhereFullText":     func() { model.Query[Post]().WhereFullText(db.FullText{Columns: []string{"titel"}}) },
		"WhereDate":         func() { model.Query[Post]().WhereDate("titel", "=", "2026-01-01") },
		"LimitPer":          func() { model.Query[Post]().LimitPer("titel") },
		"GroupBy":           func() { model.Query[Post]().GroupBy("id", "titel") },
		"WhereVector":       func() { model.Query[Post]().WhereVectorSimilarTo("titel", db.Vector{1}, 0.5) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); got != want {
					t.Errorf("panicked with %q, want %q", got, want)
				}
			}()
			use()
		})
	}
}

func TestMissingAndAmbiguousModelsAreErrors(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		_, err := model.Query[Post]().Where("votes", ">", 1000).First(ctx)
		if notFound, ok := errors.AsType[*db.NotFoundError](err); !ok || notFound.StatusCode() != 404 {
			t.Errorf("First without a match returned %v, want a NotFoundError", err)
		}

		sole, err := model.Query[Post]().Where("votes", "=", 99).Sole(ctx)
		if err != nil || sole.Title != "Popular" {
			t.Errorf("Sole returned %q (%v), want Popular", sole.Title, err)
		}
		if _, err := model.Query[Post]().Scope(Published).Sole(ctx); !errors.As(err, new(*db.MultipleRowsError)) {
			t.Errorf("Sole with two matches returned %v, want a MultipleRowsError", err)
		}
	})
}

func TestFindParsesTheKeyToTheIDFieldsType(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		popular := find(t, conn, "popular")

		post, err := model.Find[Post](ctx, fmt.Sprint(popular.ID))
		if err != nil || post.Title != "Popular" {
			t.Errorf("Find returned %q (%v), want Popular", post.Title, err)
		}
		post, err = model.Find[Post](ctx, popular.ID)
		if err != nil || post.Title != "Popular" {
			t.Errorf("Find with an int64 returned %q (%v), want Popular", post.Title, err)
		}

		// PostgreSQL rejects a string that isn't a number for a bigint
		// column, so these would be server errors without parsing.
		for _, key := range []string{"hello", "1.5", "99999999999999999999", "", "1000"} {
			_, err := model.Find[Post](ctx, key)
			if notFound, ok := errors.AsType[*db.NotFoundError](err); !ok || notFound.Table != "modeltest_posts" {
				t.Errorf("Find(%q) returned %v, want a NotFoundError for modeltest_posts", key, err)
			}
		}
	})
}

type Code string

func (c *Code) UnmarshalText(text []byte) error {
	if len(text) != 4 {
		return errors.New("a code has four characters")
	}
	*c = Code(strings.ToUpper(string(text)))

	return nil
}

type Coupon struct {
	ID    Code
	Title string
}

func (Coupon) TableName() string { return "modeltest_coupons" }

func TestFindParsesKeysThatUnmarshalText(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "sqlite::memory:"}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(conn.Context(t.Context()), "create table modeltest_coupons (id varchar(4) primary key, title varchar(255))"); err != nil {
		t.Fatal(err)
	}

	coupon := Coupon{ID: "SAVE", Title: "Save 10%"}
	if err := model.Create(conn.Context(t.Context()), &coupon); err != nil {
		t.Fatal(err)
	}

	found, err := model.Find[Coupon](conn.Context(t.Context()), "save")
	if err != nil || found != coupon {
		t.Errorf("Find returned %+v (%v), want %+v", found, err, coupon)
	}
	if _, err := model.Find[Coupon](conn.Context(t.Context()), "savings"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("Find with a key that doesn't unmarshal returned %v, want a NotFoundError", err)
	}
}

func TestCreateReadsBackTheKeyTimestampsAndDefaults(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		before := time.Now().UTC().Truncate(time.Microsecond)

		post := Post{Title: "New", Slug: "new"}
		if err := model.Create(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if post.ID <= find(t, conn, "draft").ID {
			t.Errorf("the new post's ID is %d, want one after the others", post.ID)
		}
		if post.Status != "draft" {
			t.Errorf("Status is %q, want the column's default, draft", post.Status)
		}
		if post.CreatedAt.Before(before) || post.UpdatedAt == nil || !post.UpdatedAt.Equal(post.CreatedAt) {
			t.Errorf("the timestamps are %v and %v, want both at %v or later", post.CreatedAt, post.UpdatedAt, before)
		}
		if diff := cmp.Diff(post, find(t, conn, "new")); diff != "" {
			t.Errorf("the created post differs from its row (-created +row):\n%s", diff)
		}

		// A default field that's set, and a timestamp that's set, are kept.
		imported := Post{Title: "Imported", Slug: "imported", Status: "published", CreatedAt: published}
		if err := model.Create(ctx, &imported); err != nil {
			t.Fatal(err)
		}
		row := find(t, conn, "imported")
		if row.Status != "published" || !row.CreatedAt.Equal(published) || row.UpdatedAt.Before(before) {
			t.Errorf("the imported post's row is %+v", row)
		}
	})
}

type Ticket struct {
	ID       int64
	Priority int64 `db:",default"`
}

func (Ticket) TableName() string { return "modeltest_tickets" }

func TestCreateWithEveryColumnDefaultedInsertsTheDefaults(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		var ticket Ticket
		if err := model.Create(conn.Context(t.Context()), &ticket); err != nil {
			t.Fatal(err)
		}
		if ticket.ID == 0 || ticket.Priority != 3 {
			t.Errorf("the created ticket is %+v, want an ID and the default priority, 3", ticket)
		}
	})
}

func TestUpdateWritesTheNamedColumnsAndReadsThemBack(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		post := find(t, conn, "hello")
		body := "not saved"
		post.Body = &body

		if err := model.Update(ctx, &post, db.Values{"title": "Hi", "votes": db.Raw("votes + ?", 2)}); err != nil {
			t.Fatal(err)
		}
		if post.Title != "Hi" || post.Votes != 14 || post.Body != &body {
			t.Errorf("after Update the post is %+v, want title Hi, 14 votes, and its unsaved body", post)
		}
		if post.UpdatedAt == nil || !post.UpdatedAt.After(post.CreatedAt.Add(-time.Second)) {
			t.Errorf("UpdatedAt is %v, want it set", post.UpdatedAt)
		}

		if err := model.Refresh(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if post.Title != "Hi" || post.Votes != 14 || post.Body != nil {
			t.Errorf("after Refresh the post is %+v, want title Hi, 14 votes, and no body", post)
		}
	})
}

func TestUpdateWritesOnlyTheColumnsThatChange(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		var heard []string
		ctx := listening(conn.Context(t.Context()), &heard)
		post := find(t, conn, "hello")
		elsewhere := published.In(time.FixedZone("UTC-5", -5*60*60))

		if err := model.Update(ctx, &post, db.Values{"title": "Hello", "votes": 12, "published_at": elsewhere, "body": nil}); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &post, db.Values{"title": "Hello", "votes": 13}); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"updated Hello: votes 12→13"}, heard); diff != "" {
			t.Errorf("heard (-want +got):\n%s", diff)
		}

		// A locked story's Updating hook fails, but an update that changes
		// nothing doesn't run it.
		story := Story{Title: "Locked"}
		if err := model.Create(ctx, &story); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &story, db.Values{"status": "locked"}); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &story, db.Values{"title": "Locked", "status": "locked"}); err != nil {
			t.Errorf("an update of a locked story that changes nothing returned %v", err)
		}
	})
}

func TestIncrementAddsInTheDatabase(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		post := find(t, conn, "hello")
		stale := post

		if err := model.Increment(ctx, &post, "votes", 5); err != nil {
			t.Fatal(err)
		}
		if err := model.Decrement(ctx, &stale, "votes", 2); err != nil {
			t.Fatal(err)
		}
		if post.Votes != 17 || stale.Votes != 15 || stale.UpdatedAt == nil {
			t.Errorf("the posts hold %d and %d votes (updated %v), want 17 and 15, and updated_at set", post.Votes, stale.Votes, stale.UpdatedAt)
		}

		changed, err := model.Query[Post]().Scope(Published).Increment(ctx, "votes", 10)
		if err != nil || changed != 2 {
			t.Fatalf("Increment changed %d rows (%v), want 2", changed, err)
		}
		if _, err := model.Query[Post]().Where("slug", "=", "draft").Decrement(ctx, "votes", 100); err != nil {
			t.Fatal(err)
		}
		votes, err := model.Query[Post]().OrderBy("id").Pluck[int64](ctx, "votes")
		if diff := cmp.Diff([]int64{25, 109, 400}, votes); err != nil || diff != "" {
			t.Errorf("votes differ (%v) (-want +got):\n%s", err, diff)
		}
		if refreshed := find(t, conn, "draft"); refreshed.UpdatedAt == nil {
			t.Error("a query's Decrement left updated_at unset")
		}
	})
}

// TestWritesReadTheirRowsBackFromTheWriter gives the connection a read
// replica whose tables are empty, as a replica that lags the writer is.
// PostgreSQL and SQLite return written rows, so only MySQL and MariaDB
// read them back.
func TestWritesReadTheirRowsBackFromTheWriter(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		if conn.Dialect() != db.MySQL && conn.Dialect() != db.MariaDB {
			t.Skip("the database returns written rows")
		}
		writer, err := url.Parse(os.Getenv("LARAVEL_TEST_MYSQL_URL"))
		if err != nil {
			t.Fatal(err)
		}
		writer.Scheme = conn.Dialect().String()
		replica := *writer
		replica.Path = "/modeltest_replica"
		ctx := t.Context()
		if _, err := conn.Exec(ctx, "create database if not exists modeltest_replica"); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"modeltest_posts", "modeltest_tickets"} {
			for _, statement := range []string{
				"drop table if exists modeltest_replica." + table,
				"create table modeltest_replica." + table + " like " + table,
			} {
				if _, err := conn.Exec(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
		}

		replicated, err := db.Open(db.Config{URL: writer.String(), ReadHosts: []string{replica.String()}}, mysql.Driver)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replicated.Close() })
		ctx = replicated.Context(ctx)

		post := Post{Title: "Fresh", Slug: "fresh"}
		if err := model.Create(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if post.ID == 0 || post.Status != "draft" {
			t.Errorf("the created post is %+v, want an ID and the default status", post)
		}
		if err := model.Update(ctx, &post, db.Values{"title": "Edited"}); err != nil || post.Title != "Edited" {
			t.Errorf("Update left the title %q (%v), want Edited", post.Title, err)
		}
		if err := model.Increment(ctx, &post, "votes", 3); err != nil || post.Votes != 3 {
			t.Errorf("Increment left %d votes (%v), want 3", post.Votes, err)
		}
		post.Status = "published"
		if err := model.Save(ctx, &post); err != nil || post.Status != "published" || post.UpdatedAt == nil {
			t.Errorf("after Save the post is %+v (%v), want it published and updated_at set", post, err)
		}

		var ticket Ticket
		if err := model.Create(ctx, &ticket); err != nil || ticket.ID == 0 || ticket.Priority != 3 {
			t.Errorf("the created ticket is %+v (%v), want an ID and the default priority, 3", ticket, err)
		}
	})
}

func TestIsComparesTheModelsKeys(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		hello, again, draft := find(t, conn, "hello"), find(t, conn, "hello"), find(t, conn, "draft")
		again.Title = "Changed"

		for name, test := range map[string]struct {
			a, b *Post
			want bool
		}{
			"the same row":          {&hello, &again, true},
			"another row":           {&hello, &draft, false},
			"a model without an ID": {&Post{}, &Post{}, false},
			"nil":                   {&hello, nil, false},
		} {
			if got := model.Is(test.a, test.b); got != test.want {
				t.Errorf("Is for %s returned %v, want %v", name, got, test.want)
			}
		}
	})
}

func TestReplicateCopiesTheColumnsIntoANewModel(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		original := find(t, conn, "hello")

		copied := model.Replicate(original)
		if copied.ID != 0 || !copied.CreatedAt.IsZero() || copied.UpdatedAt != nil || copied.Title != "Hello" || copied.Votes != 12 {
			t.Errorf("the copy is %+v, want Hello's columns without its ID and timestamps", copied)
		}
		copied.Slug = "hello-again"
		if err := model.Create(ctx, &copied); err != nil {
			t.Fatal(err)
		}
		if copied.ID == original.ID || original.ID == 0 || !copied.PublishedAt.Equal(published) {
			t.Errorf("the copy is %+v and the original %+v, want two rows with Hello's publication", copied, original)
		}
	})

	keyed := KeyedTicket{Key: &Key{ID: 7}, Priority: 1}
	if copied := model.Replicate(keyed); copied.Key.ID != 0 || keyed.Key.ID != 7 {
		t.Errorf("the copy's ID is %d and the original's %d, want 0 and 7", copied.Key.ID, keyed.Key.ID)
	}
}

type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

type Order struct {
	ID       int64 `json:"id"`
	Total    Money `json:"total" db:",embed"`
	Refunded Money `json:"refunded" db:"refund,embed"`
}

func (Order) TableName() string { return "modeltest_orders" }

func TestEmbeddedValuesSpanSeveralColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		for _, statement := range []string{
			"drop table if exists modeltest_orders",
			"create table modeltest_orders (id integer primary key, total_amount integer not null, total_currency varchar(3) not null, refund_amount integer not null, refund_currency varchar(3) not null)",
		} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		usd := func(amount int64) Money { return Money{amount, "USD"} }

		order := Order{ID: 1, Total: usd(1500), Refunded: usd(0)}
		if err := model.Create(ctx, &order); err != nil {
			t.Fatal(err)
		}
		if err := model.Create(ctx, &Order{ID: 2, Total: Money{1500, "EUR"}, Refunded: usd(0)}); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &order, db.Values{"refund": usd(500)}); err != nil {
			t.Fatal(err)
		}
		if want := (Order{ID: 1, Total: usd(1500), Refunded: usd(500)}); order != want {
			t.Errorf("the updated order is %+v, want %+v", order, want)
		}

		found, err := model.Query[Order]().Where("total", "=", usd(1500)).Sole(ctx)
		if err != nil || found != order {
			t.Errorf("the order with a total of 15 dollars is %+v (%v), want %+v", found, err, order)
		}
		euros, err := model.Query[Order]().Where("total_currency", "=", "EUR").OrWhere("refund", "=", usd(500)).OrderBy("id").Pluck[int64](ctx, "id")
		if diff := cmp.Diff([]int64{1, 2}, euros); err != nil || diff != "" {
			t.Errorf("orders in euros or refunded 5 dollars differ (%v) (-want +got):\n%s", err, diff)
		}
		if _, err := model.Query[Order]().Where("id", "=", 2).Update(ctx, db.Values{"refund": Money{100, "EUR"}}); err != nil {
			t.Fatal(err)
		}

		rows, err := db.Table("modeltest_orders").On(conn).OrderBy("id").Get[Order](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := []Order{order, {ID: 2, Total: Money{1500, "EUR"}, Refunded: Money{100, "EUR"}}}; !slices.Equal(rows, want) {
			t.Errorf("the rows read as %+v, want %+v", rows, want)
		}
		if encoded, _ := json.Marshal(order); string(encoded) != `{"id":1,"total":{"amount":1500,"currency":"USD"},"refunded":{"amount":500,"currency":"USD"}}` {
			t.Errorf("the order encoded as %s", encoded)
		}
	})

	for name, test := range map[string]struct {
		use  func()
		want string
	}{
		"an operator other than =": {
			func() { model.Query[Order]().Where("total", ">", Money{}) },
			"model: Order's total spans several columns, so a condition on it compares with =, not >: compare one of its columns, such as total_amount",
		},
		"a value of another type": {
			func() { model.Query[Order]().Where("total", "=", 1500) },
			"model: Order's total is a model_test.Money, which spans the columns total_*, but it was given a int",
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); got != test.want {
					t.Errorf("panicked with %q, want %q", got, test.want)
				}
			}()
			test.use()
		})
	}
}

func TestSaveWritesEveryColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		post := find(t, conn, "draft")
		created := post.CreatedAt
		post.Title = "Final"
		post.PublishedAt = &published
		post.CreatedAt = time.Time{}
		stale := published.Add(-24 * time.Hour)
		post.UpdatedAt = &stale

		if err := model.Save(ctx, &post); err != nil {
			t.Fatal(err)
		}
		row := find(t, conn, "draft")
		if row.Title != "Final" || !row.PublishedAt.Equal(published) || !row.CreatedAt.Equal(created) || !row.UpdatedAt.After(stale) {
			t.Errorf("after Save the row is %+v", row)
		}
		if diff := cmp.Diff(row, post); diff != "" {
			t.Errorf("the saved post differs from its row (-row +saved):\n%s", diff)
		}

		unsaved := Post{Title: "Unsaved", Slug: "unsaved"}
		if err := model.Save(ctx, &unsaved); err == nil || !strings.Contains(err.Error(), "model.Create") {
			t.Errorf("Save of a post without an ID returned %v, want an error that says to create it", err)
		}
	})
}

func TestDeletedModelsAreNotFound(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		post := find(t, conn, "hello")

		if err := model.Delete(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if exists, _ := model.Query[Post]().Where("slug", "=", "hello").Exists(ctx); exists {
			t.Error("the deleted post still exists")
		}

		for name, err := range map[string]error{
			"Delete":  model.Delete(ctx, &post),
			"Update":  model.Update(ctx, &post, db.Values{"title": "Gone"}),
			"Save":    model.Save(ctx, &post),
			"Refresh": model.Refresh(ctx, &post),
		} {
			if !errors.As(err, new(*db.NotFoundError)) {
				t.Errorf("%s of a deleted post returned %v, want a NotFoundError", name, err)
			}
		}
	})
}

func TestQueryWritesSetUpdatedAt(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		published := model.Query[Post]().Scope(Published)

		changed, err := published.On(conn).Update(t.Context(), db.Values{"status": "published"})
		if err != nil || changed != 2 {
			t.Fatalf("Update changed %d rows (%v), want 2", changed, err)
		}
		statuses, err := model.Query[Post]().OrderBy("id").Pluck[string](ctx, "status")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"published", "published", "draft"}, statuses); diff != "" {
			t.Errorf("statuses differ (-want +got):\n%s", diff)
		}

		deleted, err := published.Delete(ctx)
		if err != nil || deleted != 2 {
			t.Errorf("Delete deleted %d rows (%v), want 2", deleted, err)
		}
	})
}

func TestFirstOrCreateFindsOrCreates(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		existing, found, err := model.FirstOrCreate[Post](ctx, db.Values{"slug": "hello"}, db.Values{"title": "Ignored"})
		if err != nil || existing.Title != "Hello" || found {
			t.Errorf("FirstOrCreate found %q, created %v (%v), want Hello, not created", existing.Title, found, err)
		}

		created, isNew, err := model.FirstOrCreate[Post](ctx, db.Values{"slug": "fresh"}, db.Values{"title": "Fresh"})
		if err != nil {
			t.Fatal(err)
		}
		if !isNew {
			t.Error("FirstOrCreate reported created false for a new post")
		}
		if created.ID == 0 || created.Title != "Fresh" || created.Status != "draft" || created.CreatedAt.IsZero() {
			t.Errorf("FirstOrCreate created %+v", created)
		}
		if diff := cmp.Diff(find(t, conn, "fresh"), created); diff != "" {
			t.Errorf("the created post differs from its row (-row +created):\n%s", diff)
		}

		updated, isNew, err := model.UpdateOrCreate[Post](ctx, db.Values{"slug": "fresh"}, db.Values{"title": "Updated"})
		if err != nil || isNew || updated.ID != created.ID || updated.Title != "Updated" || find(t, conn, "fresh").Title != "Updated" {
			t.Errorf("UpdateOrCreate returned %+v (%v), want the fresh post with the title Updated", updated, err)
		}

		for _, empty := range []db.Values{nil, {}} {
			if _, _, err := model.FirstOrCreate[Post](ctx, empty, db.Values{"title": "Unfiltered"}); err == nil {
				t.Errorf("FirstOrCreate(%#v) succeeded, want an error", empty)
			}
			if _, _, err := model.UpdateOrCreate[Post](ctx, empty, db.Values{"title": "Overwritten"}); err == nil {
				t.Errorf("UpdateOrCreate(%#v) succeeded, want an error", empty)
			}
		}
		if find(t, conn, "hello").Title != "Hello" || find(t, conn, "fresh").Title != "Updated" {
			t.Error("empty lookup attributes modified existing posts")
		}
	})
}

func TestFirstOrCreateKeepsTheTransactionUsableAfterAUniqueViolation(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		err := db.Transaction(ctx, func(ctx context.Context) error {
			// No post has this title, but the slug is taken.
			_, _, err := model.FirstOrCreate[Post](ctx, db.Values{"title": "Other"}, db.Values{"slug": "hello"})
			if !db.IsUniqueViolation(err) {
				t.Errorf("FirstOrCreate returned %v, want the unique violation", err)
			}

			post := Post{Title: "After", Slug: "after"}
			return model.Create(ctx, &post)
		})
		if err != nil {
			t.Fatalf("the transaction failed after the violation: %v", err)
		}
		find(t, conn, "after")
	})
}

func TestFirstOrCreateInATransactionReturnsARowAnotherRequestCommitted(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		if conn.Dialect() == db.SQLite {
			t.Skip("SQLite runs one writer at a time, so no other request commits during the transaction")
		}
		ctx := conn.Context(t.Context())

		err := db.Transaction(ctx, func(ctx context.Context) error {
			// MySQL's plain reads in a transaction see the rows as of its
			// first read.
			if _, err := model.Query[Post]().Count(ctx); err != nil {
				return err
			}
			theirs := Post{Title: "Theirs", Slug: "raced"}
			if err := model.Create(ctx, &theirs); err != nil {
				return err
			}

			post, _, err := model.FirstOrCreate[Post](ctx, db.Values{"slug": "raced"}, db.Values{"title": "Mine"})
			if err != nil || post.ID != theirs.ID || post.Title != "Theirs" {
				t.Errorf("FirstOrCreate returned %+v (%v), want the other request's post %+v", post, err, theirs)
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestFirstOrCreateAndUpdateOrCreateReadFromTheWriter(t *testing.T) {
	dir := t.TempDir()
	writerURL := "sqlite://" + filepath.Join(dir, "writer.sqlite")
	replicaURL := "sqlite://" + filepath.Join(dir, "replica.sqlite")

	writer, err := db.Open(db.Config{URL: writerURL}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	replica, err := db.Open(db.Config{URL: replicaURL}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replica.Close() })

	schema := "create table modeltest_posts (id integer primary key autoincrement, title varchar(255) not null, slug varchar(255) not null unique, body text null, votes integer not null default 0, status varchar(20) not null default 'draft', published_at datetime null, created_at datetime null, updated_at datetime null)"
	for _, conn := range []*db.DB{writer, replica} {
		if _, err := conn.Exec(t.Context(), schema); err != nil {
			t.Fatal(err)
		}
	}

	writerCtx := writer.Context(t.Context())
	replicaCtx := replica.Context(t.Context())

	// Row present on both with stale replica values.
	if err := model.Create(writerCtx, &Post{Title: "Primary", Slug: "stale", Status: "published"}); err != nil {
		t.Fatal(err)
	}
	if err := model.Create(replicaCtx, &Post{Title: "Replica", Slug: "stale", Status: "draft"}); err != nil {
		t.Fatal(err)
	}
	// Rows present only on the writer, simulating replication lag.
	if err := model.Create(writerCtx, &Post{Title: "WriterOnly", Slug: "writer-only", Status: "draft"}); err != nil {
		t.Fatal(err)
	}
	if err := model.Create(writerCtx, &Post{Title: "UpdateOnly", Slug: "update-only", Status: "draft"}); err != nil {
		t.Fatal(err)
	}

	replicated, err := db.Open(db.Config{URL: writerURL, ReadHosts: []string{replicaURL}}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replicated.Close() })

	freshRequest := func() context.Context {
		return db.TrackWrites(replicated.Context(t.Context()))
	}

	// Confirm ordinary reads hit the replica before any write.
	if got, err := model.Query[Post]().Where("slug", "=", "stale").First(freshRequest()); err != nil || got.Title != "Replica" {
		t.Fatalf("plain read returned %+v (%v), want the replica's stale row", got, err)
	}

	// FirstOrCreate reads the writer's current row rather than the replica's stale copy.
	found, created, err := model.FirstOrCreate[Post](freshRequest(), db.Values{"slug": "stale"}, db.Values{"title": "Ignored"})
	if err != nil || created || found.Title != "Primary" || found.Status != "published" {
		t.Fatalf("FirstOrCreate(stale) = (%+v, %v, %v), want writer's Primary/published row, created=false", found, created, err)
	}

	// FirstOrCreate finds a writer-only row on a non-unique column without inserting a duplicate.
	found, created, err = model.FirstOrCreate[Post](freshRequest(), db.Values{"title": "WriterOnly"}, db.Values{"slug": "duplicate"})
	if err != nil || created || found.Slug != "writer-only" {
		t.Fatalf("FirstOrCreate(WriterOnly) = (%+v, %v, %v), want writer-only, created=false", found, created, err)
	}
	if count, err := model.Query[Post]().Where("title", "=", "WriterOnly").Count(writerCtx); err != nil || count != 1 {
		t.Fatalf("WriterOnly count on writer = (%d, %v), want 1", count, err)
	}

	// UpdateOrCreate loads the writer's row so Update's dirty check does not skip
	// reverting a column back to the value the lagging replica still holds.
	updated, created, err := model.UpdateOrCreate[Post](freshRequest(), db.Values{"slug": "stale"}, db.Values{"status": "draft"})
	if err != nil || created || updated.Title != "Primary" || updated.Status != "draft" {
		t.Fatalf("UpdateOrCreate(stale) = (%+v, %v, %v), want Primary/draft, created=false", updated, created, err)
	}
	if onWriter := find(t, writer, "stale"); onWriter.Status != "draft" {
		t.Fatalf("writer row after UpdateOrCreate(stale) has status %q, want draft", onWriter.Status)
	}

	// UpdateOrCreate updates a writer-only row instead of inserting a duplicate.
	updated, created, err = model.UpdateOrCreate[Post](freshRequest(), db.Values{"title": "UpdateOnly"}, db.Values{"slug": "update-only-new", "status": "published"})
	if err != nil || created || updated.Slug != "update-only-new" || updated.Status != "published" {
		t.Fatalf("UpdateOrCreate(UpdateOnly) = (%+v, %v, %v), want update-only-new/published, created=false", updated, created, err)
	}
	if count, err := model.Query[Post]().Where("title", "=", "UpdateOnly").Count(writerCtx); err != nil || count != 1 {
		t.Fatalf("UpdateOnly count on writer = (%d, %v), want 1", count, err)
	}

	// Inside a transaction on a replicated connection, both stay on the active
	// transaction and roll back cleanly.
	rollback := errors.New("rollback")
	err = db.Transaction(freshRequest(), func(ctx context.Context) error {
		inTx := Post{Title: "InTx", Slug: "in-tx", Status: "published"}
		if err := model.Create(ctx, &inTx); err != nil {
			return err
		}
		got, created, err := model.FirstOrCreate[Post](ctx, db.Values{"slug": "in-tx"}, db.Values{"title": "Ignored"})
		if err != nil || created || got.ID != inTx.ID || got.Title != "InTx" {
			t.Fatalf("in-tx FirstOrCreate = (%+v, %v, %v), want %+v, created=false", got, created, err, inTx)
		}
		got, created, err = model.UpdateOrCreate[Post](ctx, db.Values{"slug": "in-tx"}, db.Values{"status": "draft"})
		if err != nil || created || got.Status != "draft" {
			t.Fatalf("in-tx UpdateOrCreate = (%+v, %v, %v), want draft, created=false", got, created, err)
		}
		_, created, err = model.FirstOrCreate[Post](ctx, db.Values{"slug": "tx-created"}, db.Values{"title": "TxCreated"})
		if err != nil || !created {
			t.Fatalf("in-tx FirstOrCreate(new) = (created=%v, err=%v), want created=true", created, err)
		}

		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("Transaction returned %v, want rollback", err)
	}
	for _, slug := range []string{"in-tx", "tx-created"} {
		if exists, err := model.Query[Post]().Where("slug", "=", slug).Exists(writerCtx); err != nil || exists {
			t.Fatalf("slug %q exists on writer after rollback: (%v, %v), want false", slug, exists, err)
		}
	}
}

type Follow struct {
	ID         int64
	UserID     int64
	FollowedID int64
	CreatedAt  time.Time
}

func (Follow) TableName() string { return "modeltest_follows" }

func TestUpsertWithNothingToUpdateKeepsTheRow(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		for _, follow := range []Follow{{UserID: 1, FollowedID: 2, CreatedAt: published}, {UserID: 1, FollowedID: 2}} {
			if _, err := model.Upsert(ctx, []Follow{follow}, []string{"user_id", "followed_id"}); err != nil {
				t.Fatal(err)
			}
		}

		follows, err := model.Query[Follow]().Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(follows) != 1 || !follows[0].CreatedAt.Equal(published) {
			t.Errorf("the follows are %+v, want one created at %v", follows, published)
		}
	})
}

func TestUpsertInsertsAndUpdatesByUniqueColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		hello := find(t, conn, "hello")

		_, err := model.Upsert(ctx, []Post{
			{Title: "Hello again", Slug: "hello", Votes: 1},
			{Title: "Brand new", Slug: "brand-new", Votes: 2},
		}, []string{"slug"}, "title")
		if err != nil {
			t.Fatal(err)
		}

		row := find(t, conn, "hello")
		if row.ID != hello.ID || row.Title != "Hello again" || row.Votes != 12 || !row.CreatedAt.Equal(hello.CreatedAt) {
			t.Errorf("the upserted row is %+v, want the new title and its other columns kept", row)
		}
		inserted := find(t, conn, "brand-new")
		if inserted.Title != "Brand new" || inserted.Votes != 2 || inserted.Status != "draft" || inserted.CreatedAt.IsZero() {
			t.Errorf("the inserted row is %+v", inserted)
		}

		// Without update columns, every column but the ID and created_at is
		// updated.
		_, err = model.Upsert(ctx, []Post{{Title: "Hello", Slug: "hello", Votes: 3, CreatedAt: published}}, []string{"slug"})
		if err != nil {
			t.Fatal(err)
		}
		row = find(t, conn, "hello")
		if row.ID != hello.ID || row.Title != "Hello" || row.Votes != 3 || !row.CreatedAt.Equal(hello.CreatedAt) {
			t.Errorf("the row upserted without update columns is %+v, want 3 votes and its created_at kept", row)
		}
	})
}

type BlogPost struct{ ID int64 }

type Category struct{ ID int64 }

type Person struct{ ID int64 }

type Address struct{ ID int64 }

type HTTPLog struct{ ID int64 }

type Fish struct{ ID int64 }

func TestTablesAreTheTypesPluralSnakeCaseName(t *testing.T) {
	ctx := db.Unavailable(nil).Context(t.Context())
	for want, query := range map[string]interface {
		ToSQL(context.Context) (string, []any, error)
	}{
		"blog_posts":      model.Query[BlogPost](),
		"categories":      model.Query[Category](),
		"people":          model.Query[Person](),
		"addresses":       model.Query[Address](),
		"http_logs":       model.Query[HTTPLog](),
		"fish":            model.Query[Fish](),
		"modeltest_posts": model.Query[Post](),
	} {
		sql, _, err := query.ToSQL(ctx)
		if err != nil || !strings.Contains(sql, ` from "`+want+`"`) {
			t.Errorf("the query is %s (%v), want one on %s", sql, err, want)
		}
	}
}

// Misspelled reads modeltest_posts with a field whose column doesn't exist.
type Misspelled struct {
	ID          int64
	Title       string
	PublishedOn *time.Time
}

func (Misspelled) TableName() string { return "modeltest_posts" }

func TestAFieldWithoutAColumnIsAnError(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		if _, err := model.Query[Misspelled]().OrderBy("id").Get(ctx); err == nil || !strings.Contains(err.Error(), "published_on") {
			t.Errorf("Get returned %v, want an error naming published_on", err)
		}
		if _, err := model.Find[Misspelled](ctx, "999999"); err == nil || errors.Is(err, sql.ErrNoRows) || !strings.Contains(err.Error(), "published_on") {
			t.Errorf("Find of a missing row returned %v, want an error naming published_on", err)
		}
	})
}

func TestUnknownColumnsPanicWithTheModelsColumns(t *testing.T) {
	conn := db.Unavailable(nil)
	want := `model: Post has no column "titel": its columns are id, title, slug, body, votes, status, published_at, created_at, updated_at`

	for name, use := range map[string]func(){
		"Where":   func() { model.Query[Post]().Where("titel", "=", "Hello") },
		"OrderBy": func() { model.Query[Post]().OrderBy("modeltest_posts.titel") },
		"Group": func() {
			model.Query[Post]().WhereGroup(func(q *model.Builder[Post]) *model.Builder[Post] { return q.WhereNull("titel") })
		},
		"Update": func() { _ = model.Update(conn.Context(t.Context()), &Post{ID: 1}, db.Values{"titel": "Hello"}) },
		"Upsert": func() { _, _ = model.Upsert(conn.Context(t.Context()), []Post{}, []string{"titel"}) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); got != want {
					t.Errorf("panicked with %q, want %q", got, want)
				}
			}()
			use()
		})
	}

	// Another table's columns aren't the model's to check.
	sql, _, err := model.Query[Post]().Join("users", "users.id", "=", "votes").Where("users.name", "=", "Taylor").ToSQL(db.Unavailable(nil).Context(t.Context()))
	wantSQL := `select "modeltest_posts"."id", "modeltest_posts"."title", "modeltest_posts"."slug", "modeltest_posts"."body", "modeltest_posts"."votes", "modeltest_posts"."status", "modeltest_posts"."published_at", "modeltest_posts"."created_at", "modeltest_posts"."updated_at" from "modeltest_posts" inner join "users" on "users"."id" = "modeltest_posts"."votes" where "users"."name" = ?`
	if err != nil || sql != wantSQL {
		t.Errorf("the join is %s (%v), want %s", sql, err, wantSQL)
	}
}

type Key struct {
	ID int64
}

type KeyedTicket struct {
	*Key
	Priority int64
}

func (KeyedTicket) TableName() string { return "modeltest_tickets" }

func TestModelsWriteFieldsUnderANilEmbeddedPointer(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		ticket := KeyedTicket{Priority: 1}
		if err := model.Create(ctx, &ticket); err != nil {
			t.Fatal(err)
		}
		if ticket.Key == nil || ticket.ID == 0 {
			t.Fatalf("the created ticket's key is %v, want the ID the database assigned", ticket.Key)
		}

		if _, err := model.Upsert(ctx, []KeyedTicket{{Priority: 2}}, []string{"id"}, "priority"); err != nil {
			t.Fatal(err)
		}
		count, err := model.Query[KeyedTicket]().Count(ctx)
		if err != nil || count != 2 {
			t.Errorf("Count returned %d, %v, want 2 tickets", count, err)
		}
	})
}

// Story is a post with hooks: its slug tracks its title, a locked one
// can't change or be deleted, and each create records a ticket in the
// same transaction.
type Story struct {
	ID        int64
	Title     string
	Slug      string
	Status    string `db:",default"`
	CreatedAt time.Time
	UpdatedAt *time.Time
}

func (Story) TableName() string { return "modeltest_posts" }

var errLocked = errors.New("the story is locked")

func (a *Story) Creating(ctx context.Context) error {
	if a.Title == "" {
		return errors.New("a story needs a title")
	}
	a.Slug = strings.ToLower(strings.ReplaceAll(a.Title, " ", "-"))

	return db.Table("modeltest_tickets").Insert(ctx, db.Values{"priority": len(a.Title)})
}

func (a *Story) Updating(_ context.Context, values db.Values) error {
	if a.Status == "locked" {
		return errLocked
	}
	if title, ok := values["title"].(string); ok {
		values["slug"] = strings.ToLower(strings.ReplaceAll(title, " ", "-"))
	}

	return nil
}

func (a *Story) Deleting(context.Context) error {
	if a.Status == "locked" {
		return errLocked
	}

	return nil
}

func TestHooksRunInTheWritesTransaction(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		tickets := func() int {
			t.Helper()
			n, err := db.Table("modeltest_tickets").On(conn).Count(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}

		story := Story{Title: "Laravel for Go"}
		if err := model.Create(ctx, &story); err != nil {
			t.Fatal(err)
		}
		if stored := find(t, conn, "laravel-for-go"); stored.ID != story.ID || story.Slug != "laravel-for-go" || tickets() != 1 {
			t.Errorf("Create stored %+v and %d tickets, want the slug set from the title and 1 ticket", stored, tickets())
		}

		// The slug is taken, so the insert fails, and the hook's ticket rolls
		// back with it. A hook's own error stops the insert.
		if err := model.Create(ctx, &Story{Title: "Laravel for Go"}); !db.IsUniqueViolation(err) || tickets() != 1 {
			t.Errorf("a second create returned %v with %d tickets, want a unique violation and 1 ticket", err, tickets())
		}
		if err := model.Create(ctx, &Story{}); err == nil || err.Error() != "a story needs a title" {
			t.Errorf("a create without a title returned %v", err)
		}

		// Update and Save write the slug the hook adds.
		if err := model.Update(ctx, &story, db.Values{"title": "Hooks in Go"}); err != nil || story.Slug != "hooks-in-go" {
			t.Errorf("Update left the slug %q (%v), want hooks-in-go", story.Slug, err)
		}
		story.Title = "Saved Hooks"
		if err := model.Save(ctx, &story); err != nil || find(t, conn, "saved-hooks").Title != "Saved Hooks" {
			t.Errorf("Save returned %v, want the slug saved-hooks", err)
		}

		// FirstOrCreate runs Creating on the row it inserts, and UpdateOrCreate
		// runs Updating on the row it finds.
		created, _, err := model.FirstOrCreate[Story](ctx, db.Values{"title": "Found Or Made"}, nil)
		if err != nil || created.Slug != "found-or-made" || tickets() != 2 {
			t.Errorf("FirstOrCreate made %+v (%v) with %d tickets, want the slug found-or-made and 2 tickets", created, err, tickets())
		}
		updated, _, err := model.UpdateOrCreate[Story](ctx, db.Values{"slug": "found-or-made"}, db.Values{"title": "Remade"})
		if err != nil || updated.Slug != "remade" {
			t.Errorf("UpdateOrCreate made %+v (%v), want the slug remade", updated, err)
		}

		// A locked story can't change or be deleted.
		if err := model.Update(ctx, &story, db.Values{"status": "locked"}); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &story, db.Values{"title": "Changed"}); !errors.Is(err, errLocked) || find(t, conn, "saved-hooks").Title != "Saved Hooks" {
			t.Errorf("updating a locked story returned %v", err)
		}
		if err := model.Delete(ctx, &story); !errors.Is(err, errLocked) {
			t.Errorf("deleting a locked story returned %v", err)
		}
		story.Status = "draft"
		if err := model.Delete(ctx, &story); err != nil {
			t.Errorf("deleting an unlocked story returned %v", err)
		}
	})
}

// listening returns ctx with listeners that record each model event of a
// Post, as "created Hello", "updated Hello: title Hello→Hi", or
// "deleted Hello".
func listening(ctx context.Context, heard *[]string) context.Context {
	return withEvents(ctx, []event.Listener{
		event.Listen(func(_ context.Context, e model.Created[Post]) error {
			*heard = append(*heard, "created "+e.Model.Title)
			return nil
		}),
		event.Listen(func(_ context.Context, e model.Updated[Post]) error {
			heardUpdate := "updated " + e.Model.Title + ":"
			for _, change := range e.Changes {
				if change.Column != "updated_at" {
					heardUpdate += fmt.Sprintf(" %s %v→%v", change.Column, change.Old, change.New)
				}
			}
			*heard = append(*heard, heardUpdate)
			return nil
		}),
		event.Listen(func(_ context.Context, e model.Deleted[Post]) error {
			*heard = append(*heard, "deleted "+e.Model.Title)
			return nil
		}),
	})
}

// eventsApp is an application with nothing but an event dispatcher, which
// model writes dispatch their events to.
type eventsApp struct{ events *event.Dispatcher }

func (a eventsApp) Events() *event.Dispatcher { return a.events }

// withEvents returns ctx with an application whose dispatcher runs
// listeners.
func withEvents(ctx context.Context, listeners []event.Listener) context.Context {
	return scope.With(ctx, eventsApp{event.New(listeners)})
}

func TestWritesOfOneModelDispatchModelEvents(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		var heard []string
		ctx = listening(ctx, &heard)

		post := Post{Title: "Events", Slug: "events"}
		if err := model.Create(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if err := model.Update(ctx, &post, db.Values{"title": "Listeners", "votes": 0}); err != nil {
			t.Fatal(err)
		}
		post.Votes = 7
		if err := model.Save(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if err := model.Delete(ctx, &post); err != nil {
			t.Fatal(err)
		}
		if _, _, err := model.FirstOrCreate[Post](ctx, db.Values{"slug": "hello"}, db.Values{"title": "Not created"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := model.UpdateOrCreate[Post](ctx, db.Values{"slug": "new"}, db.Values{"title": "New"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := model.UpdateOrCreate[Post](ctx, db.Values{"slug": "new"}, db.Values{"title": "Renamed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Table("modeltest_posts").On(conn).Where("slug", "=", "hello").Update(ctx, db.Values{"votes": 1}); err != nil {
			t.Fatal(err)
		}
		quiet := Post{Title: "Quiet", Slug: "quiet"}
		if err := model.Create(event.Muted(ctx), &quiet); err != nil {
			t.Fatal(err)
		}

		want := []string{
			"created Events",
			"updated Listeners: title Events→Listeners",
			"updated Listeners: votes 0→7",
			"deleted Listeners",
			"created New",
			"updated Renamed: title New→Renamed",
		}
		if diff := cmp.Diff(want, heard); diff != "" {
			t.Errorf("heard (-want +got):\n%s", diff)
		}
	})
}

func TestModelEventsWaitForTheTransactionToCommit(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		var heard []string
		ctx = withEvents(ctx, []event.Listener{
			event.Listen(func(_ context.Context, e model.Created[Post]) error {
				heard = append(heard, "created "+e.Model.Title)
				return nil
			}),
			event.ListenAtDispatch(func(ctx context.Context, e model.Created[Post]) error {
				heard = append(heard, "reserved "+e.Model.Title)
				return db.Table("modeltest_tickets").Insert(ctx, db.Values{"priority": 1})
			}),
		})
		failed := errors.New("failed")

		err := db.Transaction(ctx, func(ctx context.Context) error {
			if err := model.Create(ctx, &Post{Title: "Committed", Slug: "committed"}); err != nil {
				return err
			}
			if diff := cmp.Diff([]string{"reserved Committed"}, heard); diff != "" {
				t.Errorf("before the commit, heard (-want +got):\n%s", diff)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Transaction(ctx, func(ctx context.Context) error {
			if err := model.Create(ctx, &Post{Title: "Rolled back", Slug: "rolled-back"}); err != nil {
				return err
			}
			return failed
		})

		want := []string{"reserved Committed", "created Committed", "reserved Rolled back"}
		if diff := cmp.Diff(want, heard); diff != "" {
			t.Errorf("heard (-want +got):\n%s", diff)
		}
		tickets, err := db.Table("modeltest_tickets").On(conn).Count(ctx)
		if err != nil || tickets != 1 {
			t.Errorf("found %d tickets (%v), want the rolled-back listener's write rolled back", tickets, err)
		}
	})
}

func TestCreateManyCreatesEveryModelOrNone(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		var heard []string
		ctx = listening(ctx, &heard)

		posts := []Post{{Title: "One", Slug: "one"}, {Title: "Two", Slug: "two", Status: "published"}}
		if err := model.CreateMany(ctx, posts); err != nil {
			t.Fatal(err)
		}
		if posts[0].ID == 0 || posts[1].ID <= posts[0].ID || posts[0].Status != "draft" || posts[1].Status != "published" || posts[0].CreatedAt.IsZero() {
			t.Errorf("CreateMany left the posts %+v, want each with its ID, timestamps, and stored status", posts)
		}
		if diff := cmp.Diff([]string{"created One", "created Two"}, heard); diff != "" {
			t.Errorf("CreateMany's events differ (-want +got):\n%s", diff)
		}

		// hello's slug is taken, so the second insert fails and the first
		// rolls back with it.
		heard = nil
		failing := []Post{{Title: "Three", Slug: "three"}, {Title: "Hello again", Slug: "hello"}}
		if err := model.CreateMany(ctx, failing); !db.IsUniqueViolation(err) {
			t.Fatalf("CreateMany with a taken slug returned %v, want a unique violation", err)
		}
		if exists, err := model.Query[Post]().Where("slug", "=", "three").Exists(ctx); err != nil || exists {
			t.Errorf("after a failed CreateMany, three exists: %v (%v), want it rolled back", exists, err)
		}
		if failing[0].ID != 0 || !failing[0].CreatedAt.IsZero() || len(heard) != 0 {
			t.Errorf("a failed CreateMany left %+v and heard %v, want the models unchanged and no events", failing[0], heard)
		}

		stories := []Story{{Title: "First Story"}, {Title: "Second Story"}}
		if err := model.CreateMany(ctx, stories); err != nil || stories[0].Slug != "first-story" || stories[1].Slug != "second-story" {
			t.Errorf("CreateMany of stories returned %v and %+v, want each slug set by its Creating hook", err, stories)
		}
	})

	for name, slice := range map[string][]*Post{
		"empty":     nil,
		"non-empty": {{Title: "Ptr"}},
	} {
		t.Run("pointers/"+name, func(t *testing.T) {
			defer func() {
				want := "model: a model is a struct value with an ID field, not a pointer: use model_test.Post instead of *model_test.Post"
				if got := fmt.Sprint(recover()); got != want {
					t.Errorf("panicked with %q, want %q", got, want)
				}
			}()
			_ = model.CreateMany(context.Background(), slice)
		})
	}
}

func TestModelQueriesReadBackwardsAndByCursor(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		var pages [][]string
		for posts, err := range model.Query[Post]().ChunkByIDDesc(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, titles(posts))
		}
		if diff := cmp.Diff([][]string{{"Draft", "Popular"}, {"Hello"}}, pages); diff != "" {
			t.Errorf("ChunkByIDDesc pages differ (-want +got):\n%s", diff)
		}

		var lazy []string
		for post, err := range model.Query[Post]().LazyByIDDesc(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			lazy = append(lazy, post.Title)
		}
		if diff := cmp.Diff([]string{"Draft", "Popular", "Hello"}, lazy); diff != "" {
			t.Errorf("LazyByIDDesc differs (-want +got):\n%s", diff)
		}

		var cursor []string
		for post, err := range model.Query[Post]().OrderBy("votes").Cursor(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			cursor = append(cursor, post.Title)
		}
		if diff := cmp.Diff([]string{"Hello", "Popular", "Draft"}, cursor); diff != "" {
			t.Errorf("Cursor differs (-want +got):\n%s", diff)
		}
	})
}

func TestSelectOfAUnionIsASubquery(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		either := model.Query[Post]().Scope(Published).Where("votes", "<", 50).
			Union(model.Query[Post]().Where("votes", ">", 400))

		posts, err := model.Query[Post]().WhereIn("id", either.Select("id")).OrderBy("title").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Draft", "Hello"}, titles(posts)); diff != "" {
			t.Errorf("posts in the union differ (-want +got):\n%s", diff)
		}

		slugs, err := db.Table("modeltest_posts").WhereNotIn("id", either.Select("id")).Pluck[string](ctx, "slug")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"popular"}, slugs); diff != "" {
			t.Errorf("posts outside the union differ (-want +got):\n%s", diff)
		}
	})
}

func TestAScopesConditionsStayInParentheses(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		extreme := func(q *model.Builder[Post]) *model.Builder[Post] {
			return q.Where("votes", ">", 400).OrWhere("votes", "<", 20)
		}

		for _, c := range []struct {
			name  string
			query *model.Builder[Post]
			want  []string
		}{
			{"a condition after the scope", model.Query[Post]().Scope(extreme).Scope(Published), []string{"Hello"}},
			{"a condition before the scope", model.Query[Post]().Where("votes", ">", 50).Scope(extreme), []string{"Draft"}},
			{"an or before the scope", model.Query[Post]().Where("votes", ">", 400).OrWhere("votes", "<", 20).Scope(Published), []string{"Hello"}},
		} {
			posts, err := c.query.OrderBy("title").Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(c.want, titles(posts)); diff != "" {
				t.Errorf("%s (-want +got):\n%s", c.name, diff)
			}
		}
	})
}

func TestModelWhereComparisonShorthands(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		names := func(b *model.Builder[Post]) []string {
			t.Helper()
			rows, err := b.OrderBy("votes").Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return titles(rows)
		}

		if got := names(model.Query[Post]().WhereEq("votes", 12)); !slices.Equal(got, []string{"Hello"}) {
			t.Errorf("WhereEq = %v", got)
		}
		if got := names(model.Query[Post]().WhereNe("votes", 12)); !slices.Equal(got, []string{"Popular", "Draft"}) {
			t.Errorf("WhereNe = %v", got)
		}
		if got := names(model.Query[Post]().WhereGt("votes", 99)); !slices.Equal(got, []string{"Draft"}) {
			t.Errorf("WhereGt = %v", got)
		}
		if got := names(model.Query[Post]().WhereGe("votes", 99)); !slices.Equal(got, []string{"Popular", "Draft"}) {
			t.Errorf("WhereGe = %v", got)
		}
		if got := names(model.Query[Post]().WhereLt("votes", 99)); !slices.Equal(got, []string{"Hello"}) {
			t.Errorf("WhereLt = %v", got)
		}
		if got := names(model.Query[Post]().WhereLe("votes", 99)); !slices.Equal(got, []string{"Hello", "Popular"}) {
			t.Errorf("WhereLe = %v", got)
		}
		if got := names(model.Query[Post]().WhereEq("votes", 12).OrWhereEq("votes", 500)); !slices.Equal(got, []string{"Hello", "Draft"}) {
			t.Errorf("OrWhereEq = %v", got)
		}
		if got := names(model.Query[Post]().WhereLt("votes", 20).OrWhereGt("votes", 200)); !slices.Equal(got, []string{"Hello", "Draft"}) {
			t.Errorf("OrWhereGt = %v", got)
		}
	})
}

type joinRole struct {
	Role   string
	Pinned bool
}

type PartialTag struct {
	ID   int64
	Name string
}

func (PartialTag) TableName() string { return "partial_tags" }

type partialPostTag struct {
	PartialTag
	Join joinRole `model:"join"`
}

type partialPost struct {
	ID    int64
	Title string
	Body  *string
	Votes int64
	Tags  []partialPostTag `model:"belongs_to_many,table=partial_post_tag,parent_column=post_id,related_column=tag_id"`
}

func (partialPost) TableName() string { return "partial_posts" }

func TestSometimesAndAttachModels(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "sqlite::memory:"}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := conn.Context(t.Context())

	for _, stmt := range []string{
		`create table partial_posts (id integer primary key autoincrement, title text not null, body text, votes integer not null default 0)`,
		`create table partial_tags (id integer primary key autoincrement, name text not null)`,
		`create table partial_post_tag (post_id integer not null, tag_id integer not null, role text not null default 'tag', pinned integer not null default 0)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	bio := "Original"
	post := partialPost{Title: "First", Body: &bio, Votes: 5}
	if err := model.Create(ctx, &post); err != nil {
		t.Fatal(err)
	}

	if err := model.Update(ctx, &post, db.Values{
		"title": validation.Sometimes[string]{Value: "Renamed", Present: true},
		"body":  validation.Sometimes[*string]{Present: false},
	}); err != nil {
		t.Fatal(err)
	}
	if post.Title != "Renamed" || post.Body == nil || *post.Body != "Original" {
		t.Fatalf("after partial Update: %+v", post)
	}

	if err := model.Update(ctx, &post, db.Values{
		"body": validation.Sometimes[*string]{Value: nil, Present: true},
	}); err != nil {
		t.Fatal(err)
	}
	if post.Body != nil {
		t.Fatalf("expected body to be cleared, got %q", *post.Body)
	}

	if n, err := model.Query[partialPost]().WhereEq("id", post.ID).Update(ctx, db.Values{
		"votes": validation.Sometimes[int64]{Present: false},
	}); err != nil || n != 0 {
		t.Fatalf("no-op Query.Update returned %d, %v", n, err)
	}

	goTag := PartialTag{Name: "go"}
	webTag := PartialTag{Name: "web"}
	if err := model.Create(ctx, &goTag); err != nil {
		t.Fatal(err)
	}
	if err := model.Create(ctx, &webTag); err != nil {
		t.Fatal(err)
	}

	if err := model.Attach(ctx, &post, goTag); err != nil {
		t.Fatal(err)
	}
	tags := []*PartialTag{&goTag, &webTag}
	added, err := model.AttachMissing(ctx, &post, tags...)
	if err != nil || !slices.Equal(added.Attached, tags[1:]) {
		t.Fatalf("AttachMissing = %+v, %v, want only webTag", added, err)
	}
	if err := model.UpdateJoinRow(ctx, &post, &goTag, db.Values{
		"role":   validation.Sometimes[string]{Value: "primary", Present: true},
		"pinned": validation.Sometimes[bool]{Value: true, Present: false},
	}); err != nil {
		t.Fatal(err)
	}

	if err := model.Load(ctx, &post, "tags"); err != nil {
		t.Fatal(err)
	}
	if len(post.Tags) != 2 {
		t.Fatalf("expected 2 tags, got %d", len(post.Tags))
	}
	for _, tag := range post.Tags {
		if tag.ID == goTag.ID && (tag.Join.Role != "primary" || tag.Join.Pinned) {
			t.Errorf("unexpected goTag join row: %+v", tag.Join)
		}
	}

	changes, err := model.SyncWith(ctx, &post, "tags", map[int64]db.Values{
		goTag.ID:  {"role": validation.Sometimes[string]{Present: false}},
		webTag.ID: {"pinned": validation.Sometimes[bool]{Value: true, Present: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changes.Updated, []int64{webTag.ID}) {
		t.Errorf("SyncWith Updated = %v, want [%d]", changes.Updated, webTag.ID)
	}

	removed, err := model.Detach(ctx, &post, webTag)
	if err != nil || removed != 1 {
		t.Fatalf("Detach(model) = %d, %v", removed, err)
	}
	linked, err := model.AttachMissingWith(ctx, &post, map[PartialTag]db.Values{webTag: {"role": "reader"}})
	if err != nil || !slices.Equal(linked.Attached, []PartialTag{webTag}) {
		t.Fatalf("AttachMissingWith = %+v, %v, want webTag", linked, err)
	}
}

type uuidInvoice struct {
	ID     uuid.UUID `json:"id"`
	Number string    `json:"number"`
}

func (uuidInvoice) TableName() string { return "modeltest_uuid_invoices" }

type ulidID string

type ulidOrder struct {
	ID     ulidID `json:"id" db:",ulid"`
	Number string `json:"number"`
}

func (ulidOrder) TableName() string { return "modeltest_ulid_orders" }

type uuidStringToken struct {
	ID   string `json:"id" db:",uuid"`
	Name string `json:"name"`
}

func (uuidStringToken) TableName() string { return "modeltest_uuid_tokens" }

func TestAutoGeneratedUUIDAndULIDPrimaryKeys(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		for _, table := range []struct {
			name   string
			define func(*db.Blueprint)
		}{
			{"modeltest_uuid_invoices", func(table *db.Blueprint) {
				table.UUID("id").Primary()
				table.String("number")
			}},
			{"modeltest_ulid_orders", func(table *db.Blueprint) {
				table.ULID("id").Primary()
				table.String("number")
			}},
			{"modeltest_uuid_tokens", func(table *db.Blueprint) {
				table.UUID("id").Primary()
				table.String("name")
			}},
		} {
			_ = conn.Schema().DropIfExists(ctx, table.name)
			if err := conn.Schema().Create(ctx, table.name, table.define); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), table.name) })
		}

		// uuid.UUID auto-generates a version 7 UUID on Create.
		first := uuidInvoice{Number: "INV-1"}
		if err := model.Create(ctx, &first); err != nil {
			t.Fatalf("Create(uuidInvoice) failed: %v", err)
		}
		if first.ID == uuid.Nil() || first.ID[6]>>4 != 7 {
			t.Fatalf("generated UUID = %v (version %d), want non-nil UUIDv7", first.ID, first.ID[6]>>4)
		}

		// Caller-supplied UUID is preserved.
		explicit := uuid.MustParse("019a6c1e-7b2d-7c3e-8f4a-5b6c7d8e9f01")
		kept := uuidInvoice{ID: explicit, Number: "INV-2"}
		if err := model.Create(ctx, &kept); err != nil {
			t.Fatalf("Create(explicit uuid) failed: %v", err)
		}
		if kept.ID != explicit {
			t.Errorf("explicit UUID overwritten: got %v, want %v", kept.ID, explicit)
		}

		// FirstOrCreate and InsertMany also generate UUIDv7 keys.
		found, created, err := model.FirstOrCreate[uuidInvoice](ctx, db.Values{"number": "INV-3"}, nil)
		if err != nil || !created || found.ID == uuid.Nil() || found.ID[6]>>4 != 7 {
			t.Fatalf("FirstOrCreate = (%+v, %v, %v), want created UUIDv7", found, created, err)
		}
		if err := model.InsertMany(ctx, []uuidInvoice{{Number: "INV-4"}, {Number: "INV-5"}}); err != nil {
			t.Fatalf("InsertMany(uuidInvoice) failed: %v", err)
		}
		all, err := model.Query[uuidInvoice]().OrderBy("id").Get(ctx)
		if err != nil || len(all) != 5 {
			t.Fatalf("Query(uuidInvoice) = %d rows, %v; want 5", len(all), err)
		}
		var pages [][]uuidInvoice
		for page, err := range model.Query[uuidInvoice]().ChunkByID(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, page)
		}
		if diff := cmp.Diff([][]uuidInvoice{all[:2], all[2:4], all[4:]}, pages); diff != "" {
			t.Errorf("UUID pages differ (-want +got):\n%s", diff)
		}

		// db:",ulid" auto-generates a 26-char ULID for defined string types.
		order := ulidOrder{Number: "ORD-1"}
		if err := model.Create(ctx, &order); err != nil {
			t.Fatalf("Create(ulidOrder) failed: %v", err)
		}
		if len(order.ID) != 26 {
			t.Fatalf("generated ULID = %q (len %d), want 26 chars", order.ID, len(order.ID))
		}
		if lower := strings.ToLower(string(order.ID)); string(order.ID) != lower {
			t.Fatalf("generated ULID = %q, want lowercase %q", order.ID, lower)
		}
		loaded, err := model.Find[ulidOrder](ctx, order.ID)
		if err != nil || loaded.ID != order.ID || loaded.Number != "ORD-1" {
			t.Fatalf("Find(ulidOrder) = (%+v, %v), want %+v", loaded, err, order)
		}
		if err := model.InsertMany(ctx, []ulidOrder{{Number: "ORD-2"}, {Number: "ORD-3"}}); err != nil {
			t.Fatal(err)
		}
		want, err := model.Query[ulidOrder]().OrderByDesc("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var orders []ulidOrder
		for row, err := range model.Query[ulidOrder]().LazyByIDDesc(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			orders = append(orders, row)
		}
		if diff := cmp.Diff(want, orders); diff != "" {
			t.Errorf("descending ULIDs differ (-want +got):\n%s", diff)
		}

		// db:",uuid" auto-generates a UUIDv7 string.
		token := uuidStringToken{Name: "api"}
		if err := model.Create(ctx, &token); err != nil {
			t.Fatalf("Create(uuidStringToken) failed: %v", err)
		}
		parsed, err := uuid.Parse(token.ID)
		if err != nil || parsed[6]>>4 != 7 {
			t.Fatalf("generated string UUID = %q (%v), want UUIDv7", token.ID, err)
		}
	})
}

func TestModelsKeepWorkingAfterAColumnIsAdded(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		hello := find(t, conn, "hello")

		// Warm cached prepared statements for reads, writes, unions, distinct
		// counts, default-values inserts, embedded structs, and FindAll.
		runReads := func(phase string, wantPosts int) {
			t.Helper()

			got, err := model.Find[Post](ctx, hello.ID)
			if err != nil || got.Title != "Hello" {
				t.Fatalf("%s Find = (%+v, %v), want Hello", phase, got, err)
			}
			all, err := model.Query[Post]().OrderBy("id").Get(ctx)
			if err != nil || len(all) != wantPosts {
				t.Fatalf("%s Get = (%d rows, %v), want %d", phase, len(all), err, wantPosts)
			}
			combined, err := model.Query[Post]().Where("votes", ">", 100).
				Union(model.Query[Post]().Where("slug", "=", "hello")).
				OrderBy("id").Get(ctx)
			if err != nil || len(combined) != 2 {
				t.Fatalf("%s Union = (%d rows, %v), want 2", phase, len(combined), err)
			}
			distinctCount, err := model.Query[Post]().Distinct().Count(ctx)
			if err != nil || distinctCount != wantPosts {
				t.Fatalf("%s Distinct.Count = (%d, %v), want %d", phase, distinctCount, err, wantPosts)
			}
			foundAll, err := model.FindAll(ctx, reflect.TypeFor[Post](), []any{hello.ID})
			if err != nil || foundAll.Len() != 1 {
				t.Fatalf("%s FindAll = (%d rows, %v), want 1", phase, foundAll.Len(), err)
			}
		}

		before := Post{Title: "Before", Slug: "before-alter", Votes: 10}
		if err := model.Create(ctx, &before); err != nil {
			t.Fatalf("before Create(Post): %v", err)
		}
		before.Title = "Before Saved"
		if err := model.Save(ctx, &before); err != nil {
			t.Fatalf("before Save(Post): %v", err)
		}
		if err := model.Update(ctx, &before, db.Values{"votes": int64(11)}); err != nil {
			t.Fatalf("before Update(Post): %v", err)
		}
		var ticketBefore Ticket
		if err := model.Create(ctx, &ticketBefore); err != nil {
			t.Fatalf("before Create(Ticket defaults): %v", err)
		}
		for _, statement := range []string{
			"drop table if exists modeltest_orders",
			"create table modeltest_orders (id integer primary key, total_amount integer not null, total_currency varchar(3) not null, refund_amount integer not null, refund_currency varchar(3) not null)",
		} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		orderBefore := Order{ID: 1, Total: Money{Amount: 100, Currency: "USD"}, Refunded: Money{Amount: 0, Currency: "USD"}}
		if err := model.Create(ctx, &orderBefore); err != nil {
			t.Fatalf("before Create(Order embed): %v", err)
		}
		if _, err := model.Find[Order](ctx, orderBefore.ID); err != nil {
			t.Fatalf("before Find(Order embed): %v", err)
		}
		runReads("before", 4)

		// Add columns while pooled connections hold those prepared statements,
		// as happens during a rolling deploy migration.
		for _, table := range []string{"modeltest_posts", "modeltest_tickets", "modeltest_orders"} {
			if _, err := conn.Exec(ctx, "alter table "+table+" add column extra_note varchar(255) null"); err != nil {
				t.Fatalf("alter table %s: %v", table, err)
			}
		}

		runReads("after", 4)

		after := Post{Title: "After", Slug: "after-alter", Votes: 20}
		if err := model.Create(ctx, &after); err != nil {
			t.Fatalf("after Create(Post): %v", err)
		}
		after.Title = "After Saved"
		if err := model.Save(ctx, &after); err != nil {
			t.Fatalf("after Save(Post): %v", err)
		}
		if err := model.Update(ctx, &after, db.Values{"votes": int64(21)}); err != nil {
			t.Fatalf("after Update(Post): %v", err)
		}
		var ticketAfter Ticket
		if err := model.Create(ctx, &ticketAfter); err != nil {
			t.Fatalf("after Create(Ticket defaults): %v", err)
		}
		if ticketAfter.ID == 0 || ticketAfter.Priority != 3 {
			t.Fatalf("after Create(Ticket defaults) = %+v, want ID and priority 3", ticketAfter)
		}
		orderAfter := Order{ID: 2, Total: Money{Amount: 250, Currency: "EUR"}, Refunded: Money{Amount: 50, Currency: "EUR"}}
		if err := model.Create(ctx, &orderAfter); err != nil {
			t.Fatalf("after Create(Order embed): %v", err)
		}
		gotOrder, err := model.Find[Order](ctx, orderAfter.ID)
		if err != nil || gotOrder.Total.Amount != 250 || gotOrder.Refunded.Currency != "EUR" {
			t.Fatalf("after Find(Order embed) = (%+v, %v)", gotOrder, err)
		}
	})
}

type PostStatus string

type NullablePost struct {
	ID     int64
	Title  string
	Slug   string
	Body   *string
	Votes  *int64
	Status *PostStatus
}

func (NullablePost) TableName() string { return "modeltest_posts" }

func (p *NullablePost) Creating(context.Context) error {
	p.Title = "Nullable"
	return nil
}

func TestConvertibleValuesFillPointerFields(t *testing.T) {
	eachWithListener(t, func(t *testing.T, conn *db.DB, capture func(fn func() error) ([]string, error)) {
		ctx := conn.Context(t.Context())
		votes := 42
		values := db.Values{"votes": &votes, "status": "published", "body": (*string)(nil)}

		post, created, err := model.FirstOrCreate[NullablePost](ctx, db.Values{"slug": "nullable"}, values)
		if err != nil || !created || *post.Votes != 42 || *post.Status != "published" || post.Body != nil {
			t.Fatalf("FirstOrCreate returned %+v, %v, %v, want a created post with 42 votes, published, and no body", post, created, err)
		}

		values["votes"] = 42
		queries, err := capture(func() error { return model.Update(ctx, &post, values) })
		if err != nil || len(queries) != 0 {
			t.Errorf("an update to the values the post holds ran %v, %v, want no queries", queries, err)
		}
	})
}
