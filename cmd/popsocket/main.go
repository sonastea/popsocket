package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/sonastea/popsocket/pkg/config"
	"github.com/sonastea/popsocket/pkg/db"
	"github.com/sonastea/popsocket/pkg/popsocket"
	"github.com/valkey-io/valkey-go"
)

// startupTimeout is how long checking the database can take. Without one, a
// migration that has a table locked would hold up starting without any error.
const startupTimeout = 10 * time.Second

type runOption func(*runConfig)

type runConfig struct {
	db db.DB
}

// WithDB overrides the database used by Run, useful in tests.
func WithDB(override db.DB) runOption {
	return func(rc *runConfig) {
		if override != nil {
			rc.db = override
		}
	}
}

// Run sets up and starts the PopSocket server.
func Run(ctx context.Context, valkey valkey.Client, opts ...runOption) error {
	if err := config.LoadEnvVars(); err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	limitInbox, err := loadLimitInbox()
	if err != nil {
		return err
	}

	multiInstance, err := loadMultiInstance()
	if err != nil {
		return err
	}

	mux := http.NewServeMux()

	rc := &runConfig{}
	for _, opt := range opts {
		opt(rc)
	}

	if rc.db == nil {
		d, err := db.NewPostgres(ctx, config.ENV.DATABASE_URL.Value)
		if err != nil {
			return fmt.Errorf("failed to create database instance: %w", err)
		}
		rc.db = d
		defer d.Close()
	}
	database := rc.db

	if err := checkDatabase(ctx, database); err != nil {
		return err
	}

	messageStore := popsocket.NewMessageStore(valkey, database,
		popsocket.WithLimitedInbox(limitInbox), popsocket.WithCache(!multiInstance))
	sessionStore := popsocket.NewSessionStore(database)

	messageService := popsocket.NewMessageService(messageStore)
	sessionMiddleware := popsocket.NewSessionMiddleware(sessionStore)

	instances := popsocket.WithInstances(nil)
	if multiInstance {
		subscriber, err := popsocket.NewValkeyClient()
		if err != nil {
			return fmt.Errorf("failed to create valkey client for other instances: %w", err)
		}
		defer subscriber.Close()
		instances = popsocket.WithInstances(subscriber)
	}

	ps, err := popsocket.New(
		valkey,
		popsocket.WithServeMux(mux),
		popsocket.WithAddress(os.Getenv("POPSOCKET_ADDR")),
		popsocket.WithMessageService(messageService),
		popsocket.WithSessionMiddleware(sessionMiddleware),
		instances,
	)
	if err != nil {
		return fmt.Errorf("failed to create PopSocket: %w", err)
	}

	mux.Handle("GET /healthz", &health{ping: database.Ping})
	if pool, ok := database.(db.PoolReporter); ok {
		reportCtx, stop := context.WithCancel(ctx)
		defer stop()
		go reportPool(reportCtx, popsocket.Logger(), pool)
	}

	err = ps.SetupRoutes(mux)
	if err != nil {
		return fmt.Errorf("failed to setup PopSocket routes: %w", err)
	}

	return ps.Start(ctx)
}

// loadLogger returns a logger with LOG_FORMAT and LOG_LEVEL, which are json and
// info by default.
func loadLogger(w io.Writer) (*slog.Logger, error) {
	format := popsocket.LogFormatJSON
	switch value := os.Getenv("LOG_FORMAT"); value {
	case "", "json":
	case "pretty":
		format = popsocket.LogFormatPretty
	default:
		return nil, fmt.Errorf("LOG_FORMAT has to be json or pretty, not %q", value)
	}

	level := slog.LevelInfo
	switch value := os.Getenv("LOG_LEVEL"); value {
	case "", "info":
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return nil, fmt.Errorf("LOG_LEVEL has to be debug, info, warn or error, not %q", value)
	}

	return popsocket.NewLogger(w, format, level), nil
}

// loadLimitInbox reports whether LIMIT_INBOX is on, which it is by default. Only a
// kpoppop that can't load older messages needs it to be off.
func loadLimitInbox() (bool, error) {
	return loadBool("LIMIT_INBOX", true)
}

// loadMultiInstance reports whether MULTI_INSTANCE is on. Every instance needs it
// when there is more than one, see docs/instances.md.
func loadMultiInstance() (bool, error) {
	return loadBool("MULTI_INSTANCE", false)
}

func loadBool(name string, byDefault bool) (bool, error) {
	value := os.Getenv(name)
	if value == "" {
		return byDefault, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s has to be true or false: %w", name, err)
	}
	return parsed, nil
}

// checkDatabase reports whether the database is there, and has what is needed.
func checkDatabase(ctx context.Context, database db.DB) error {
	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	if err := database.Ping(ctx); err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	return validateDatabaseSchema(ctx, database)
}

// validateDatabaseSchema checks the columns used by the bundled stores.
// kpoppop owns the schema and migrations; startup only verifies compatibility.
func validateDatabaseSchema(ctx context.Context, database db.DB) error {
	for _, query := range []string{
		`SELECT s.sid, s.data, s."expiresAt" FROM "Session" s WHERE 1 = 0`,
		`SELECT u.id, u.username, u.displayname, u.photo, u.status, u."showSeen" FROM "User" u WHERE 1 = 0`,
		`SELECT u."userId", u."discordId" FROM "DiscordUser" u WHERE 1 = 0`,
		`SELECT c.id, c.convid FROM "Conversation" c WHERE 1 = 0`,
		`SELECT cu."A", cu."B" FROM "_ConversationToUser" cu WHERE 1 = 0`,
		`SELECT m.id, m."convId", m."recipientId", m."userId", m.content, m."createdAt", m."fromSelf", m.read FROM "Message" m WHERE 1 = 0`,
	} {
		if _, err := database.Exec(ctx, query); err != nil {
			return fmt.Errorf("database schema is unavailable or incompatible; set DATABASE_URL to the database migrated by kpoppop: %w", err)
		}
	}
	return nil
}

func main() {
	if err := start(context.Background()); err != nil {
		popsocket.Logger().Error("server failed", popsocket.ErrorAttr(err))
		os.Exit(1)
	}
}

// start runs the server with what it needs from the environment. The logger is
// first, so that everything after it uses the same one.
func start(ctx context.Context) error {
	logger, err := loadLogger(os.Stderr)
	if err != nil {
		return err
	}
	popsocket.SetLogger(logger)

	valkey, err := popsocket.NewValkeyClient()
	if err != nil {
		return fmt.Errorf("failed to create valkey client: %w", err)
	}
	defer valkey.Close()
	return Run(ctx, valkey)
}
