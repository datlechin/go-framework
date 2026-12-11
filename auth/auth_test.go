package auth_test

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/hash"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/middleware"
	"go.laravel.com/model"
	"go.laravel.com/rate"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/urls"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type User struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Email           string     `json:"email"`
	EmailVerifiedAt *time.Time `json:"email_verified_at"`
	Password        string     `json:"-"`
	RememberToken   *string    `json:"-"`
	APIToken        *string    `json:"-"`
	IsAdmin         bool       `json:"is_admin"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (u User) AuthIdentifier() string { return fmt.Sprint(u.ID) }

func (u User) AuthPassword() string { return u.Password }

func (u User) AuthRememberToken() string {
	if u.RememberToken == nil {
		return ""
	}

	return *u.RememberToken
}

func (u User) HasVerifiedEmail() bool { return u.EmailVerifiedAt != nil }

func (u User) EmailForVerification() string { return u.Email }

func (u User) MailAddress() mail.Address {
	return mail.Address{Name: u.Name, Email: u.Email}
}

type Post struct {
	ID     int64
	UserID int64
	Draft  bool
}

func UpdatePost(post *Post) auth.Ability[User] {
	return func(_ context.Context, user *User) error {
		if user.IsAdmin || user.ID == post.UserID {
			return nil
		}

		return auth.Deny("You do not own this post.")
	}
}

func ViewPost(post *Post) auth.GuestAbility[User] {
	return func(_ context.Context, user *User) error {
		if post.Draft && (user == nil || user.ID != post.UserID) {
			return auth.DenyAsNotFound()
		}

		return nil
	}
}

func createUsers(ctx context.Context) error {
	return db.From(ctx).Schema().Create(ctx, "users", func(table *db.Blueprint) {
		table.ID()
		table.String("name")
		table.String("email").Unique()
		table.Timestamp("email_verified_at").Nullable()
		table.String("password")
		table.RememberToken()
		table.String("api_token").Nullable()
		table.Boolean("is_admin").Default(false)
		table.Timestamps()
	})
}

type login struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Remember bool   `json:"remember"`
}

func (f *login) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required),
		rule.Field(&f.Password, rule.Required),
	)
}

type changePassword struct {
	CurrentPassword string `json:"current_password"`
	Password        string `json:"password"`
}

func (changePassword) Authorize(r *web.Request) error {
	return auth.Authenticated(r)
}

func (f *changePassword) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.CurrentPassword, rule.Required, auth.CurrentPassword),
		rule.Field(&f.Password, rule.Required),
	)
}

type editPost struct {
	Title string `json:"title"`
}

func (editPost) Authorize(r *web.Request) error {
	return auth.Authorize(r, UpdatePost(&Post{UserID: 1}))
}

func (f *editPost) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Title, rule.Required))
}

func resetLinks(fake *mailtest.Fake) []string {
	var links []string
	for _, sent := range fake.Queued[auth.ResetPasswordEmail]() {
		links = append(links, sent.Mailable.URL)
	}

	return links
}

func routes() func(route *routing.Router, cfg *config.Config) {
	return func(route *routing.Router, cfg *config.Config) {
		route.Get("/login", func(*web.Request) *web.Response { return web.Text("Log in") }).Name("login")
		route.Post("/login", func(r *web.Request) *web.Response {
			form, err := r.Validate[login]()
			if err != nil {
				return web.Fail(err)
			}
			if err := auth.Attempt(r, form.Email, form.Password, form.Remember); err != nil {
				return web.Fail(err)
			}

			return auth.RedirectIntended("/dashboard")
		})
		route.Post("/login-or-register", func(r *web.Request) *web.Response {
			form, err := r.ValidateIn[login]("login")
			if err != nil {
				return web.Fail(err)
			}
			limit, key := rate.PerMinute(1), "login:"+form.Email
			if _, err := rate.Check(r, key, limit); err != nil {
				if tooMany, ok := errors.AsType[*rate.TooManyAttemptsError](err); ok {
					return web.Fail(tooMany.On("email", "Too many login attempts."))
				}
				return web.Fail(err)
			}
			if err := auth.Attempt(r, form.Email, form.Password, false); err != nil {
				if hitErr := rate.Hit(r, key, limit); hitErr != nil {
					return web.Fail(hitErr)
				}
				return web.Fail(err)
			}

			return web.Redirect("/dashboard")
		})
		route.Post("/logout", func(r *web.Request) *web.Response {
			if err := auth.Logout(r); err != nil {
				return web.Fail(err)
			}

			return web.Redirect("/")
		})
		route.Middleware(auth.RedirectIfAuthenticated{}).Get("/guests", func(*web.Request) *web.Response { return web.Text("Hello, guest") })
		route.Get("/whoami", func(r *web.Request) *web.Response {
			user := r.User[User]()
			if user == nil {
				return web.Text("guest")
			}

			return web.Text(user.Name)
		})
		route.Post("/password", func(r *web.Request) *web.Response {
			form, err := r.Validate[changePassword]()
			if err != nil {
				return web.Fail(err)
			}
			if err := auth.UpdatePassword(r, form.Password); err != nil {
				return web.Fail(err)
			}

			return web.Text("updated")
		})
		route.Post("/posts", func(r *web.Request) *web.Response {
			if _, err := r.Validate[editPost](); err != nil {
				return web.Fail(err)
			}

			return web.Text("saved")
		})
		route.Get("/posts/{owner}", func(r *web.Request) *web.Response {
			owner, _ := r.PathInt("owner")
			post := &Post{UserID: owner, Draft: r.URL.Query().Has("draft")}
			if err := auth.Authorize(r, ViewPost(post)); err != nil {
				return web.Fail(err)
			}
			canEdit, err := auth.Can(r, UpdatePost(post))
			if err != nil {
				return web.Fail(err)
			}
			if canEdit {
				return web.Text("view, edit")
			}

			return web.Text("view")
		})
		route.Post("/posts/{owner}/publish", func(r *web.Request) *web.Response {
			owner, _ := r.PathInt("owner")
			post := &Post{UserID: owner}
			if err := auth.Authorize(auth.WithUser(r, &User{ID: post.UserID}), UpdatePost(post)); err != nil {
				return web.Fail(err)
			}

			return web.Text("published")
		})
		route.Middleware(middleware.Throttle{Limit: rate.PerMinute(2)}).Get("/limited", func(*web.Request) *web.Response { return web.Text("ok") })

		route.Get("/members/login", func(*web.Request) *web.Response { return web.Text("Members, log in") })
		route.Middleware(membersOnly{}).Get("/members/library", func(*web.Request) *web.Response { return web.Text("library") })

		route.Middleware(auth.Authenticate{}).Group(func(route *routing.Router) {
			route.Get("/dashboard", func(r *web.Request) *web.Response {
				user := r.User[User]()

				return web.Text("Hello, " + user.Name)
			}).Name("dashboard")
			route.Middleware(auth.RequireVerifiedEmail{}).Get("/billing", func(*web.Request) *web.Response { return web.Text("billing") })
			route.Get("/email/verify", func(*web.Request) *web.Response { return web.Text("verify your email") }).Name("verification.notice")
			route.Get("/email/verify/{id}/{hash}", func(r *web.Request) *web.Response {
				switch _, err := auth.VerifyEmail[User](r); {
				case errors.Is(err, auth.ErrInvalidVerificationLink):
					return web.Text("This link isn't yours. Ask for a new one.").WithStatus(http.StatusForbidden)
				case err != nil:
					return web.Fail(err)
				}

				return web.Redirect("/billing")
			}).Name("verification.verify")
			route.Post("/email/verification-notification", func(r *web.Request) *web.Response {
				user := r.User[User]()
				if err := auth.SendVerificationLink(r, user); err != nil {
					return web.Fail(err)
				}

				return web.Back()
			})
		})

		route.Post("/forgot-password", func(r *web.Request) *web.Response {
			var body struct {
				Email string `json:"email"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			if err := auth.SendResetLink[User](r, body.Email); err != nil {
				return web.Fail(err)
			}

			return web.Back()
		})
		route.Post("/forgot-password/flaky", func(r *web.Request) *web.Response {
			var body struct {
				Email string `json:"email"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			err := auth.SendResetLinkWith(r, body.Email, func(ctx context.Context, user *User, link string) error {
				if user.Name == "Broken" {
					return errors.New("the mail provider is down")
				}

				return mail.To(user).Queue(ctx, auth.ResetPasswordEmail{URL: link})
			})
			if err != nil {
				return web.Fail(err)
			}

			return web.Back()
		})
		route.Get("/reset-password/{token}", func(*web.Request) *web.Response { return web.Text("reset") }).Name("password.reset")
		route.Post("/reset-password", func(r *web.Request) *web.Response {
			var body struct {
				Email    string `json:"email"`
				Token    string `json:"token"`
				Password string `json:"password"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			user, err := auth.ResetPassword[User](r, body.Email, body.Token, body.Password)
			if err != nil {
				return web.Fail(err)
			}

			return web.Text("reset " + user.Name)
		})
	}
}

func apiRoutes(route *routing.Router, cfg *config.Config) {
	tokens := auth.Via(func(r *web.Request) (*User, error) {
		token := r.BearerToken()
		if token == "" {
			return nil, nil
		}
		user, err := model.Query[User]().Where("api_token", "=", token).First(r.Context())

		return auth.Found(&user, err)
	})
	route.Middleware(tokens, middleware.Throttle{Limit: rate.PerMinute(1)}).Get("/me", func(r *web.Request) *web.Response {
		user := r.User[User]()

		return web.JSON(user)
	})
	route.Post("/validate", func(r *web.Request) *web.Response {
		var body struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := r.BindInto(&body); err != nil {
			return web.Fail(err)
		}
		user, err := auth.Validate[User](r, body.Email, body.Password)
		if err != nil {
			return web.Fail(err)
		}
		if user == nil {
			return web.Abort(http.StatusUnauthorized)
		}

		return web.Text(user.Name)
	})
	route.Middleware(tokens).Group(func(route *routing.Router) {
		route.Post("/reconfirm", func(r *web.Request) *web.Response {
			var body struct {
				Password string `json:"password"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			user, err := auth.Validate[User](r, r.User[User]().Email, body.Password)
			if err != nil {
				return web.Fail(err)
			}
			if user == nil {
				return web.Abort(http.StatusUnauthorized)
			}

			return web.Text(user.Name)
		})
		route.Post("/password/reset-link", func(r *web.Request) *web.Response {
			if err := auth.SendResetLink[User](r, r.User[User]().Email); err != nil {
				return web.Fail(err)
			}

			return web.Text("sent")
		})
		route.Post("/password/reset", func(r *web.Request) *web.Response {
			var body struct {
				Email    string `json:"email"`
				Token    string `json:"token"`
				Password string `json:"password"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			user, err := auth.ResetPassword[User](r, body.Email, body.Token, body.Password)
			if err != nil {
				return web.Fail(err)
			}

			return web.Text("reset " + user.Name)
		})
		route.Get("/email/verify/{id}/{hash}", func(r *web.Request) *web.Response {
			user, err := auth.VerifyEmail[User](r)
			if err != nil {
				return web.Fail(err)
			}

			return web.Text("verified " + user.Name)
		}).Name("api.verification.verify")
	})
}

func options() laravel.Options {
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"
	cfg.Hashing.Rounds = hash.MinRounds

	return laravel.Options{
		Config:     cfg,
		Drivers:    []db.Driver{sqlite.Driver},
		Migrations: []db.Migration{{Name: "0001_create_users_table", Run: createUsers}},
		Routes:     laravel.Routes{Web: routes(), API: apiRoutes},
		Middleware: func(m *laravel.Middleware, cfg *config.Config) {
			m.Web.Append(auth.Session[User]{})
		},
	}
}

func newClient(t *testing.T) (*laraveltest.Client, *mailtest.Fake) {
	client := laraveltest.New(t, options(), laraveltest.RefreshDatabase)

	return client, mailtest.New(client)
}

func createUser(t *testing.T, client *laraveltest.Client, name, email, password string) User {
	t.Helper()

	hashed, err := hash.Hasher{Rounds: hash.MinRounds}.Make(password)
	if err != nil {
		t.Fatal(err)
	}
	user := User{Name: name, Email: email, Password: hashed}
	if err := model.Create(client.Context(), &user); err != nil {
		t.Fatal(err)
	}

	return user
}

func TestUsersLogInAndReturnToTheirIntendedPage(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	client.Get("/dashboard").AssertRedirect("/login")
	client.GetJSON("/dashboard").AssertUnauthorized().AssertJSONPath("message", "Unauthenticated.")

	client.WithHeader("Referer", "/login").Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"wrong"}}).
		AssertRedirect("/login").
		AssertInvalidMessage("email", "These credentials do not match our records.")
	client.Get("/whoami").AssertSee("guest")

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")
	client.Get("/dashboard").AssertOK().AssertSee("Hello, Taylor")
	client.Get("/guests").AssertRedirect("/dashboard")

	client.Post("/logout", nil).AssertRedirect("/")
	client.Get("/whoami").AssertSee("guest")
	client.Get("/billing").AssertRedirect("/login")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/billing")
}

// membersOnly sends guests to the members' own login page.
type membersOnly struct{}

func (membersOnly) Handle(r *web.Request, next web.Next) *web.Response {
	if auth.Check(r) {
		return next(r)
	}
	auth.SetIntendedURL(r, r.FullURL())

	return web.Redirect("/members/login")
}

func TestMiddlewareOfYourOwnSetsTheIntendedPage(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	client.Get("/members/library").AssertRedirect("/members/login")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/members/library")
	client.Get("/members/library").AssertOK().AssertSee("library")
}

func TestALoginFormsErrorsStayInItsBag(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	wrong := url.Values{"email": {"taylor@laravel.com"}, "password": {"wrong"}}

	client.Post("/login-or-register", wrong).
		AssertInvalidMessageIn("login", "email", "These credentials do not match our records.").
		AssertValid()
	client.Post("/login-or-register", wrong).
		AssertInvalidMessageIn("login", "email", "Too many login attempts.").
		AssertValid()
}

func TestAUserWhoFailsToLoadFailsTheRequestRatherThanBecomingAGuest(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")

	if err := db.From(client.Context()).Schema().Drop(t.Context(), "users"); err != nil {
		t.Fatal(err)
	}

	client.Get("/whoami").AssertStatus(http.StatusInternalServerError).AssertDontSee("guest")
}

func TestLoggingInGivesTheSessionANewID(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	cookie := client.Get("/login").Cookie(laraveltest.Config().Session.Cookie)
	if cookie == nil {
		t.Fatal("the login page didn't start a session")
	}

	loggedIn := client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).Cookie(laraveltest.Config().Session.Cookie)

	if loggedIn == nil || loggedIn.Value == cookie.Value {
		t.Errorf("the session kept its ID across the login")
	}
}

type failingRememberUsers struct{ auth.ModelUsers[User] }

func (failingRememberUsers) UpdateRememberToken(context.Context, *User, string) error {
	return errors.New("cannot save remember token")
}

func TestRememberTokenWriteFailureLeavesTheGuestSignedOut(t *testing.T) {
	app := options()
	app.Users = []laravel.UserProvider{laravel.Users[User](failingRememberUsers{})}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).AssertStatus(http.StatusInternalServerError)
	client.Get("/whoami").AssertOK().AssertSee("guest")
}

func TestRememberedUsersLogInAgainAfterTheirSessionEnds(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	sessionCookie := laraveltest.Config().Session.Cookie

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).AssertRedirect("/dashboard")
	client.SetCookie(sessionCookie, "")
	client.Get("/whoami").AssertSee("Taylor")

	// Logging out on one device ends the remember cookie on every device.
	stolen := client.Get("/whoami").Request.Header.Get("Cookie")
	client.Post("/logout", nil)
	request := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	request.Header.Set("Cookie", rememberOnly(stolen))
	client.Do(request).AssertSee("guest").AssertCookieExpired("remember_web")
}

func rememberOnly(header string) string {
	for part := range strings.SplitSeq(header, "; ") {
		if strings.HasPrefix(part, "remember_web=") {
			return part
		}
	}

	return ""
}

func TestUpdatingThePasswordLogsOutOtherDevices(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	laptop, phone := client, client.NewBrowser()
	for _, device := range []*laraveltest.Client{laptop, phone} {
		device.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).AssertRedirect("/dashboard")
	}

	laptop.Post("/password", url.Values{"current_password": {"wrong"}, "password": {"new-secret"}}).
		AssertInvalidMessage("current_password", "The password is incorrect.")
	laptop.Post("/password", url.Values{"current_password": {"secret"}, "password": {"new-secret"}}).AssertOK()

	laptop.Get("/whoami").AssertSee("Taylor")
	phone.Get("/whoami").AssertSee("guest")
	phone.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"new-secret"}}).AssertRedirect("/dashboard")
}

func TestFormsAuthorizeBeforeTheyValidate(t *testing.T) {
	client, _ := newClient(t)
	author := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	other := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")

	client.Post("/password", url.Values{}).AssertRedirect("/login")
	client.ActingAs(&other).PostJSON("/posts", map[string]string{}).AssertForbidden().AssertJSONPath("message", "You do not own this post.")
	client.ActingAs(&author).PostJSON("/posts", map[string]string{}).AssertInvalid("title")
	client.ActingAs(&author).PostJSON("/posts", map[string]string{"title": "Hello"}).AssertOK()
}

func TestAbilitiesDecideForUsersAndGuests(t *testing.T) {
	client, _ := newClient(t)
	author := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	other := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	admin := createUser(t, client, "Admin", "admin@laravel.com", "secret")
	admin.IsAdmin = true
	ownPosts := "/posts/" + itoa(author.ID)

	client.Get(ownPosts).AssertOK().AssertSee("view")
	client.Get(ownPosts + "?draft").AssertNotFound()
	client.ActingAs(&other).Get(ownPosts + "?draft").AssertNotFound()
	client.ActingAs(&other).Get(ownPosts).AssertOK().AssertDontSee("edit")
	client.ActingAs(&author).Get(ownPosts + "?draft").AssertOK().AssertSee("view, edit")
	client.ActingAs(&admin).Get(ownPosts).AssertSee("view, edit")

	if ok, err := auth.Allows(client.Context(), nil, UpdatePost(&Post{})); ok || err != nil {
		t.Errorf("a guest may update a post (%v)", err)
	}
	failing := auth.Ability[User](func(context.Context, *User) error { return errors.New("the database is down") })
	if ok, err := auth.Allows(client.Context(), &author, failing); ok || err == nil {
		t.Errorf("a failing ability allowed the action, or its error was lost")
	}
}

func TestWithUserLogsAUserInForCodeOutsideARequest(t *testing.T) {
	// A job's or a command's context has no logged-in user, and the panic
	// says how to give it one.
	func() {
		defer func() {
			if message := fmt.Sprint(recover()); !strings.Contains(message, "auth.WithUser(ctx, &user)") {
				t.Errorf("auth.User panicked with %q, want it to name auth.WithUser", message)
			}
		}()
		auth.User[User](context.Background())
	}()

	ctx := auth.WithUser(context.Background(), &User{ID: 7, Name: "Taylor"})

	if user := auth.User[User](ctx); user == nil || user.Name != "Taylor" {
		t.Errorf("auth.User returned %v, want Taylor", user)
	}
	if !auth.Check(ctx) || auth.ID(ctx) != "7" {
		t.Errorf("auth.Check is %v and auth.ID is %q, want true and 7", auth.Check(ctx), auth.ID(ctx))
	}
	if err := auth.Authorize(ctx, UpdatePost(&Post{UserID: 7})); err != nil {
		t.Errorf("Taylor may not update her own post: %v", err)
	}
	if err := auth.Authorize(ctx, UpdatePost(&Post{UserID: 8})); err == nil {
		t.Error("Taylor may update another user's post")
	}
}

func TestWithUserLogsItsUserInInsideARequest(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	author := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")

	client.Post("/posts/"+itoa(author.ID)+"/publish", nil).AssertOK().AssertSee("published")
	client.Get("/whoami").AssertSee("Taylor")
}

func TestRequestGuardsAuthenticateAPIRequests(t *testing.T) {
	client, _ := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, user, "token-1")

	client.GetJSON("/api/me").AssertUnauthorized()
	client.ActingAs((*User)(nil)).GetJSON("/api/me").AssertUnauthorized()
	client.WithHeader("Authorization", "Bearer token-1").GetJSON("/api/me").AssertOK().AssertJSONPath("name", "Taylor")
	client.ActingAs(&User{ID: 9, Name: "Abigail"}).GetJSON("/api/me").AssertOK().AssertJSONPath("name", "Abigail")
}

func TestValidateWorksWithoutASession(t *testing.T) {
	client, _ := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, user, "token-1")

	client.PostJSON("/api/validate", map[string]string{"email": "taylor@laravel.com", "password": "secret"}).AssertOK().AssertSee("Taylor")
	client.PostJSON("/api/validate", map[string]string{"email": "taylor@laravel.com", "password": "wrong"}).AssertUnauthorized()

	api := client.WithToken("token-1")
	api.PostJSON("/api/reconfirm", map[string]string{"password": "secret"}).AssertOK().AssertSee("Taylor")
	api.PostJSON("/api/reconfirm", map[string]string{"password": "wrong"}).AssertUnauthorized()
}

func TestRequestGuardRoutesResetPasswordsAndVerifyEmails(t *testing.T) {
	client, fake := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, user, "token-1")
	api := client.WithToken("token-1")

	api.PostJSON("/api/password/reset-link", nil).AssertOK().AssertSee("sent")
	links := resetLinks(fake)
	if len(links) != 1 {
		t.Fatalf("sent %d reset links, want one", len(links))
	}
	link, _ := url.Parse(links[0])
	token := strings.TrimPrefix(link.Path, "/reset-password/")
	api.PostJSON("/api/password/reset", map[string]string{"email": "taylor@laravel.com", "token": token, "password": "new-secret"}).
		AssertOK().AssertSee("reset Taylor")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"new-secret"}}).AssertRedirect("/dashboard")

	emailHash := sha1.Sum([]byte(user.Email))
	verify, err := urls.TemporarySignedRoute(client.Context(), "api.verification.verify", time.Hour, "id", itoa(user.ID), "hash", hex.EncodeToString(emailHash[:]))
	if err != nil {
		t.Fatal(err)
	}
	api.GetJSON(verify).AssertOK().AssertSee("verified Taylor")
	client.AssertDatabaseMissing("users", db.Values{"id": user.ID, "email_verified_at": nil})
}

// activeUsers leaves out users named Suspended.
type activeUsers struct {
	auth.ModelUsers[User]
}

func (u activeUsers) Find(ctx context.Context, id string) (*User, error) {
	return active(u.ModelUsers.Find(ctx, id))
}

func (u activeUsers) FindForLogin(ctx context.Context, login string) (*User, error) {
	return active(u.ModelUsers.FindForLogin(ctx, login))
}

func (u activeUsers) FindByEmail(ctx context.Context, email string) (*User, error) {
	return active(u.ModelUsers.FindByEmail(ctx, email))
}

func active(user *User, err error) (*User, error) {
	if user != nil && user.Name == "Suspended" {
		return nil, nil
	}

	return user, err
}

func TestEveryRouteFindsUsersWithTheApplicationsUsers(t *testing.T) {
	app := options()
	app.Users = []laravel.UserProvider{laravel.Users[User](activeUsers{})}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	fake := mailtest.New(client)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	suspended := createUser(t, client, "Suspended", "suspended@laravel.com", "secret")
	giveToken(t, client, suspended, "token-2")

	client.Post("/login", url.Values{"email": {"suspended@laravel.com"}, "password": {"secret"}}).
		AssertInvalidMessage("email", "These credentials do not match our records.")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")

	client.WithToken("token-2").PostJSON("/api/password/reset-link", nil).AssertOK().AssertSee("sent")
	if links := resetLinks(fake); len(links) != 0 {
		t.Errorf("sent %d reset links to a user the application's Users leave out, want none", len(links))
	}
}

type Admin struct {
	ID    int64
	Email string
}

func (a Admin) AuthIdentifier() string { return fmt.Sprint(a.ID) }

func (a Admin) AuthPassword() string { return "" }

func (a Admin) AuthRememberToken() string { return "" }

func TestRequiringAVerifiedEmailNamesTheMethodsAUserTypeLacks(t *testing.T) {
	// Admin can log in, but has no way to report a verified email.
	req := httptest.NewRequest(http.MethodGet, "/billing", nil)
	r := web.NewRequest(req.WithContext(auth.WithUser(req.Context(), &Admin{ID: 1})))

	defer func() {
		if message := fmt.Sprint(recover()); !strings.Contains(message, "auth_test.Admin doesn't implement auth.MustVerifyEmail") {
			t.Errorf("RequireVerifiedEmail panicked with %q, want it to name auth.MustVerifyEmail", message)
		}
	}()
	auth.RequireVerifiedEmail{}.Handle(r, func(*web.Request) *web.Response { return web.Text("billing") })
}

func TestTwoUsersForOneUserTypeStopTheApplicationFromStarting(t *testing.T) {
	app := options()
	app.Users = []laravel.UserProvider{
		laravel.Users[User](activeUsers{}),
		laravel.Users[Admin](auth.ModelUsers[Admin]{}),
		laravel.Users[User](auth.ModelUsers[User]{}),
	}

	_, err := laravel.New(app)

	want := "laravel: Options.Users has two for auth_test.User, auth_test.activeUsers and auth.ModelUsers[go.laravel.com/auth_test.User]: keep one"
	if err == nil || err.Error() != want {
		t.Errorf("New returned %v, want %q", err, want)
	}
}

func TestThrottlesCountEachUserRatherThanTheirAddress(t *testing.T) {
	client, _ := newClient(t)
	taylor := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	abigail := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")

	client.ActingAs(&taylor).Get("/limited").AssertOK()
	client.ActingAs(&taylor).Get("/limited").AssertOK()
	client.ActingAs(&taylor).Get("/limited").AssertStatus(http.StatusTooManyRequests)
	client.ActingAs(&abigail).Get("/limited").AssertOK()
	client.Get("/limited").AssertOK()

	// The request guard runs first, so the API throttle counts the user.
	giveToken(t, client, taylor, "token-1")
	api := client.WithHeader("Authorization", "Bearer token-1")
	api.GetJSON("/api/me").AssertOK()
	api.WithHeader("X-Forwarded-For", "203.0.113.9").GetJSON("/api/me").AssertStatus(http.StatusTooManyRequests)
	client.ActingAs(&abigail).GetJSON("/api/me").AssertOK()
}

func TestLoggingInRehashesPasswordsWithOtherRounds(t *testing.T) {
	client, _ := newClient(t)
	old, err := hash.Hasher{Rounds: hash.MinRounds + 1}.Make("secret")
	if err != nil {
		t.Fatal(err)
	}
	user := User{Name: "Taylor", Email: "taylor@laravel.com", Password: old}
	if err := model.Create(client.Context(), &user); err != nil {
		t.Fatal(err)
	}

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")

	stored, err := model.Find[User](client.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Password == old || (hash.Hasher{Rounds: hash.MinRounds}).NeedsRehash(stored.Password) || !hash.Check("secret", stored.Password) {
		t.Errorf("the hash wasn't replaced with one of %d rounds", hash.MinRounds)
	}
	client.Get("/whoami").AssertSee("Taylor")
}

func TestPasswordResetLinksWorkOnce(t *testing.T) {
	client, fake := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	client.Post("/forgot-password", url.Values{"email": {"nobody@laravel.com"}}).AssertRedirect("/")
	client.Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})
	client.Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})
	links := resetLinks(fake)
	if len(links) != 1 {
		t.Fatalf("sent %d links, want one: no user has the first email, and the third request is within a minute", len(links))
	}
	link, err := url.Parse(links[0])
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(link.Path, "/reset-password/")
	if link.Query().Get("email") != "taylor@laravel.com" || token == "" {
		t.Fatalf("the link %s lacks the token or the email", link)
	}
	assertEmail(t, fake.Queued[auth.ResetPasswordEmail]()[0].Email, "Reset your password", "Reset password", links[0])

	client.Post("/reset-password", url.Values{"email": {"taylor@laravel.com"}, "token": {"wrong"}, "password": {"new-secret"}}).
		AssertInvalidMessage("email", "This password reset token is invalid.")
	client.Post("/reset-password", url.Values{"email": {"abigail@laravel.com"}, "token": {token}, "password": {"new-secret"}}).
		AssertInvalid("email")
	client.Post("/reset-password", url.Values{"email": {"taylor@laravel.com"}, "token": {token}, "password": {"new-secret"}}).
		AssertOK().AssertSee("reset Taylor")
	client.Post("/reset-password", url.Values{"email": {"taylor@laravel.com"}, "token": {token}, "password": {"other"}}).
		AssertInvalid("email")

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"new-secret"}}).AssertRedirect("/dashboard")
}

func TestConcurrentResetsWithOneTokenLetOneWin(t *testing.T) {
	client, fake := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	client.NewBrowser().Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})
	link, err := url.Parse(resetLinks(fake)[0])
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(link.Path, "/reset-password/")

	passwords := []string{"first-secret", "second-secret"}
	clients := []*laraveltest.Client{client.NewBrowser(), client.NewBrowser()}
	statuses := make([]int, len(passwords))
	start := make(chan struct{})
	var done sync.WaitGroup
	for i, password := range passwords {
		done.Go(func() {
			<-start
			form := url.Values{"email": {"taylor@laravel.com"}, "token": {token}, "password": {password}}
			statuses[i] = clients[i].Post("/reset-password", form).Status
		})
	}
	close(start)
	done.Wait()

	var winners []string
	for i, status := range statuses {
		if status == http.StatusOK {
			winners = append(winners, passwords[i])
		}
	}
	if len(winners) != 1 {
		t.Fatalf("%d resets succeeded with statuses %v, want exactly one", len(winners), statuses)
	}
	stored, err := model.Find[User](client.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, password := range passwords {
		if hash.Check(password, stored.Password) != (password == winners[0]) {
			t.Errorf("the stored password is %q's, want the winner's, %q", password, winners[0])
		}
	}
}

func TestAResetLinkThatFailsToSendIsForgotten(t *testing.T) {
	client, fake := newClient(t)
	createUser(t, client, "Broken", "broken@laravel.com", "secret")

	client.Post("/forgot-password/flaky", url.Values{"email": {"broken@laravel.com"}}).AssertStatus(http.StatusInternalServerError)
	if _, err := db.Table("users").Where("email", "=", "broken@laravel.com").Update(client.Context(), db.Values{"name": "Fixed"}); err != nil {
		t.Fatal(err)
	}
	client.Post("/forgot-password/flaky", url.Values{"email": {"broken@laravel.com"}})

	if links := resetLinks(fake); len(links) != 1 {
		t.Errorf("queued %d links, want one: a failed send doesn't start the resend window", len(links))
	}
}

func TestUsersVerifyTheirEmailFromTheLink(t *testing.T) {
	client, fake := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}})

	client.Get("/billing").AssertRedirect("/email/verify")
	client.GetJSON("/billing").AssertForbidden().AssertJSONPath("message", "Your email address is not verified.")
	client.Post("/email/verification-notification", nil)
	sent := fake.Queued[auth.VerificationEmail]()
	if len(sent) != 1 {
		t.Fatalf("sent %d verification links, want one", len(sent))
	}
	link, _ := url.Parse(sent[0].Mailable.URL)
	if want := "/email/verify/" + itoa(user.ID) + "/"; !strings.HasPrefix(link.Path, want) {
		t.Fatalf("the link %s doesn't start with %s", link, want)
	}
	assertEmail(t, sent[0].Email, "Verify your email address", "Verify email address", sent[0].Mailable.URL)

	client.Get(strings.Replace(link.RequestURI(), "signature=", "signature=0", 1)).AssertForbidden()
	other := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	client.ActingAs(&other).Get(link.RequestURI()).AssertForbidden().AssertSee("This link isn't yours.")
	if err := model.Update(client.Context(), &user, db.Values{"email": "otwell@laravel.com"}); err != nil {
		t.Fatal(err)
	}
	client.Get(link.RequestURI()).AssertForbidden().AssertSee("This link isn't yours.")
	if err := model.Update(client.Context(), &user, db.Values{"email": "taylor@laravel.com"}); err != nil {
		t.Fatal(err)
	}

	client.Get(link.RequestURI()).AssertRedirect("/billing")
	client.Get("/billing").AssertOK()
	client.AssertDatabaseMissing("users", db.Values{"id": user.ID, "email_verified_at": nil})
}

func TestAuthPagesNeedTheParametersTheirLinksFill(t *testing.T) {
	page := func(*web.Request) *web.Response { return web.Text("page") }
	opts := options()
	opts.Routes.Web = func(route *routing.Router, cfg *config.Config) {
		route.Get("/reset-password", page).Name("password.reset")
		route.Get("/email/verify/{id}", page).Name("verification.verify")
	}

	_, err := laravel.New(opts)

	for _, want := range []string{
		"the route named password.reset is /reset-password, so password reset links can't fill its {token} parameter: give it a path such as /reset-password/{token}",
		"the route named verification.verify is /email/verify/{id}, so verification links can't fill its {hash} parameter: give it a path such as /verify-email/{id}/{hash}",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New returned %v, want an error that says:\n%s", err, want)
		}
	}

	opts.Routes.Web = func(route *routing.Router, cfg *config.Config) {
		route.Get("/reset-password/{token?}", page).Name("password.reset")
		route.Domain("{id}.example.com").Get("/verify/{hash:email}", page).Name("verification.verify")
	}
	if app, err := laravel.New(opts); err != nil {
		t.Errorf("New failed for pages that have every parameter: %v", err)
	} else {
		_ = app.Close()
	}
}

func TestApplicationsReplaceTheBuiltInEmailsWithTheirOwnViews(t *testing.T) {
	opts := options()
	opts.Views = fstest.MapFS{
		"vendor/auth/reset-password.html": {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}<p>Hi! <a href="{{.URL}}">Pick a new password</a> within {{.Minutes}} minutes.</p>{{end}}`)},
	}
	client := laraveltest.New(t, opts, laraveltest.RefreshDatabase)
	fake := mailtest.New(client)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	client.Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})

	sent := fake.Queued[auth.ResetPasswordEmail]()
	if len(sent) != 1 {
		t.Fatalf("queued %d reset emails, want one", len(sent))
	}
	link := strings.ReplaceAll(sent[0].Mailable.URL, "&", "&amp;")
	if html := sent[0].Email.HTML; !strings.Contains(html, `<a href="`+link+`">Pick a new password</a> within 60 minutes.`) || strings.Contains(html, "Reset password") {
		t.Errorf("the reset email doesn't use the application's view:\n%s", html)
	}
	if sent[0].Email.Subject != "Reset your password" {
		t.Errorf("the subject is %q", sent[0].Email.Subject)
	}
}

// assertEmail checks that a built-in email went to Taylor, with its button
// and its link in both bodies.
func assertEmail(t *testing.T, email *mail.Email, subject, button, link string) {
	t.Helper()

	escaped := strings.ReplaceAll(link, "&", "&amp;")
	if !email.HasTo("taylor@laravel.com") || email.Subject != subject {
		t.Errorf("the email went to %v with the subject %q", email.To, email.Subject)
	}
	for _, want := range []string{button, `href="` + escaped + `"`, "Laravel account", "This link expires in 60 minutes."} {
		if !strings.Contains(email.HTML, want) {
			t.Errorf("the HTML lacks %q:\n%s", want, email.HTML)
		}
	}
	if !strings.Contains(email.Text, link) {
		t.Errorf("the text lacks the link %s:\n%s", link, email.Text)
	}
}

func giveToken(t *testing.T, client *laraveltest.Client, user User, token string) {
	t.Helper()

	if _, err := db.Table("users").Where("id", "=", user.ID).Update(client.Context(), db.Values{"api_token": token}); err != nil {
		t.Fatal(err)
	}
}

func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}

func TestDatabaseSessionsRecordTheUserAndEndWithAPasswordChange(t *testing.T) {
	opts := options()
	opts.Config.Session.Driver = "database"
	opts.Migrations = append(opts.Migrations, db.Migration{Name: "0002_create_sessions_table", Run: session.CreateTable})
	client := laraveltest.New(t, opts, laraveltest.RefreshDatabase)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	laptop, phone, guest := client, client.NewBrowser(), client.NewBrowser()
	for _, device := range []*laraveltest.Client{laptop, phone} {
		device.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).AssertRedirect("/dashboard")
	}
	guest.Get("/whoami").AssertSee("guest")

	count := func(query func(q *db.Query) *db.Query) int {
		n, err := query(db.Table("sessions")).Count(client.Context())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(func(q *db.Query) *db.Query { return q.Where("user_id", "=", user.ID) }); n != 2 {
		t.Fatalf("%d sessions record the user, want the laptop's and the phone's", n)
	}

	laptop.Post("/password", url.Values{"current_password": {"secret"}, "password": {"new-secret"}}).AssertOK()

	if n := count(func(q *db.Query) *db.Query { return q.Where("user_id", "=", user.ID) }); n != 1 {
		t.Errorf("%d sessions record the user after the change, want only the laptop's", n)
	}
	if n := count(func(q *db.Query) *db.Query { return q.WhereNull("user_id") }); n != 1 {
		t.Errorf("%d guest sessions are left, want the guest's", n)
	}
	laptop.Get("/whoami").AssertSee("Taylor")
}

func TestAuthorizeForChecksAnySubject(t *testing.T) {
	type team struct{ ownerID int64 }
	manage := func(_ context.Context, tm *team) error {
		if tm.ownerID == 1 {
			return nil
		}
		return auth.Deny("only the owner can manage the team")
	}

	if err := auth.AuthorizeFor(t.Context(), &team{ownerID: 1}, manage); err != nil {
		t.Fatalf("AuthorizeFor returned %v, want nil", err)
	}
	err := auth.AuthorizeFor(t.Context(), &team{ownerID: 2}, manage)
	if web.StatusOf(err) != http.StatusForbidden {
		t.Errorf("status = %d (%v), want 403", web.StatusOf(err), err)
	}
	if err := auth.AuthorizeFor(t.Context(), (*team)(nil), manage); web.StatusOf(err) != http.StatusForbidden {
		t.Errorf("nil subject status = %d (%v), want 403", web.StatusOf(err), err)
	}
}

type usernameUser struct {
	ID            int64
	Username      string
	Email         string
	Password      string
	RememberToken *string
}

func (u usernameUser) AuthIdentifier() string { return fmt.Sprint(u.ID) }

func (u usernameUser) AuthPassword() string { return u.Password }

func (u usernameUser) AuthRememberToken() string {
	if u.RememberToken == nil {
		return ""
	}
	return *u.RememberToken
}

func (u usernameUser) MailAddress() mail.Address {
	return mail.Address{Name: u.Username, Email: u.Email}
}

func TestPasswordResetUsesEmailWhenSessionLoginsUseUsername(t *testing.T) {
	cases := []struct {
		name  string
		users []laravel.UserProvider
	}{
		{name: "session username"},
		{name: "registered ModelUsers", users: []laravel.UserProvider{laravel.Users[usernameUser](auth.ModelUsers[usernameUser]{Username: "username"})}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := laraveltest.Config()
			cfg.Database.URL = "sqlite::memory:"
			cfg.Hashing.Rounds = hash.MinRounds

			app := laravel.Options{
				Config:  cfg,
				Drivers: []db.Driver{sqlite.Driver},
				Users:   tc.users,
				Migrations: []db.Migration{{
					Name: "0001_create_username_users_table",
					Run: func(ctx context.Context) error {
						return db.From(ctx).Schema().Create(ctx, "username_users", func(table *db.Blueprint) {
							table.ID()
							table.String("username").Unique()
							table.String("email").Unique()
							table.String("password")
							table.RememberToken()
						})
					},
				}},
				Middleware: func(m *laravel.Middleware, _ *config.Config) {
					m.Web.Append(auth.Session[usernameUser]{Username: "username"})
				},
				Routes: laravel.Routes{
					Web: func(route *routing.Router, _ *config.Config) {
						route.Post("/login", func(r *web.Request) *web.Response {
							var body struct {
								Username string `json:"username"`
								Password string `json:"password"`
							}
							if err := r.BindInto(&body); err != nil {
								return web.Fail(err)
							}
							if err := auth.Attempt(r, body.Username, body.Password, false); err != nil {
								return web.Fail(err)
							}
							return web.Text("signed in")
						})
						route.Post("/forgot-password", func(r *web.Request) *web.Response {
							var body struct {
								Email string `json:"email"`
							}
							if err := r.BindInto(&body); err != nil {
								return web.Fail(err)
							}
							if err := auth.SendResetLink[usernameUser](r, body.Email); err != nil {
								return web.Fail(err)
							}
							return web.Text("sent")
						})
						route.Get("/reset-password/check", func(r *web.Request) *web.Response {
							user, err := auth.ValidateResetToken[usernameUser](r, r.URL.Query().Get("email"), r.URL.Query().Get("token"))
							if err != nil {
								return web.Fail(err)
							}
							if user == nil {
								return web.Text("invalid").WithStatus(http.StatusUnprocessableEntity)
							}
							return web.Text("valid")
						})
						route.Get("/reset-password/{token}", func(*web.Request) *web.Response {
							return web.Text("reset")
						}).Name("password.reset")
						route.Post("/reset-password", func(r *web.Request) *web.Response {
							var body struct {
								Email    string `json:"email"`
								Token    string `json:"token"`
								Password string `json:"password"`
							}
							if err := r.BindInto(&body); err != nil {
								return web.Fail(err)
							}
							user, err := auth.ResetPassword[usernameUser](r, body.Email, body.Token, body.Password)
							if err != nil {
								return web.Fail(err)
							}
							return web.Text("reset " + user.Username)
						})
					},
				},
			}

			client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
			fake := mailtest.New(client)
			hashed, err := hash.Hasher{Rounds: hash.MinRounds}.Make("secret")
			if err != nil {
				t.Fatal(err)
			}
			user := usernameUser{Username: "taylor_otwell", Email: "taylor@laravel.com", Password: hashed}
			if err := model.Create(client.Context(), &user); err != nil {
				t.Fatal(err)
			}

			// Session login still queries the configured username column rather than email.
			client.PostJSON("/login", map[string]string{"username": "taylor@laravel.com", "password": "secret"}).
				AssertStatus(http.StatusUnprocessableEntity)
			client.PostJSON("/login", map[string]string{"username": "taylor_otwell", "password": "secret"}).
				AssertOK().AssertSee("signed in")

			// Password resets still look up users by email.
			client.PostJSON("/forgot-password", map[string]string{"email": "taylor@laravel.com"}).
				AssertOK().AssertSee("sent")
			links := resetLinks(fake)
			if len(links) != 1 {
				t.Fatalf("sent %d reset links, want 1", len(links))
			}
			link, err := url.Parse(links[0])
			if err != nil {
				t.Fatal(err)
			}
			token := strings.TrimPrefix(link.Path, "/reset-password/")

			client.Get("/reset-password/check?email=" + url.QueryEscape("taylor@laravel.com") + "&token=" + url.QueryEscape(token)).
				AssertOK().AssertSee("valid")

			client.PostJSON("/reset-password", map[string]string{
				"email":    "taylor@laravel.com",
				"token":    token,
				"password": "new-secret",
			}).AssertOK().AssertSee("reset taylor_otwell")

			client.PostJSON("/login", map[string]string{"username": "taylor_otwell", "password": "new-secret"}).
				AssertOK().AssertSee("signed in")
		})
	}
}
