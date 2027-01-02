package popsocket

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
)

// Count SQL executions and driver calls, including transaction control; a batch
// is one call with multiple SQL executions. Statement preparation and deferred
// Rollback on an already closed transaction are intentionally not counted.
type saveQueryCounts struct {
	operations atomic.Int64
	calls      atomic.Int64
	begins     atomic.Int64
	commits    atomic.Int64
	rollbacks  atomic.Int64
}

func (c *saveQueryCounts) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.operations.Add(1)
	c.calls.Add(1)
	switch data.SQL {
	case "begin":
		c.begins.Add(1)
	case "commit":
		c.commits.Add(1)
	case "rollback":
		c.rollbacks.Add(1)
	}
	return ctx
}

func (*saveQueryCounts) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *saveQueryCounts) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	c.calls.Add(1)
	return ctx
}

func (c *saveQueryCounts) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
	c.operations.Add(1)
}

func (*saveQueryCounts) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (c *saveQueryCounts) reset() {
	c.operations.Store(0)
	c.calls.Store(0)
	c.begins.Store(0)
	c.commits.Store(0)
	c.rollbacks.Store(0)
}

// assertRoundTrips checks that saves are a single batch each, without a
// transaction of their own.
func (c *saveQueryCounts) assertRoundTrips(t *testing.T, saves int64) {
	t.Helper()
	if got := c.calls.Load(); got != saves {
		t.Errorf("database calls = %d, want %d", got, saves)
	}
	if got := c.begins.Load(); got != 0 {
		t.Errorf("BEGIN count = %d, want 0", got)
	}
}

// Each test gets an isolated schema. The URL must explicitly opt in to real
// PostgreSQL testing; the application's DATABASE_URL is never used here.
func newSavePostgres(tb testing.TB) (*pgxpool.Pool, *saveQueryCounts) {
	tb.Helper()
	url := os.Getenv("POPSOCKET_TEST_DATABASE_URL")
	if url == "" {
		tb.Skip("set POPSOCKET_TEST_DATABASE_URL to run PostgreSQL tests and benchmarks")
	}
	ctx, cancel := context.WithTimeout(tb.Context(), 15*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		tb.Fatal(err)
	}
	schema := "save_" + uuid.New().String()
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		defer admin.Close(ctx)
		if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE"); err != nil {
			tb.Error(err)
		}
	})
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		tb.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		tb.Fatal(err)
	}
	counts := &saveQueryCounts{}
	config.MaxConns = 8
	config.ConnConfig.RuntimeParams["search_path"] = quotedSchema
	config.ConnConfig.RuntimeParams["application_name"] = schema
	config.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	config.ConnConfig.RuntimeParams["default_transaction_isolation"] = "read committed"
	config.ConnConfig.Tracer = counts
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	// The columns that are used, with the types, constraints and indexes they have in
	// the migrations of kpoppop. Others hide errors that only happen there.
	_, err = pool.Exec(ctx, `
		CREATE TYPE "UserStatus" AS ENUM ('ACTIVE', 'BANNED', 'SUSPENDED');
		CREATE TABLE "User" (
			id serial PRIMARY KEY, username text NOT NULL UNIQUE, displayname text, photo text,
			"showSeen" boolean NOT NULL DEFAULT true, status "UserStatus" NOT NULL DEFAULT 'ACTIVE'
		);
		CREATE TABLE "Conversation" (
			id bigserial PRIMARY KEY, convid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid()
		);
		CREATE TABLE "_ConversationToUser" (
			"A" bigint NOT NULL REFERENCES "Conversation"(id) ON DELETE CASCADE ON UPDATE CASCADE,
			"B" integer NOT NULL REFERENCES "User"(id) ON DELETE CASCADE ON UPDATE CASCADE,
			PRIMARY KEY ("A", "B")
		);
		CREATE INDEX ON "_ConversationToUser" ("B");
		CREATE TABLE "Message" (
			id bigserial PRIMARY KEY,
			"createdAt" timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
			content text NOT NULL,
			"convId" uuid REFERENCES "Conversation"(convid) ON DELETE SET NULL ON UPDATE CASCADE,
			"fromSelf" boolean NOT NULL DEFAULT false,
			"userId" integer NOT NULL REFERENCES "User"(id) ON DELETE RESTRICT ON UPDATE CASCADE,
			"recipientId" integer NOT NULL REFERENCES "User"(id) ON DELETE RESTRICT ON UPDATE CASCADE,
			read boolean NOT NULL DEFAULT false,
			"clientId" uuid
		);
		CREATE UNIQUE INDEX ON "Message" ("userId", "clientId");
		CREATE INDEX ON "Message" ("recipientId", read);
		CREATE INDEX ON "Message" ("convId", "createdAt");
		CREATE FUNCTION test_convid(name text) RETURNS uuid LANGUAGE sql IMMUTABLE AS 'SELECT md5(name)::uuid';
		INSERT INTO "User" VALUES (1, 'sender', 'Sender', 'sender.png'), (2, 'recipient', NULL, NULL);
	`)
	if err != nil {
		tb.Fatal(err)
	}
	return pool, counts
}

// testConvid is the id of a conversation with a name, like test_convid in SQL.
func testConvid(name string) string {
	return uuid.UUID(md5.Sum([]byte(name))).String()
}

func saveTestMessage(convid string) *ipc.Message {
	content := "hello"
	return &ipc.Message{
		Convid: convid, From: 1, To: 2, Content: &content,
		CreatedAt: "2026-10-01T12:00:00Z",
	}
}

func assertSaveRows(t *testing.T, pool *pgxpool.Pool, conversations, memberships, messages int) {
	t.Helper()
	for _, table := range []struct {
		name string
		want int
	}{
		{"Conversation", conversations},
		{"_ConversationToUser", memberships},
		{"Message", messages},
	} {
		var got int
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{table.name}.Sanitize()).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != table.want {
			t.Errorf("%s rows = %d, want %d", table.name, got, table.want)
		}
	}
}

func TestMessageStoreSavePostgres(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, self := range []bool{false, true} {
			t.Run(fmt.Sprintf("existing=%t/self=%t", existing, self), func(t *testing.T) {
				pool, counts := newSavePostgres(t)
				msg := saveTestMessage(testConvid("conversation"))
				if existing {
					// Deliberately leave membership links missing to verify that
					// conflict resolution inserts them using the existing ID.
					if _, err := pool.Exec(t.Context(), `INSERT INTO "Conversation" (id, convid) VALUES (42, $1)`, msg.Convid); err != nil {
						t.Fatal(err)
					}
				}
				members := 2
				if self {
					msg.To, msg.FromSelf = msg.From, true
					members = 1
				}
				store := NewMessageStore(pool)
				for i := range 2 {
					counts.reset()
					saved, err := store.Save(t.Context(), msg)
					if err != nil {
						t.Fatal(err)
					}
					counts.assertRoundTrips(t, 1)
					if saved != msg {
						t.Fatal("Save did not return the saved message")
					}
					if !self && (saved.GetFromUser() != "Sender" || saved.GetFromPhoto() != "sender.png") {
						t.Fatalf("sender metadata = %q, %q", saved.GetFromUser(), saved.GetFromPhoto())
					}
					assertSaveRows(t, pool, 1, members, i+1)
				}
				if existing {
					var linked int
					if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM "_ConversationToUser" WHERE "A" = 42`).Scan(&linked); err != nil {
						t.Fatal(err)
					}
					if linked != members {
						t.Errorf("members linked to actual ID 42 = %d, want %d", linked, members)
					}
				}
			})
		}
	}
}

func TestMessageStoreSavePostgresConcurrent(t *testing.T) {
	pool, counts := newSavePostgres(t)
	store := NewMessageStore(pool)
	const writers = 16
	start := make(chan struct{})
	errors := make(chan error, writers)
	var wg sync.WaitGroup
	counts.reset()
	for range writers {
		wg.Go(func() {
			<-start
			_, err := store.Save(t.Context(), saveTestMessage(testConvid("shared")))
			errors <- err
		})
	}
	close(start)
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Error(err)
		}
	}
	counts.assertRoundTrips(t, writers)
	assertSaveRows(t, pool, 1, 2, writers)
}

func TestMessageStoreSavePostgresUncommittedConflict(t *testing.T) {
	t.Run("creator_commits", func(t *testing.T) { testSaveUncommittedConflict(t, true) })
	t.Run("creator_rolls_back", func(t *testing.T) { testSaveUncommittedConflict(t, false) })
}

func testSaveUncommittedConflict(t *testing.T, creatorCommits bool) {
	t.Helper()
	pool, counts := newSavePostgres(t)
	config := pool.Config().ConnConfig.Copy()
	config.Tracer = nil
	creator, err := pgx.ConnectConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer creator.Close(context.Background())
	tx, err := creator.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `INSERT INTO "Conversation" (id, convid) VALUES (42, test_convid('shared'))`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	counts.reset()
	result := make(chan error, 1)
	go func() {
		_, err := NewMessageStore(pool).Save(ctx, saveTestMessage(testConvid("shared")))
		result <- err
	}()
	// Observe PostgreSQL's lock wait before ending the competing transaction.
	// On commit, the fallback SELECT must see a row absent from INSERT's snapshot.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE application_name = $1 AND wait_event_type = 'Lock'
			AND query LIKE 'INSERT INTO "Conversation"%'
		)`, config.RuntimeParams["application_name"]).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("Save returned before the conflicting transaction ended: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if creatorCommits {
		err = tx.Commit(ctx)
	} else {
		err = tx.Rollback(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	assertSaveRows(t, pool, 1, 2, 1)
}

func TestMessageStoreSavePostgresRollback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    string
		code     string
		existing bool
	}{
		{
			name:  "conversation",
			setup: `ALTER TABLE "Conversation" ADD CHECK (convid <> test_convid('conversation'))`,
			code:  "23514",
		},
		{name: "membership", code: "23503"},
		{name: "existing_membership", code: "23503", existing: true},
		{
			name:  "message",
			setup: `ALTER TABLE "Message" ADD CHECK (content <> 'hello')`,
			code:  "23514",
		},
		{
			name:  "batch_prepare",
			setup: `ALTER TABLE "User" RENAME TO user_data`,
			code:  "42P01",
		},
		{
			name: "sender",
			// FK references follow the renamed table. Only the sender lookup
			// uses this failing view, after membership and message insertion.
			setup: `CREATE FUNCTION fail_sender() RETURNS boolean LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'sender lookup failed' USING ERRCODE = 'P0001'; END;
				$$;
				ALTER TABLE "User" RENAME TO user_data;
				CREATE VIEW "User" AS SELECT * FROM user_data WHERE fail_sender()`,
			code: "P0001",
		},
		{
			name: "commit",
			setup: `CREATE TABLE allowed_content (content text PRIMARY KEY);
				ALTER TABLE "Message" ADD FOREIGN KEY (content) REFERENCES allowed_content(content)
				DEFERRABLE INITIALLY DEFERRED`,
			code: "23503",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, counts := newSavePostgres(t)
			msg := saveTestMessage(testConvid("conversation"))
			if tc.setup != "" {
				if _, err := pool.Exec(t.Context(), tc.setup); err != nil {
					t.Fatal(err)
				}
			} else {
				msg.To = 999 // A real FK failure must not restart the transaction.
			}
			conversations := 0
			if tc.existing {
				if _, err := pool.Exec(t.Context(), `INSERT INTO "Conversation" (id, convid) VALUES (42, $1)`, msg.Convid); err != nil {
					t.Fatal(err)
				}
				conversations = 1
			}
			counts.reset()
			saved, err := NewMessageStore(pool).Save(t.Context(), msg)
			var pgErr *pgconn.PgError
			if saved != nil || !errors.As(err, &pgErr) || pgErr.Code != tc.code {
				t.Fatalf("Save = %v, %v; want PostgreSQL error %s", saved, err, tc.code)
			}
			// PostgreSQL rolls back by itself, also for a deferred constraint.
			if got := counts.begins.Load() + counts.rollbacks.Load(); got != 0 {
				t.Errorf("BEGIN and ROLLBACK count = %d, want 0", got)
			}
			assertSaveRows(t, pool, conversations, 0, 0)
		})
	}
}

func TestMessageStoreSavePostgresSenderFallback(t *testing.T) {
	pool, counts := newSavePostgres(t)
	msg := saveTestMessage(testConvid("conversation"))
	msg.From, msg.To = 2, 1
	counts.reset()
	saved, err := NewMessageStore(pool).Save(t.Context(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.GetFromUser() != "recipient" || saved.FromPhoto != nil {
		t.Fatalf("sender metadata = %q, %v", saved.GetFromUser(), saved.FromPhoto)
	}
	counts.assertRoundTrips(t, 1)
}

func TestMessageStoreSavePostgresMissingSender(t *testing.T) {
	pool, counts := newSavePostgres(t)
	// Foreign keys make this impossible, but it's saved by the time it's known.
	if _, err := pool.Exec(t.Context(), `
		ALTER TABLE "User" RENAME TO user_data;
		CREATE VIEW "User" AS SELECT * FROM user_data WHERE false
	`); err != nil {
		t.Fatal(err)
	}
	counts.reset()
	saved, err := NewMessageStore(pool).Save(t.Context(), saveTestMessage(testConvid("conversation")))
	if err != nil || saved.FromUser != nil || saved.FromPhoto != nil {
		t.Fatalf("Save = %v, %v; want it without a name", saved, err)
	}
	counts.assertRoundTrips(t, 1)
	assertSaveRows(t, pool, 1, 2, 1)
}

func TestMessageStoreSavePostgresOnlyInOwnConversations(t *testing.T) {
	pool, _ := newSavePostgres(t)
	if _, err := pool.Exec(t.Context(), `INSERT INTO "User" VALUES (3, 'stranger', NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	store := NewMessageStore(pool)
	if _, err := store.Save(t.Context(), saveTestMessage(testConvid("conversation"))); err != nil {
		t.Fatal(err)
	}
	for _, to := range []int32{1, 2, 3} {
		msg := saveTestMessage(testConvid("conversation"))
		msg.From, msg.To, msg.FromSelf = 3, to, to == 3
		if saved, err := store.Save(t.Context(), msg); saved != nil || !errors.Is(err, ErrNotInConversation) {
			t.Errorf("Save to %d = %v, %v; want ErrNotInConversation", to, saved, err)
		}
	}
	assertSaveRows(t, pool, 1, 2, 1)
	invite := saveTestMessage(testConvid("conversation")) // Would show 3 what 1 and 2 said
	invite.To = 3
	if saved, err := store.Save(t.Context(), invite); saved != nil || !errors.Is(err, ErrNotInConversation) {
		t.Errorf("Save to an outsider = %v, %v; want ErrNotInConversation", saved, err)
	}
	assertSaveRows(t, pool, 1, 2, 1)
	reply := saveTestMessage(testConvid("conversation"))
	reply.From, reply.To = 2, 1
	if _, err := store.Save(t.Context(), reply); err != nil {
		t.Fatal(err)
	}
	assertSaveRows(t, pool, 1, 2, 2)
}

func TestMessageStoreSavePostgresDoesNotDeadlock(t *testing.T) {
	pool, _ := newSavePostgres(t)
	if _, err := pool.Exec(t.Context(), `INSERT INTO "Conversation" (convid) SELECT test_convid('c' || i) FROM generate_series(0, 199) i`); err != nil {
		t.Fatal(err)
	}
	store := NewMessageStore(pool)
	for i := range 200 {
		var wg sync.WaitGroup
		for _, from := range []int32{1, 2} {
			wg.Go(func() {
				msg := saveTestMessage(testConvid(fmt.Sprintf("c%d", i)))
				msg.From, msg.To = from, 3-from
				if _, err := store.Save(t.Context(), msg); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
}

// Whoever is added to a conversation can read everything in it.
func TestMessageStoreSavePostgresKeepsNotesPrivate(t *testing.T) {
	pool, _ := newSavePostgres(t)
	store := NewMessageStore(pool)
	note := saveTestMessage("")
	note.To, note.FromSelf = 1, true
	if _, err := store.Save(t.Context(), note); err != nil {
		t.Fatal(err)
	}
	msg := saveTestMessage(note.Convid)
	if saved, err := store.Save(t.Context(), msg); saved != nil || !errors.Is(err, ErrNotInConversation) {
		t.Errorf("Save to somebody else = %v, %v; want ErrNotInConversation", saved, err)
	}
	assertSaveRows(t, pool, 1, 1, 1)
	if _, err := store.Save(t.Context(), note); err != nil {
		t.Errorf("another note: %v", err)
	}
	// Without an id it's a conversation of the two of them.
	msg.Convid = ""
	if _, err := store.Save(t.Context(), msg); err != nil || msg.Convid == note.Convid {
		t.Errorf("Save used conversation %q, %v, want another one than the notes", msg.Convid, err)
	}
	assertSaveRows(t, pool, 2, 3, 3)
}

// Only one of them can be added, or they could read what the other one is sent.
func TestMessageStoreSavePostgresCompetingRecipients(t *testing.T) {
	pool, _ := newSavePostgres(t)
	const conversations = 100
	if _, err := pool.Exec(t.Context(), `INSERT INTO "User" VALUES (3, 'third', NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO "Conversation" (convid) SELECT test_convid('c' || i) FROM generate_series(1, $1::int) i`, conversations); err != nil {
		t.Fatal(err)
	}
	store := NewMessageStore(pool)
	for i := range conversations {
		errs := make(chan error, 2)
		for _, to := range []int32{2, 3} {
			go func() {
				msg := saveTestMessage(testConvid(fmt.Sprintf("c%d", i+1)))
				msg.To = to
				_, err := store.Save(t.Context(), msg)
				errs <- err
			}()
		}
		rejected := 0
		for range 2 {
			if err := <-errs; errors.Is(err, ErrNotInConversation) {
				rejected++
			} else if err != nil {
				t.Fatal(err)
			}
		}
		if rejected != 1 {
			t.Fatalf("%d were rejected, want 1", rejected)
		}
	}
	assertSaveRows(t, pool, conversations, 2*conversations, conversations)
}

// The conversation and its first message are saved together, or not at all.
func TestMessageStoreSavePostgresFirstMessage(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(fmt.Sprintf("self=%t", self), func(t *testing.T) {
			pool, counts := newSavePostgres(t)
			store := NewMessageStore(pool)
			first := func(content string) *ipc.Message {
				msg := saveTestMessage("")
				msg.Content = &content
				if self {
					msg.To, msg.FromSelf = msg.From, true
				}
				return msg
			}
			if saved, err := store.Save(t.Context(), first("\x00")); saved != nil || !isInvalidValue(err) {
				t.Errorf("Save = %v, %v; want an invalid value", saved, err)
			}
			unknown := first("hello")
			unknown.To, unknown.FromSelf = 999, false
			if saved, err := store.Save(t.Context(), unknown); saved != nil || !db.IsForeignKeyViolation(err) {
				t.Errorf("Save = %v, %v; want an unknown recipient", saved, err)
			}
			assertSaveRows(t, pool, 0, 0, 0)

			convids := map[string]bool{}
			for i := range 2 {
				counts.reset()
				msg := first("hello")
				if _, err := store.Save(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
				counts.assertRoundTrips(t, 1)
				if msg.Id == 0 || uuid.Validate(msg.Convid) != nil {
					t.Errorf("saved with id %d in %q", msg.Id, msg.Convid)
				}
				convids[msg.Convid] = true
				assertSaveRows(t, pool, 1, map[bool]int{false: 2, true: 1}[self], i+1)
			}
			if len(convids) != 1 {
				t.Errorf("saved in %v, want one conversation", convids)
			}
		})
	}
}
