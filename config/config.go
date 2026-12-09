// Package config holds an application's configuration.
//
// [Config] groups settings for each part of the framework. Laravel builds a
// [Config] once at startup from environment variables and the application's
// .env file using [FromEnv]. Inside a request, job, or command, call [From] to
// read it from the context:
//
//	debug := config.From(ctx).App.Debug
//
// To read settings of your own, use the [Env] that Laravel passes to your
// services constructor. [Env.Err] collects and reports every invalid value at
// once so the application does not start with broken settings:
//
//	func New(env *config.Env, app *laravel.App) Services {
//		return Services{Billing: billing.NewClient(env.String("STRIPE_KEY", ""))}
//	}
package config

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.laravel.com/crypt"
	"go.laravel.com/internal/scope"
	"go.laravel.com/lottery"
)

// Config holds an application's configuration. Every request shares the same
// Config instance, so treat it as read-only after the application starts.
type Config struct {
	App      App
	Server   Server
	Session  Session
	Database Database
	Cache    Cache
	Log      Log
	Inertia  Inertia
	Features Features

	Broadcasting Broadcasting
	Reverb       Reverb

	Filesystems Filesystems
	Mail        Mail
	SMS         SMS
	Slack       Slack
	Hashing     Hashing
	Social      Social
	Queue       Queue
	Redis       Redis
	Search      Search
	Tracing     Tracing
	Workflow    Workflow

	// Cloud holds the endpoints and reporting settings that Laravel Cloud uses
	// for log lines and errors.
	Cloud LaravelCloud
}

// Cache holds the cache configuration.
type Cache struct {
	// Store names the default cache store, read from CACHE_STORE. Built-in
	// stores are memory, database, redis, failover, and discard, and packages
	// may register additional stores.
	Store string
	// Connection names the database connection in [Database.Connections] for
	// the database cache store, read from DB_CACHE_CONNECTION. When empty, the
	// store uses the default database.
	Connection string
	// Prefix is prepended to every cache key, read from CACHE_PREFIX, so
	// applications that share a store do not read each other's values. By
	// default, Laravel derives it from [App.Name], such as laravel_cache_.
	Prefix string
	// Table names the database table for cached values, read from
	// DB_CACHE_TABLE.
	Table string
	// LockConnection names the database connection in [Database.Connections]
	// for the database cache store's locks, read from
	// DB_CACHE_LOCK_CONNECTION. When empty, locks use [Cache.Connection].
	LockConnection string
	// LockTable names the database table for cache locks, read from
	// DB_CACHE_LOCK_TABLE.
	LockTable string
	// RedisConnection names the Redis connection in [Redis.Connections] for
	// the redis cache store, read from REDIS_CACHE_CONNECTION. It defaults to
	// cache so flushing the cache leaves the application's other Redis keys
	// intact.
	RedisConnection string
	// RedisLockConnection names the Redis connection in [Redis.Connections]
	// for cache locks, read from REDIS_CACHE_LOCK_CONNECTION. It defaults to
	// default so flushing the cache does not release active locks.
	RedisLockConnection string
	// FailoverStores lists the store names that the failover store tries in
	// order, read from CACHE_FAILOVER_STORES, such as redis,database. It
	// defaults to database and memory.
	FailoverStores []string
}

// App holds core settings that describe the application itself.
type App struct {
	// Name is the application's display name, read from APP_NAME.
	Name string
	// Env names the environment the application runs in, read from APP_ENV.
	Env Environment
	// Debug controls whether error responses include diagnostic details, read
	// from APP_DEBUG. Keep it false in production.
	Debug bool
	// URL is the application's base URL without a trailing slash, read from
	// APP_URL.
	URL string
	// Key is the encryption key used to encrypt cookies, sessions, and
	// payloads, read from APP_KEY.
	Key string
	// PreviousKeys lists older encryption keys, read from the comma-separated
	// APP_PREVIOUS_KEYS. Laravel uses them to decrypt existing payloads during
	// key rotation, but never to encrypt new ones.
	PreviousKeys []string
	// Cipher selects the encryption algorithm, read from APP_CIPHER.
	Cipher crypt.Cipher
	// SignedURLIgnore lists query parameters that signed URL verification
	// ignores, read from the comma-separated APP_SIGNED_URL_IGNORE.
	SignedURLIgnore []string
	// BasePath is the application's root directory, read from APP_BASE_PATH.
	// Relative paths such as public and storage resolve against it.
	BasePath string
	// Cloud reports whether the application runs on Laravel Cloud, read from
	// LARAVEL_CLOUD. When true, the application trusts Laravel Cloud's proxies.
	Cloud bool
}

// StoragePath joins elem onto the storage directory beneath [App.BasePath],
// where the application keeps files it writes at runtime:
//
//	invoice := cfg.App.StoragePath("app", "invoices", "1234.pdf")
func (a App) StoragePath(elem ...string) string {
	return filepath.Join(append([]string{a.BasePath, "storage"}, elem...)...)
}

// PublicPath joins elem onto the public directory beneath [App.BasePath],
// which the application serves as static files:
//
//	logo := cfg.App.PublicPath("images", "logo.svg")
func (a App) PublicPath(elem ...string) string {
	return filepath.Join(append([]string{a.BasePath, "public"}, elem...)...)
}

// Environment names where the application runs. Any string is a valid
// environment name; these constants cover the environments the framework
// recognizes directly.
type Environment string

const (
	// Local marks a developer's local machine.
	Local Environment = "local"
	// Testing marks an automated test run.
	Testing Environment = "testing"
	// Staging marks a pre-production environment.
	Staging Environment = "staging"
	// Production marks a live production environment.
	Production Environment = "production"
)

// Server holds the HTTP server settings.
type Server struct {
	// Host is the network address the server listens on, read from SERVER_HOST.
	Host string
	// Port is the TCP port the server listens on, read from SERVER_PORT.
	Port int
	// ShutdownTimeout is how long in-flight requests have to finish after the
	// server receives a shutdown signal, read from SERVER_SHUTDOWN_TIMEOUT in
	// seconds.
	ShutdownTimeout time.Duration
	// MaxFileUploads limits how many files a single request may upload, read
	// from SERVER_MAX_FILE_UPLOADS.
	MaxFileUploads int
	// MaxInputVars limits how many form fields a single request may send, read
	// from SERVER_MAX_INPUT_VARS.
	MaxInputVars int
	// MaxConnections limits how many concurrent TCP connections the server
	// accepts, read from SERVER_MAX_CONNECTIONS. Zero disables the limit.
	MaxConnections int
	// BodyTimeout is how long a request body may go without sending more
	// bytes before reading it fails, read from SERVER_BODY_TIMEOUT in seconds.
	// Zero disables the limit.
	BodyTimeout time.Duration
}

// Session holds the session configuration. Cookies the application sets copy
// Path, Domain, Secure, and SameSite from this struct.
type Session struct {
	// Driver names the session store, read from SESSION_DRIVER. Built-in
	// drivers are cookie, file, database, redis, and memory, and packages may
	// register additional drivers.
	Driver string
	// Connection names the database connection in [Database.Connections] for
	// the database driver, or the Redis connection in [Redis.Connections] for
	// the redis driver, read from SESSION_CONNECTION. When empty, the driver
	// uses the default database or Redis connection.
	Connection string
	// Table names the database table for the database driver, read from
	// SESSION_TABLE.
	Table string
	// Lottery sets the probability that a request sweeps sessions idle longer
	// than [Session.Lifetime] for stores that do not expire them automatically,
	// such as the database driver. It defaults to 2 in 100.
	Lottery lottery.Lottery
	// Lifetime sets how long an idle session remains valid, read from
	// SESSION_LIFETIME in minutes.
	Lifetime time.Duration
	// ExpireOnClose ends the session when the user closes their browser, read
	// from SESSION_EXPIRE_ON_CLOSE.
	ExpireOnClose bool
	// Encrypt encrypts session payloads before storing them, read from
	// SESSION_ENCRYPT. The cookie driver always encrypts regardless of this
	// setting.
	Encrypt bool
	// Cookie names the session cookie, read from SESSION_COOKIE. By default,
	// Laravel derives it from [App.Name], such as laravel_session.
	Cookie string
	// Path sets the cookie's Path attribute, read from SESSION_PATH.
	Path string
	// Domain sets the cookie's Domain attribute, read from SESSION_DOMAIN.
	Domain string
	// Secure controls when browsers send the session cookie only over HTTPS,
	// read from SESSION_SECURE_COOKIE.
	Secure Secure
	// HTTPOnly hides the session cookie from client-side JavaScript, read from
	// SESSION_HTTP_ONLY.
	HTTPOnly bool
	// SameSite sets the cookie's SameSite attribute, read from
	// SESSION_SAME_SITE: lax, strict, or none.
	SameSite http.SameSite
}

// Secure controls when a cookie carries the Secure attribute. The zero value,
// [SecureAuto], matches the incoming request's scheme.
type Secure int

const (
	// SecureAuto sets the Secure attribute when the request arrived over HTTPS.
	SecureAuto Secure = iota
	// SecureAlways always sets the Secure attribute.
	SecureAlways
	// SecureNever omits the Secure attribute.
	SecureNever
)

// Inertia holds server-side rendering and DevTools settings for Inertia responses.
type Inertia struct {
	// SSR enables server-side rendering for Inertia pages, read from
	// INERTIA_SSR.
	SSR bool
	// SSRURL is the address of the Inertia SSR server without a trailing slash,
	// read from INERTIA_SSR_URL.
	SSRURL string
	// DevTools enables recording on loopback requests in the local environment,
	// read from INERTIA_DEVTOOLS_ENABLED.
	DevTools bool
}

// From returns the [Config] for the application attached to ctx, such as a
// request, job, or command:
//
//	name := config.From(ctx).App.Name
//
// It panics when ctx does not carry an application scope, such as
// [context.Background].
func From(ctx context.Context) *Config {
	return scope.Get[interface{ Config() *Config }](ctx, "config.From").Config()
}

// Default returns a [Config] populated with default values and no environment
// variables set.
func Default() *Config {
	return FromEnv(NewEnv(nil))
}

// FromEnv builds a [Config] from the values in env. Check [Env.Err] afterward
// to see any variables that failed to parse.
func FromEnv(env *Env) *Config {
	name := env.String("APP_NAME", "Laravel")
	cloud := env.Bool("LARAVEL_CLOUD", false)

	return &Config{
		App: App{
			Name:            name,
			Env:             Environment(env.String("APP_ENV", string(Production))),
			Debug:           env.Bool("APP_DEBUG", false),
			URL:             strings.TrimRight(env.String("APP_URL", "http://localhost"), "/"),
			Key:             env.String("APP_KEY", ""),
			PreviousKeys:    env.List("APP_PREVIOUS_KEYS"),
			Cipher:          env.Value("APP_CIPHER", crypt.AES256CBC, parseCipher),
			SignedURLIgnore: env.List("APP_SIGNED_URL_IGNORE"),
			BasePath:        env.String("APP_BASE_PATH", "."),
			Cloud:           cloud,
		},
		Server: serverFromEnv(env, cloud),
		Session: Session{
			Driver:        strings.ToLower(env.String("SESSION_DRIVER", "cookie")),
			Connection:    env.String("SESSION_CONNECTION", ""),
			Table:         env.String("SESSION_TABLE", "sessions"),
			Lottery:       lottery.Odds(2, 100),
			Lifetime:      time.Duration(env.Value("SESSION_LIFETIME", 120, parseCount)) * time.Minute,
			ExpireOnClose: env.Bool("SESSION_EXPIRE_ON_CLOSE", false),
			Encrypt:       env.Bool("SESSION_ENCRYPT", false),
			Cookie:        env.String("SESSION_COOKIE", slug(name)+"_session"),
			Path:          env.String("SESSION_PATH", "/"),
			Domain:        env.String("SESSION_DOMAIN", ""),
			Secure:        env.Value("SESSION_SECURE_COOKIE", SecureAuto, parseSecure),
			HTTPOnly:      env.Bool("SESSION_HTTP_ONLY", true),
			SameSite:      env.Value("SESSION_SAME_SITE", http.SameSiteLaxMode, parseSameSite),
		},
		Database: databaseFromEnv(env, cloud),
		Cache: Cache{
			Store:          strings.ToLower(env.String("CACHE_STORE", "memory")),
			Connection:     env.String("DB_CACHE_CONNECTION", ""),
			Prefix:         env.String("CACHE_PREFIX", slug(name)+"_cache_"),
			Table:          env.String("DB_CACHE_TABLE", "cache"),
			LockConnection: env.String("DB_CACHE_LOCK_CONNECTION", ""),
			LockTable:      env.String("DB_CACHE_LOCK_TABLE", "cache_locks"),

			RedisConnection:     env.String("REDIS_CACHE_CONNECTION", "cache"),
			RedisLockConnection: env.String("REDIS_CACHE_LOCK_CONNECTION", "default"),
			FailoverStores:      failoverStores(env),
		},
		Log: logFromEnv(env),
		Inertia: Inertia{
			SSR:      env.Bool("INERTIA_SSR", false),
			SSRURL:   strings.TrimRight(env.String("INERTIA_SSR_URL", "http://127.0.0.1:13714"), "/"),
			DevTools: env.Bool("INERTIA_DEVTOOLS_ENABLED", false),
		},
		Features: featuresFromEnv(env),

		Broadcasting: broadcastingFromEnv(env),
		Reverb:       reverbFromEnv(env),

		Filesystems: filesystemsFromEnv(env),
		Mail:        mailFromEnv(env, name),
		SMS:         smsFromEnv(env),
		Slack:       slackFromEnv(env),
		Hashing:     hashingFromEnv(env),
		Social:      socialFromEnv(env),
		Queue:       queueFromEnv(env),
		Redis:       redisFromEnv(env),
		Search:      searchFromEnv(env),
		Tracing:     tracingFromEnv(env),
		Workflow:    workflowFromEnv(env),

		Cloud: cloudFromEnv(env),
	}
}

// serverFromEnv listens where Laravel Cloud expects, on every interface and
// Cloud's PORT, unless SERVER_HOST or SERVER_PORT say otherwise.
func serverFromEnv(env *Env, cloud bool) Server {
	host, port := "127.0.0.1", 8000
	if cloud {
		host = "::"
		// PORT is Cloud's to set, not the application's, so an invalid one
		// keeps the default instead of stopping the application.
		if cloudPort, err := parsePort(env.String("PORT", "")); err == nil {
			port = cloudPort
		}
	}

	return Server{
		Host:            env.String("SERVER_HOST", host),
		Port:            env.Value("SERVER_PORT", port, parsePort),
		ShutdownTimeout: time.Duration(env.Value("SERVER_SHUTDOWN_TIMEOUT", 20, parseCount)) * time.Second,
		MaxFileUploads:  env.Value("SERVER_MAX_FILE_UPLOADS", 20, parseCount),
		MaxInputVars:    env.Value("SERVER_MAX_INPUT_VARS", 1000, parseCount),
		MaxConnections:  env.Value("SERVER_MAX_CONNECTIONS", 8192, parseCount),
		BodyTimeout:     time.Duration(env.Value("SERVER_BODY_TIMEOUT", 60, parseCount)) * time.Second,
	}
}

func parseCipher(value string) (crypt.Cipher, error) {
	cipher, err := crypt.ParseCipher(value)
	if err != nil {
		return 0, errors.New("isn't a supported cipher: aes-128-cbc, aes-256-cbc, aes-128-gcm, or aes-256-gcm")
	}

	return cipher, nil
}

func parsePort(value string) (int, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("isn't a port from 1 to 65535")
	}

	return int(port), nil
}

func parseCount(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, errors.New("isn't a whole number of zero or more")
	}

	return n, nil
}

func parseSecure(value string) (Secure, error) {
	secure, err := parseBool(value)
	if err != nil {
		return SecureAuto, err
	}
	if secure {
		return SecureAlways, nil
	}

	return SecureNever, nil
}

func parseSameSite(value string) (http.SameSite, error) {
	switch strings.ToLower(value) {
	case "lax":
		return http.SameSiteLaxMode, nil
	case "strict":
		return http.SameSiteStrictMode, nil
	case "none":
		return http.SameSiteNoneMode, nil
	}

	return 0, errors.New("isn't lax, strict, or none")
}

// slug returns name's ASCII letters and digits in lower case, with each run of
// other characters as one underscore: "My App" is "my_app".
func slug(name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return -1
		}

		return unicode.ToLower(r)
	}, name)

	words := strings.FieldsFunc(ascii, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})

	return strings.Join(words, "_")
}

// failoverStores returns the stores in CACHE_FAILOVER_STORES, in lower case,
// or database then memory.
func failoverStores(env *Env) []string {
	stores := env.List("CACHE_FAILOVER_STORES")
	if len(stores) == 0 {
		return []string{"database", "memory"}
	}
	for i, store := range stores {
		stores[i] = strings.ToLower(store)
	}

	return stores
}
