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
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/eventtest"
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
			if err := auth.AttemptThrottled(r, form.Email, form.Password, form.Remember, rate.PerMinute(1)); err != nil {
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
		route.Post("/logout-current-device", func(r *web.Request) *web.Response {
			if err := auth.LogoutCurrentDevice(r); err != nil {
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
		route.Post("/logout-current-device", func(r *web.Request) *web.Response {
			if err := auth.LogoutCurrentDevice(r); err != nil {
				return web.Fail(err)
			}

			return web.Text("logged out")
		})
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
	client.Freeze()
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	wrong := url.Values{"email": {"taylor@laravel.com"}, "password": {"wrong"}}

	client.Post("/login-or-register", wrong).
		AssertInvalidMessageIn("login", "email", "These credentials do not match our records.").
		AssertValid()
	client.Post("/login-or-register", wrong).
		AssertInvalidMessageIn("login", "email", "Too many login attempts. Please try again in 60 seconds.").
		AssertValid()
}

func TestLoginThrottleFollowsTheLoginAndIPAndClearsOnSuccess(t *testing.T) {
	client, _ := newClient(t)
	client.Freeze()
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	login := url.Values{"email": {user.Email}, "password": {"secret"}, "remember": {"on"}}
	const path = "/login-or-register"

	client.Post(path, url.Values{"email": {"TAYLOR@laravel.com"}, "password": {"wrong"}}).
		AssertInvalidMessageIn("login", "email", "These credentials do not match our records.")
	client.Travel(15*time.Second).Post(path, login).
		AssertInvalidMessageIn("login", "email", "Too many login attempts. Please try again in 45 seconds.")
	client.Get("/whoami").AssertSee("guest")
	client.Post(path, url.Values{"email": {"other@laravel.com"}, "password": {"wrong"}}).
		AssertInvalidMessageIn("login", "email", "These credentials do not match our records.")

	client.WithIP("203.0.113.7").Post(path, login).AssertRedirect("/dashboard").AssertCookiePresent("remember_web")
	client.Post("/logout", nil).AssertRedirect("/")
	client.Post(path, login).AssertInvalidMessageIn("login", "email", "Too many login attempts. Please try again in 45 seconds.")
	client.Travel(45*time.Second).Post(path, login).AssertRedirect("/dashboard")
	client.Post("/logout", nil).AssertRedirect("/")
	client.Post(path, login).AssertRedirect("/dashboard")
}

func TestLoginThrottleIgnoresAccents(t *testing.T) {
	app := options()
	base := app.Routes.Web
	app.Routes.Web = func(route *routing.Router, cfg *config.Config) {
		base(route, cfg)
		route.Post("/throttled-login", func(r *web.Request) *web.Response {
			form, err := r.Validate[login]()
			if err != nil {
				return web.Fail(err)
			}
			if err := auth.AttemptThrottled(r, form.Email, form.Password, form.Remember, rate.PerMinute(2)); err != nil {
				return web.Fail(err)
			}

			return web.Redirect("/dashboard")
		})
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	client.Freeze()
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	for _, email := range []string{"tàylor@laravel.com", "TAYLÖR@laravel.com"} {
		client.Post("/throttled-login", url.Values{"email": {email}, "password": {"wrong"}}).
			AssertInvalidMessage("email", "These credentials do not match our records.")
	}

	client.Post("/throttled-login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).
		AssertInvalidMessage("email", "Too many login attempts. Please try again in 30 seconds.")
	client.Get("/whoami").AssertSee("guest")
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
	dispatched := eventtest.New(client)

	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).AssertStatus(http.StatusInternalServerError)
	client.Get("/whoami").AssertOK().AssertSee("guest")
	dispatched.AssertDispatched[auth.CredentialsValidated[User]]()
	dispatched.AssertNotDispatched[auth.LoggedIn[User]]()
	dispatched.AssertNotDispatched[auth.UserAuthenticated[User]]()
	dispatched.AssertNotDispatched[auth.LoginFailed[User]]()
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
	dispatched := eventtest.New(client)
	client.Post("/logout", nil)
	dispatched.AssertDispatched(func(e auth.LoggedOut[User]) bool { return e.User.Email == "taylor@laravel.com" })
	dispatched.AssertNotDispatched[auth.CurrentDeviceLoggedOut[User]]()
	request := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	request.Header.Set("Cookie", rememberOnly(stolen))
	client.Do(request).AssertSee("guest").AssertCookieExpired("remember_web")
}

func TestViaRememberReportsHowTheCurrentUserSignedIn(t *testing.T) {
	app := options()
	app.Middleware = func(m *laravel.Middleware, _ *config.Config) {
		m.Web.Append(auth.Session[User]{})
		m.Web.Append(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			before := auth.ViaRemember(r)
			res := next(r)

			return res.WithHeader("X-Via-Remember", fmt.Sprintf("%t -> %t", before, auth.ViaRemember(r)))
		}))
	}
	app.Routes.Web = func(route *routing.Router, cfg *config.Config) {
		routes()(route, cfg)
		route.Middleware(auth.Via(bearerTokenGuard).OrSession()).Get("/hybrid", func(r *web.Request) *web.Response {
			return web.Text(strconv.FormatBool(auth.ViaRemember(r)))
		})
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase).WithoutRedirects()
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, user, "taylor-token")
	login := url.Values{"email": {user.Email}, "password": {"secret"}, "remember": {"1"}}
	sessionCookie := app.Config.Session.Cookie

	client.Get("/whoami").AssertSee("guest").AssertHeader("X-Via-Remember", "false -> false")
	client.Post("/login", login).AssertCookiePresent("remember_web").AssertHeader("X-Via-Remember", "false -> false")
	client.Get("/whoami").AssertSee("Taylor").AssertHeader("X-Via-Remember", "false -> false")

	client.SetCookie(sessionCookie, "")
	client.Get("/hybrid").AssertOK().AssertSee("true")
	client.Get("/hybrid").AssertOK().AssertSee("false")

	client.SetCookie(sessionCookie, "")
	client.WithToken("taylor-token").Get("/hybrid").AssertOK().AssertSee("false")
	client.SetCookie(sessionCookie, "")
	client.ActingAs(&user).Get("/whoami").AssertSee("Taylor").AssertHeader("X-Via-Remember", "false -> false")

	client.SetCookie(sessionCookie, "")
	client.Post("/login", login).AssertRedirect("/dashboard").AssertHeader("X-Via-Remember", "true -> false")
	client.SetCookie(sessionCookie, "")
	client.Post("/logout-current-device", nil).AssertRedirect("/").AssertHeader("X-Via-Remember", "true -> false")

	client.Post("/login", login).AssertCookiePresent("remember_web")
	client.SetCookie(sessionCookie, "")
	client.Post("/logout", nil).AssertRedirect("/").AssertHeader("X-Via-Remember", "true -> false")
}

func TestLoggingOutCurrentDeviceKeepsOtherRememberCookies(t *testing.T) {
	client, _ := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	sessionCookie := laraveltest.Config().Session.Cookie

	laptop, phone := client, client.NewBrowser()
	for _, device := range []*laraveltest.Client{laptop, phone} {
		device.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).
			AssertRedirect("/dashboard")
	}
	before, err := model.Find[User](client.Context(), user.ID)
	if err != nil || before.RememberToken == nil || *before.RememberToken == "" {
		t.Fatalf("remember token before logout = %v (err %v), want non-empty token", before.RememberToken, err)
	}

	phone.Post("/logout-current-device", nil).AssertRedirect("/").AssertCookieExpired("remember_web")

	after, err := model.Find[User](client.Context(), user.ID)
	if err != nil || after.RememberToken == nil || *after.RememberToken != *before.RememberToken {
		t.Fatalf("remember token after logout = %v (err %v), want %q", after.RememberToken, err, *before.RememberToken)
	}

	phone.Get("/whoami").AssertSee("guest")
	laptop.SetCookie(sessionCookie, "")
	laptop.Get("/whoami").AssertSee("Taylor")
}

func TestSessionCanRememberUsersForLessThan400Days(t *testing.T) {
	app := options()
	app.Middleware = func(m *laravel.Middleware, cfg *config.Config) {
		m.Web.Append(auth.Session[User]{RememberFor: 14 * 24 * time.Hour})
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	client.FreezeSecond()

	loggedIn := client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).
		AssertRedirect("/dashboard")
	remember := loggedIn.Cookie("remember_web")
	if remember == nil || remember.MaxAge != 14*24*60*60 {
		t.Fatalf("remember_web cookie = %v, want MaxAge %d", remember, 14*24*60*60)
	}

	client.Travel(13 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("Taylor")

	client.Travel(2 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("guest").AssertCookieExpired("remember_web")

	// Updating a password while remembered keeps the configured lifetime.
	client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).
		AssertRedirect("/dashboard")
	changed := client.Post("/password", url.Values{"current_password": {"secret"}, "password": {"new-secret"}}).AssertOK()
	refreshed := changed.Cookie("remember_web")
	if refreshed == nil || refreshed.MaxAge != 14*24*60*60 {
		t.Fatalf("refreshed remember_web cookie = %v, want MaxAge %d", refreshed, 14*24*60*60)
	}

	client.Travel(13 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("Taylor")

	client.Travel(2 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("guest").AssertCookieExpired("remember_web")
}

func TestRememberCookieDefaultsTo400Days(t *testing.T) {
	client, _ := newClient(t)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	client.FreezeSecond()

	loggedIn := client.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).
		AssertRedirect("/dashboard")
	remember := loggedIn.Cookie("remember_web")
	if remember == nil || remember.MaxAge != 400*24*60*60 {
		t.Fatalf("remember_web cookie = %v, want MaxAge %d", remember, 400*24*60*60)
	}

	client.Travel(399 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("Taylor")

	client.Travel(2 * 24 * time.Hour)
	client.Get("/whoami").AssertSee("guest").AssertCookieExpired("remember_web")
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
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	dispatched := eventtest.New(client)
	laptop, phone := client, client.NewBrowser()
	for _, device := range []*laraveltest.Client{laptop, phone} {
		device.Post("/login", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}, "remember": {"1"}}).AssertRedirect("/dashboard")
	}

	laptop.Post("/password", url.Values{"current_password": {"wrong"}, "password": {"new-secret"}}).
		AssertInvalidMessage("current_password", "The password is incorrect.")
	laptop.Post("/password", url.Values{"current_password": {"secret"}, "password": {"new-secret"}}).AssertOK()
	client.Refresh(&user)
	dispatched.AssertDispatchedTimes[auth.OtherDevicesLoggedOut[User]](1)
	dispatched.AssertDispatched(func(e auth.OtherDevicesLoggedOut[User]) bool { return e.User.Password == user.Password })
	dispatched.AssertNotDispatched[auth.CurrentDeviceLoggedOut[User]]()

	laptop.Get("/whoami").AssertSee("Taylor")
	phone.Get("/whoami").AssertSee("guest")
	dispatched.AssertDispatched(func(e auth.CurrentDeviceLoggedOut[User]) bool { return e.User.ID == user.ID })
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
	client.WithToken("token-1").PostJSON("/api/logout-current-device", nil).
		AssertStatus(http.StatusInternalServerError).
		AssertSee("auth: LogoutCurrentDevice needs a session")
}

func TestValidateWorksWithoutASession(t *testing.T) {
	client, _ := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, user, "token-1")
	dispatched := eventtest.New(client)
	client.ActingAs(&user).Get("/whoami").AssertSee("Taylor")
	client.WithToken("token-1").GetJSON("/api/me").AssertOK()
	dispatched.AssertNothingDispatched()

	client.PostJSON("/api/validate", map[string]string{"email": "taylor@laravel.com", "password": "secret"}).AssertOK().AssertSee("Taylor")
	client.PostJSON("/api/validate", map[string]string{"email": "taylor@laravel.com", "password": "wrong"}).AssertUnauthorized()

	api := client.WithToken("token-1")
	api.PostJSON("/api/reconfirm", map[string]string{"password": "secret"}).AssertOK().AssertSee("Taylor")
	api.PostJSON("/api/reconfirm", map[string]string{"password": "wrong"}).AssertUnauthorized()
	dispatched.AssertDispatchedTimes[auth.CredentialsValidated[User]](2)
	dispatched.AssertDispatchedTimes[any](2)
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
	dispatched := eventtest.New(client, eventtest.Only(auth.CredentialsValidated[User]{}))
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
	dispatched.AssertDispatched(func(e auth.CredentialsValidated[User]) bool { return e.User.Password == stored.Password })
	client.Get("/whoami").AssertSee("Taylor")
}

func TestPasswordResetLinksWorkOnce(t *testing.T) {
	client, fake := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	dispatched := eventtest.New(client)

	client.Post("/forgot-password", url.Values{"email": {"nobody@laravel.com"}}).AssertRedirect("/")
	client.Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})
	client.Post("/forgot-password", url.Values{"email": {"taylor@laravel.com"}})
	dispatched.AssertDispatchedTimes[auth.PasswordResetLinkSent[User]](1)
	dispatched.AssertDispatched(func(e auth.PasswordResetLinkSent[User]) bool { return e.User.ID == user.ID })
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
	dispatched.AssertDispatchedTimes[auth.PasswordReset[User]](1)
	dispatched.AssertDispatched(func(e auth.PasswordReset[User]) bool { return hash.Check("new-secret", e.User.Password) })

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
	dispatched := eventtest.New(client)

	client.Post("/forgot-password/flaky", url.Values{"email": {"broken@laravel.com"}}).AssertStatus(http.StatusInternalServerError)
	dispatched.AssertNotDispatched[auth.PasswordResetLinkSent[User]]()
	if _, err := db.Table("users").Where("email", "=", "broken@laravel.com").Update(client.Context(), db.Values{"name": "Fixed"}); err != nil {
		t.Fatal(err)
	}
	client.Post("/forgot-password/flaky", url.Values{"email": {"broken@laravel.com"}})
	dispatched.AssertDispatched(func(e auth.PasswordResetLinkSent[User]) bool { return e.User.Name == "Fixed" })

	if links := resetLinks(fake); len(links) != 1 {
		t.Errorf("queued %d links, want one: a failed send doesn't start the resend window", len(links))
	}
}

func TestUsersVerifyTheirEmailFromTheLink(t *testing.T) {
	client, fake := newClient(t)
	user := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	dispatched := eventtest.New(client, eventtest.Only(auth.EmailVerified[User]{}))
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

	dispatched.AssertNothingDispatched()
	client.Get(link.RequestURI()).AssertRedirect("/billing")
	client.Get(link.RequestURI()).AssertRedirect("/billing")
	dispatched.AssertDispatchedTimes[auth.EmailVerified[User]](1)
	dispatched.AssertDispatched(func(e auth.EmailVerified[User]) bool { return e.User.ID == user.ID && e.User.HasVerifiedEmail() })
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
							if err := auth.AttemptThrottled(r, body.Username, body.Password, false, rate.PerMinute(1)); err != nil {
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
			client.Freeze()
			client.PostJSON("/login", map[string]string{"username": "taylor@laravel.com", "password": "secret"}).
				AssertStatus(http.StatusUnprocessableEntity)
			client.PostJSON("/login", map[string]string{"username": "taylor@laravel.com", "password": "secret"}).
				AssertStatus(http.StatusUnprocessableEntity).
				AssertInvalidMessage("username", "Too many login attempts. Please try again in 60 seconds.")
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

type memberUser struct {
	ID int64
}

func (m memberUser) AuthIdentifier() string    { return fmt.Sprint(m.ID) }
func (m memberUser) AuthPassword() string      { return "" }
func (m memberUser) AuthRememberToken() string { return "" }

func bearerTokenGuard(r *web.Request) (*User, error) {
	token := r.BearerToken()
	if token == "" {
		return nil, nil
	}
	user, err := model.Query[User]().Where("api_token", "=", token).First(r.Context())

	return auth.Found(&user, err)
}

func maybeUserHandler(r *web.Request) *web.Response {
	if user := r.User[User](); user != nil {
		return web.Text("user:" + user.Email)
	}

	return web.Text("guest")
}

func requiredUserHandler(r *web.Request) *web.Response {
	if err := auth.Authenticated(r); err != nil {
		return web.Fail(err)
	}

	return web.Text("Hello, " + r.User[User]().Email)
}

func TestRequestGuardOrSessionAcceptsTokensOrSessionsAndRejectsGuests(t *testing.T) {
	hybrid := auth.Via(bearerTokenGuard).OrSession()
	app := options()
	store := session.NewMemoryStore(app.Config.Session.Lifetime)
	app.Middleware = func(m *laravel.Middleware, _ *config.Config) {
		m.Replace(middleware.StartSession{Store: store})
		m.Web.Append(auth.Session[User]{})
	}
	baseWeb := routes()
	app.Routes = laravel.Routes{
		Web: func(route *routing.Router, cfg *config.Config) {
			baseWeb(route, cfg)
			route.Middleware(hybrid).Get("/hybrid", requiredUserHandler)
		},
		API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(
				middleware.EncryptCookies{},
				middleware.StartSession{Store: store},
				auth.Session[User]{},
				hybrid,
			).Get("/hybrid-stateful", requiredUserHandler)
			route.Middleware(hybrid).Get("/hybrid-stateless", requiredUserHandler)
		},
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	taylor := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	abigail := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	giveToken(t, client, taylor, "taylor-token")
	giveToken(t, client, abigail, "abigail-token")

	// Guest is rejected (redirect on web, 401 on JSON / stateful API).
	client.Get("/hybrid").AssertRedirect("/login")
	client.GetJSON("/hybrid").AssertUnauthorized()
	client.GetJSON("/api/hybrid-stateful").AssertUnauthorized()

	// OrSession on a route without auth.Session fails loudly.
	client.GetJSON("/api/hybrid-stateless").AssertStatus(http.StatusInternalServerError)

	// Bearer token authenticates without a session.
	client.WithToken("taylor-token").Get("/hybrid").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.WithToken("taylor-token").GetJSON("/api/hybrid-stateful").AssertOK().AssertSee("Hello, taylor@laravel.com")

	// Browser session authenticates when no bearer token is sent.
	sessionClient := client.NewBrowser()
	sessionClient.PostJSON("/login", map[string]any{"email": "taylor@laravel.com", "password": "secret"}).AssertRedirect("/dashboard")
	sessionClient.Get("/hybrid").AssertOK().AssertSee("Hello, taylor@laravel.com")
	sessionClient.GetJSON("/api/hybrid-stateful").AssertOK().AssertSee("Hello, taylor@laravel.com")

	// Remember-me cookie authenticates via session fallback too.
	remembered := client.NewBrowser()
	remembered.Post("/login", url.Values{
		"email":    {"taylor@laravel.com"},
		"password": {"secret"},
		"remember": {"1"},
	}).AssertRedirect("/dashboard")
	remembered.SetCookie(laraveltest.Config().Session.Cookie, "")
	remembered.Get("/hybrid").AssertOK().AssertSee("Hello, taylor@laravel.com")

	// Bearer token takes precedence over the session when both are present.
	sessionClient.WithToken("abigail-token").Get("/hybrid").AssertOK().AssertSee("Hello, abigail@laravel.com")

	// An unknown bearer token falls back to the active browser session.
	sessionClient.WithToken("unknown-token").Get("/hybrid").AssertOK().AssertSee("Hello, taylor@laravel.com")

	// ActingAs bypasses both guards cleanly.
	client.ActingAs(&taylor).Get("/hybrid").AssertOK().AssertSee("Hello, taylor@laravel.com")
}

func TestRequestGuardOrSessionFailsWhenSessionGuardLogsInDifferentUserType(t *testing.T) {
	memberGuard := func(r *web.Request) (*memberUser, error) {
		if r.Header.Get("X-Member-ID") == "7" {
			return &memberUser{ID: 7}, nil
		}

		return nil, nil
	}
	app := options()
	baseWeb := routes()
	app.Routes = laravel.Routes{
		Web: func(route *routing.Router, cfg *config.Config) {
			baseWeb(route, cfg)
			route.Middleware(auth.Via(memberGuard).OrSession()).Get("/member-only", func(*web.Request) *web.Response {
				return web.Text("secret")
			})
		},
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")

	sessionClient := client.NewBrowser()
	sessionClient.PostJSON("/login", map[string]any{"email": "taylor@laravel.com", "password": "secret"}).AssertRedirect("/dashboard")
	sessionClient.Get("/member-only").AssertStatus(http.StatusInternalServerError)
}

func TestRequestGuardChainsFallbacksWithOrAndNestedGuards(t *testing.T) {
	var headerCalls atomic.Int64
	headerGuard := func(r *web.Request) (*User, error) {
		headerCalls.Add(1)
		email := r.Header.Get("X-Api-Email")
		if email == "" {
			return nil, nil
		}
		user, err := model.Query[User]().Where("email", "=", email).First(r.Context())

		return auth.Found(&user, err)
	}
	failingGuard := func(r *web.Request) (*User, error) {
		if r.Header.Get("X-Fail-Guard") != "" {
			return nil, &web.Error{Status: http.StatusServiceUnavailable, Message: "Token store unavailable."}
		}

		return nil, nil
	}

	// Branching off one base RequestGuard must not alias or mutate sibling chains.
	base := auth.Via(bearerTokenGuard)
	withHeader := base.Or(headerGuard)
	withSession := base.OrSession()

	app := options()
	baseWeb := routes()
	app.Routes = laravel.Routes{
		API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(withHeader).Get("/or", requiredUserHandler)
			route.Middleware(withHeader.Optional()).Get("/or-optional", maybeUserHandler)
			route.Middleware(auth.Via(failingGuard).Or(headerGuard)).Get("/or-error", requiredUserHandler)
			route.Middleware(base.Optional(), auth.Via(headerGuard)).Get("/nested-required", requiredUserHandler)
			route.Middleware(base, auth.Via(headerGuard).Optional()).Get("/nested-optional", maybeUserHandler)
		},
		Web: func(route *routing.Router, cfg *config.Config) {
			baseWeb(route, cfg)
			route.Middleware(withSession).Get("/base-or-session", requiredUserHandler)
			route.Middleware(withHeader.OrSession()).Get("/web-or-session", requiredUserHandler)
			route.Middleware(base.Optional(), auth.Via(headerGuard).OrSession()).Get("/web-nested-or-session", requiredUserHandler)
		},
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	taylor := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	abigail := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	giveToken(t, client, taylor, "taylor-token")
	giveToken(t, client, abigail, "abigail-token")

	// Branching from base did not attach headerGuard to withSession.
	headerCalls.Store(0)
	client.WithHeader("X-Api-Email", "abigail@laravel.com").Get("/base-or-session").AssertRedirect("/login")
	if got := headerCalls.Load(); got != 0 {
		t.Fatalf("headerGuard ran %d times on sibling guard, want 0", got)
	}

	// Or tries guards in order and skips later guards once an earlier guard succeeds.
	client.GetJSON("/api/or").AssertUnauthorized()
	headerCalls.Store(0)
	client.WithToken("taylor-token").WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/or").AssertOK().AssertSee("Hello, taylor@laravel.com")
	if got := headerCalls.Load(); got != 0 {
		t.Fatalf("second guard ran %d times when first matched, want 0", got)
	}

	client.WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/or").AssertOK().AssertSee("Hello, abigail@laravel.com")
	if got := headerCalls.Load(); got != 1 {
		t.Fatalf("second guard ran %d times, want 1", got)
	}

	// ActingAs skips the entire guard chain.
	headerCalls.Store(0)
	client.ActingAs(&taylor).GetJSON("/api/or").AssertOK().AssertSee("Hello, taylor@laravel.com")
	if got := headerCalls.Load(); got != 0 {
		t.Fatalf("second guard ran %d times under ActingAs, want 0", got)
	}

	// An error from an earlier guard propagates instead of falling through.
	headerCalls.Store(0)
	client.WithHeader("X-Fail-Guard", "1").WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/or-error").AssertStatus(http.StatusServiceUnavailable)
	if got := headerCalls.Load(); got != 0 {
		t.Fatalf("second guard ran %d times after earlier error, want 0", got)
	}

	// Or + Optional allows guests when no guard matches.
	client.GetJSON("/api/or-optional").AssertOK().AssertSee("guest")
	client.WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/or-optional").AssertOK().AssertSee("user:abigail@laravel.com")

	// Or + OrSession accepts either request guard or the browser session.
	sessionClient := client.NewBrowser()
	sessionClient.PostJSON("/login", map[string]any{"email": "taylor@laravel.com", "password": "secret"}).AssertRedirect("/dashboard")
	client.Get("/web-or-session").AssertRedirect("/login")
	sessionClient.Get("/web-or-session").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.WithHeader("X-Api-Email", "abigail@laravel.com").Get("/web-or-session").AssertOK().AssertSee("Hello, abigail@laravel.com")

	// Nested RequestGuard middlewares each enforce their own guard and do not leak an outer user.
	client.GetJSON("/api/nested-required").AssertUnauthorized()
	client.WithToken("taylor-token").GetJSON("/api/nested-required").AssertUnauthorized()
	client.WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/nested-required").AssertOK().AssertSee("Hello, abigail@laravel.com")
	client.ActingAs(&taylor).GetJSON("/api/nested-required").AssertOK().AssertSee("Hello, taylor@laravel.com")

	client.WithToken("taylor-token").GetJSON("/api/nested-optional").AssertOK().AssertSee("guest")
	client.WithToken("taylor-token").WithHeader("X-Api-Email", "abigail@laravel.com").
		GetJSON("/api/nested-optional").AssertOK().AssertSee("user:abigail@laravel.com")

	sessionClient.Get("/web-nested-or-session").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.WithToken("abigail-token").Get("/web-nested-or-session").AssertRedirect("/login")
	sessionClient.WithToken("abigail-token").Get("/web-nested-or-session").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.ActingAs(&taylor).Get("/web-nested-or-session").AssertOK().AssertSee("Hello, taylor@laravel.com")
}

func TestOptionalRequestGuardIsolatesSessionUnlessOrSessionIsChained(t *testing.T) {
	app := options()
	baseWeb := routes()
	app.Routes = laravel.Routes{
		Web: func(route *routing.Router, cfg *config.Config) {
			baseWeb(route, cfg)

			route.Middleware(auth.Via(bearerTokenGuard).Optional()).Group(func(route *routing.Router) {
				route.Get("/token-only", maybeUserHandler)
				route.Get("/token-only-check", func(r *web.Request) *web.Response {
					return web.Text(strconv.FormatBool(auth.Check(r)))
				})
				route.Get("/token-only-required", requiredUserHandler)
			})

			route.Middleware(auth.Via(bearerTokenGuard).OrSession().Optional()).Get("/hybrid-optional-a", maybeUserHandler)
			route.Middleware(auth.Via(bearerTokenGuard).Optional().OrSession()).Get("/hybrid-optional-b", maybeUserHandler)

			route.Middleware(auth.Via(bearerTokenGuard).OrSession().Optional()).Group(func(route *routing.Router) {
				route.Get("/group-public", maybeUserHandler)
				route.Middleware(auth.Authenticate{}).Get("/group-private", requiredUserHandler)
			})
		},
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	abigail := createUser(t, client, "Abigail", "abigail@laravel.com", "secret")
	giveToken(t, client, abigail, "abigail-token")

	sessionClient := client.NewBrowser()
	sessionClient.PostJSON("/login", map[string]any{"email": "taylor@laravel.com", "password": "secret"}).AssertRedirect("/dashboard")

	// Without OrSession, Optional ignores the browser session cookie even on web routes.
	sessionClient.Get("/token-only").AssertOK().AssertSee("guest")
	sessionClient.Get("/token-only-check").AssertOK().AssertSee("false")
	sessionClient.Get("/token-only-required").AssertRedirect("/login")
	sessionClient.WithToken("abigail-token").Get("/token-only").AssertOK().AssertSee("user:abigail@laravel.com")

	// OrSession().Optional() and Optional().OrSession() are equivalent: token -> session -> guest.
	for _, path := range []string{"/hybrid-optional-a", "/hybrid-optional-b", "/group-public"} {
		client.Get(path).AssertOK().AssertSee("guest")
		sessionClient.Get(path).AssertOK().AssertSee("user:taylor@laravel.com")
		sessionClient.WithToken("abigail-token").Get(path).AssertOK().AssertSee("user:abigail@laravel.com")
	}

	// Adding Authenticate inside an OrSession().Optional() group rejects guests while allowing tokens and sessions.
	client.Get("/group-private").AssertRedirect("/login")
	sessionClient.Get("/group-private").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.WithToken("abigail-token").Get("/group-private").AssertOK().AssertSee("Hello, abigail@laravel.com")
}

type checkPasswordForm struct {
	CurrentPassword string `json:"current_password"`
}

func (f *checkPasswordForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.CurrentPassword, rule.Required, auth.CurrentPassword))
}

func TestOptionalRequestGuardWorksOnStatelessRoutesWithValidationAndThrottling(t *testing.T) {
	app := options()
	app.Middleware = nil
	app.Routes = laravel.Routes{
		API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(auth.Via(bearerTokenGuard).Optional()).Group(func(route *routing.Router) {
				route.Get("/optional", maybeUserHandler)
				route.Get("/required", requiredUserHandler)
				route.Get("/check", func(r *web.Request) *web.Response {
					return web.Text(strconv.FormatBool(auth.Check(r)))
				})
				route.Post("/password", func(r *web.Request) *web.Response {
					if _, err := r.Validate[checkPasswordForm](); err != nil {
						return web.Fail(err)
					}

					return web.NoContent()
				})
				route.Post("/logout", func(r *web.Request) *web.Response {
					if err := auth.Logout(r); err != nil {
						return web.Fail(err)
					}

					return web.NoContent()
				})
				route.Middleware(middleware.ThrottlePerMinute(1)).Get("/limited", maybeUserHandler)
			})
		},
	}
	client := laraveltest.New(t, app, laraveltest.RefreshDatabase)
	taylor := createUser(t, client, "Taylor", "taylor@laravel.com", "secret")
	giveToken(t, client, taylor, "taylor-token")

	// r.User, auth.Authenticated, and auth.Check all work without auth.Session.
	client.GetJSON("/api/optional").AssertOK().AssertSee("guest")
	client.WithToken("taylor-token").GetJSON("/api/optional").AssertOK().AssertSee("user:taylor@laravel.com")
	client.GetJSON("/api/required").AssertUnauthorized()
	client.WithToken("taylor-token").GetJSON("/api/required").AssertOK().AssertSee("Hello, taylor@laravel.com")
	client.GetJSON("/api/check").AssertOK().AssertSee("false")
	client.WithToken("taylor-token").GetJSON("/api/check").AssertOK().AssertSee("true")

	// CurrentPassword rejects stateless optional guests with 422 instead of panicking.
	client.PostJSON("/api/password", map[string]string{"current_password": "secret"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.current_password.0", "The password is incorrect.")
	client.WithToken("taylor-token").PostJSON("/api/password", map[string]string{"current_password": "secret"}).
		AssertStatus(http.StatusNoContent)

	// Session-only methods return an error cleanly for optional guests as well.
	client.PostJSON("/api/logout", nil).AssertStatus(http.StatusInternalServerError)

	// Throttling keys guests by IP and authenticated callers by user ID.
	client.GetJSON("/api/limited").AssertOK().AssertSee("guest")
	client.GetJSON("/api/limited").AssertStatus(http.StatusTooManyRequests)
	client.WithToken("taylor-token").GetJSON("/api/limited").AssertOK().AssertSee("user:taylor@laravel.com")
	client.WithToken("taylor-token").GetJSON("/api/limited").AssertStatus(http.StatusTooManyRequests)
}

func TestRequestGuardPanicsOnNilGuardFunctions(t *testing.T) {
	t.Run("Via", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected Via(nil) to panic")
			}
		}()
		_ = auth.Via[User](nil)
	})

	t.Run("Or", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected Or(nil) to panic")
			}
		}()
		_ = auth.Via(bearerTokenGuard).Or(nil)
	})
}
