package popsocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
	"github.com/sonastea/popsocket/pkg/testutil"
	"google.golang.org/protobuf/proto"
)

func newTestLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

// toWireFormat encodes what a client sends.
func toWireFormat(msg proto.Message) []byte {
	b, err := proto.Marshal(msg)
	if err != nil {
		panic(err)
	}
	return b
}

// logBuffer can be read while something still logs to it.
type logBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// events decodes JSON lines, and checks that they're what the collector expects.
func (b *logBuffer) events(t *testing.T) (events []map[string]any) {
	t.Helper()
	for line := range strings.Lines(b.String()) {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("%q isn't a JSON object: %v", line, err)
		}
		for key, value := range event {
			switch value.(type) {
			case map[string]any, []any:
				t.Errorf("%s isn't flat in %s", key, line)
			}
		}
		for _, key := range []string{"time", "level", "msg", serviceNameKey} {
			if _, ok := event[key].(string); !ok {
				t.Errorf("no %s in %s", key, line)
			}
		}
		if _, err := time.Parse(time.RFC3339Nano, event["time"].(string)); err != nil {
			t.Error(err)
		}
		if id, ok := event[userIDKey]; ok {
			if _, ok := id.(string); !ok {
				t.Errorf("%s isn't a string in %s", userIDKey, line)
			}
		}
		events = append(events, event)
	}
	return events
}

func (b *logBuffer) named(t *testing.T, msg string) []map[string]any {
	t.Helper()
	return slices.DeleteFunc(b.events(t), func(event map[string]any) bool { return event["msg"] != msg })
}

// newJSONLogger logs like in production.
func newJSONLogger(level slog.Level) (*slog.Logger, *logBuffer) {
	buf := &logBuffer{}
	return NewLogger(buf, LogFormatJSON, level), buf
}

// captureLogger replaces the shared logger, which the stores and the middleware use.
func captureLogger(t *testing.T, level slog.Level) *logBuffer {
	t.Helper()
	previous, flags, output := currentLogger.Load(), log.Flags(), log.Writer()
	t.Cleanup(func() {
		currentLogger.Store(previous)
		log.SetFlags(flags)
		log.SetOutput(output)
	})
	logger, buf := newJSONLogger(level)
	SetLogger(logger)
	return buf
}

func TestLoggerIsShared(t *testing.T) {
	loggers := make([]*slog.Logger, 100)
	var wg sync.WaitGroup
	for i := range loggers {
		wg.Go(func() { loggers[i] = Logger() })
	}
	wg.Wait()
	for _, l := range loggers {
		if l == nil || l != loggers[0] {
			t.Fatal("Logger() returned different instances")
		}
	}

	buf := captureLogger(t, slog.LevelInfo)
	Logger().Info("shared")
	if got := len(buf.named(t, "shared")); got != 1 {
		t.Errorf("logged %d times with the logger that was set, want 1", got)
	}
}

func TestJSONOutput(t *testing.T) {
	logger, buf := newJSONLogger(slog.LevelWarn)
	logger.Info("disabled")
	logger.Warn("two lines", ErrorAttr(errors.New("first\nsecond")), userIDAttr(123456), slog.Any(eventTypeKey, eventTypeValue(ipc.EventType_CONNECT)))
	events := buf.events(t)
	if len(events) != 1 {
		t.Fatalf("logged %d lines, want 1: %s", len(events), buf)
	}
	for key, want := range map[string]any{
		"level": "WARN", "msg": "two lines", serviceNameKey: "popsocket",
		errorMessageKey: "first\nsecond", userIDKey: "123456", eventTypeKey: "CONNECT",
	} {
		if got := events[0][key]; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	if strings.Contains(buf.String(), "\033") {
		t.Error("has colors")
	}
}

func TestPrettyOutput(t *testing.T) {
	buf := &logBuffer{}
	NewLogger(buf, LogFormatPretty, slog.LevelInfo).Info("connection opened", userIDAttr(7))
	got := buf.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "connection opened") || !strings.Contains(got, "user.id=7") {
		t.Errorf("logged %q, want a single line with key=value", got)
	}
	if strings.Contains(got, "service.") {
		t.Errorf("logged %q, want it without the service", got)
	}
}

// net/http and coder/websocket print with the log package.
func TestLibrariesLogEvents(t *testing.T) {
	buf := captureLogger(t, slog.LevelInfo)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("oh no") }))
	server.Config.ErrorLog = nil // Like our own server
	server.Start()
	defer server.Close()
	if response, err := http.Get(server.URL); err == nil {
		response.Body.Close()
	}
	waitFor(t, "the panic", func() bool { return buf.String() != "" })
	events := buf.named(t, "library error")
	if len(events) != 1 || len(buf.events(t)) != 1 {
		t.Fatalf("logged %s, want one event", buf)
	}
	text, _ := events[0][errorMessageKey].(string)
	stack, _ := events[0][stacktraceKey].(string)
	if !strings.Contains(text, "oh no") || !strings.Contains(stack, "goroutine") {
		t.Errorf("error %q with stack %q", text, stack)
	}
}

func TestServerAttrs(t *testing.T) {
	for addr, want := range map[string]string{
		":8081":          "[server.port=8081]",
		"127.0.0.1:8081": "[server.address=127.0.0.1 server.port=8081]",
		":http":          "[server.address=:http]",
		"localhost":      "[server.address=localhost]",
	} {
		if got := fmt.Sprint(serverAttrs(addr)); got != want {
			t.Errorf("%s: %s, want %s", addr, got, want)
		}
	}
}

// The errors are made by the libraries, so that this notices when they change.
func TestErrorsWithoutPrivateValues(t *testing.T) {
	_, encodeErr := pgtype.NewMap().Encode(pgtype.UUIDOID, pgtype.BinaryFormatCode, "PRIVATE into PRIVATE", nil)
	_, urlErr := pgxpool.ParseConfig("postgresql://user:PRIVATE@h:5432/db?sslmode=bogus")
	_, keywordErr := pgxpool.ParseConfig("host=h password = PRIVATE port=x")
	_, addressErr := net.Dial("tcp", "redis://:PRIVATE@127.0.0.1:1")
	var session SessionData
	jsonErr := json.Unmarshal([]byte(`{"passport": {"user": {"id": 99887766554433}}}`), &session)
	config, err := pgxpool.ParseConfig("postgresql://PRIVATE:PRIVATE@127.0.0.1:1/PRIVATE")
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, net.ErrClosed }
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connectErr := pool.Ping(t.Context())

	for name, tt := range map[string]struct {
		err  error
		want string
	}{
		"encoding": {fmt.Errorf("failed to encode args[0]: %w", encodeErr), "failed to encode args[0]: unable to encode a value"},
		"value": {
			&pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input syntax for type uuid: "PRIVATE"`},
			"invalid value (SQLSTATE 22P02)",
		},
		"trigger":            {&pgconn.PgError{Code: "P0001", Message: "PRIVATE"}, "invalid value (SQLSTATE P0001)"},
		"detail":             {&pgconn.PgError{Severity: "ERROR", Code: "23503", Message: "violates", Detail: "PRIVATE"}, "ERROR: violates (SQLSTATE 23503)"},
		"database url":       {fmt.Errorf("unable to parse: %w", urlErr), "unable to parse: invalid connection string"},
		"connection string":  {keywordErr, "invalid connection string"},
		"connecting":         {connectErr, "failed to connect to the database:"},
		"redis url":          {addressErr, "dial tcp: invalid address: too many colons in address"},
		"redis without port": {&net.DNSError{Err: "no such host", Name: "PRIVATE@localhost"}, "lookup localhost: no such host"},
		"valkey arguments": {
			errors.New("ERR unknown command 'EVALSHA', with args beginning with: 'PRIVATE' "),
			"ERR unknown command 'EVALSHA'",
		},
		"json":         {jsonErr, "unexpected type of passport.user.id"},
		"close reason": {fmt.Errorf("received close frame: %w", websocket.CloseError{Code: 4000, Reason: "PRIVATE"}), "received close frame: StatusCode(4000)"},
		"header":       {errors.New(strings.Repeat("é", maxErrorLength)), "é"},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.err == nil {
				t.Fatal("there is no error anymore")
			}
			logger, buf := newJSONLogger(slog.LevelInfo)
			logger.Info("failed", ErrorAttr(tt.err))
			got, _ := buf.events(t)[0][errorMessageKey].(string)
			if !strings.HasPrefix(got, tt.want) || len(got) > maxErrorLength+len("...") {
				t.Errorf("logged %q, want %q", got, tt.want)
			}
			if strings.Contains(got, "PRIVATE") || strings.Contains(got, "99887766554433") {
				t.Errorf("logged a private value: %q", got)
			}
		})
	}
	if !isInvalidValue(encodeErr) || isInvalidValue(connectErr) || isInvalidValue(nil) {
		t.Error("only a value that can't be encoded is invalid")
	}
	if attr := ErrorAttr(nil); !attr.Equal(slog.Attr{}) {
		t.Errorf("ErrorAttr(nil) = %v", attr)
	}
}

// startLoggedServer serves real sockets, and returns everything that was logged.
func startLoggedServer(t *testing.T, level slog.Level) (*PopSocket, *logBuffer, func(userID int32) *websocket.Conn) {
	t.Helper()
	logger, buf := newJSONLogger(level)
	p, dial := startSocketServer(t, &stubMessageStore{})
	// Nothing logs before the first connection.
	p.logger = logger
	return p, buf, dial
}

func TestConnectionLogsOneOpenAndOneClose(t *testing.T) {
	large := make([]byte, MaxMessageSize+10)
	for name, tt := range map[string]struct {
		close  func(t *testing.T, p *PopSocket, conn *websocket.Conn)
		reason closeReason
		level  string
		code   float64
		err    bool
	}{
		"closed": {
			close: func(_ *testing.T, _ *PopSocket, conn *websocket.Conn) {
				_ = conn.Close(websocket.StatusNormalClosure, "")
			},
			reason: closeClientClosed, level: "INFO", code: 1000,
		},
		"without a status": {
			close: func(_ *testing.T, _ *PopSocket, conn *websocket.Conn) {
				_ = conn.Close(websocket.StatusNoStatusRcvd, "")
			},
			reason: closeClientClosed, level: "INFO", code: 1005,
		},
		"client error": {
			close:  func(_ *testing.T, _ *PopSocket, conn *websocket.Conn) { _ = conn.Close(4000, "PRIVATE") },
			reason: closeClientError, level: "WARN", code: 4000,
		},
		"lost": {
			close:  func(_ *testing.T, _ *PopSocket, conn *websocket.Conn) { _ = conn.CloseNow() },
			reason: closeConnectionLost, level: "INFO", err: true,
		},
		"too large": {
			close: func(t *testing.T, _ *PopSocket, conn *websocket.Conn) {
				_ = conn.Write(t.Context(), websocket.MessageBinary, large)
				_, _, _ = conn.Read(t.Context())
			},
			reason: closeMessageTooLarge, level: "WARN", err: true,
		},
		"session": {
			close: func(t *testing.T, p *PopSocket, conn *websocket.Conn) {
				p.sweepOnce(t.Context(), &sweptSessionStore{invalid: func([]sessionRef) ([]int, error) { return []int{0}, nil }})
				_, _, _ = conn.Read(t.Context())
			},
			reason: closeSessionInvalid, level: "INFO",
		},
		"too slow": {
			close: func(_ *testing.T, p *PopSocket, _ *websocket.Conn) {
				p.mu.RLock()
				defer p.mu.RUnlock()
				for _, c := range p.clients[1] {
					c.(*Client).queued.Store(maxQueuedBytes)
					for range 3 { // Not for every message after the first one
						p.enqueue(c, []byte("message"))
					}
				}
			},
			reason: closeTooSlow, level: "WARN",
		},
		"shutdown": {
			close: func(t *testing.T, p *PopSocket, conn *websocket.Conn) {
				conn.CloseRead(t.Context())
				p.closeClients(t.Context())
			},
			reason: closeServerShutdown, level: "INFO",
		},
	} {
		for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
			t.Run(fmt.Sprintf("%s/%s", name, level), func(t *testing.T) {
				p, buf, dial := startLoggedServer(t, level)
				conn := dial(1)
				waitFor(t, "the connection", func() bool { return len(buf.named(t, "connection opened")) == 1 })
				tt.close(t, p, conn)
				waitFor(t, "it to close", func() bool { return len(buf.named(t, "connection closed")) > 0 })

				opened, closed := buf.named(t, "connection opened"), buf.named(t, "connection closed")
				if len(opened) != 1 || len(closed) != 1 {
					t.Fatalf("logged %d times that it opened and %d that it closed", len(opened), len(closed))
				}
				want := 2
				if level == slog.LevelDebug {
					want++ // That it's going to close
				}
				if got := len(buf.events(t)); got != want {
					t.Errorf("logged %d lines, want %d:\n%s", got, want, buf)
				}
				if got := opened[0][connectedUsersKey]; got != 1.0 {
					t.Errorf("%v users after it opened, want 1", got)
				}
				event := closed[0]
				if id, _ := event[connIDKey].(string); event[userIDKey] != "1" || id == "" || id != opened[0][connIDKey] {
					t.Errorf("user %v with connection %v, want that of %v", event[userIDKey], id, opened[0])
				}
				if event[closeReasonKey] != string(tt.reason) || event["level"] != tt.level {
					t.Errorf("closed at %v because of %v, want %v because of %v", event["level"], event[closeReasonKey], tt.level, tt.reason)
				}
				if ms, ok := event[connDurationKey].(float64); !ok || ms < 0 || ms > 60_000 {
					t.Errorf("duration = %v", event[connDurationKey])
				}
				if event[connectedUsersKey] != 0.0 {
					t.Errorf("%v users after it closed, want 0", event[connectedUsersKey])
				}
				if code, _ := event[closeCodeKey].(float64); code != tt.code {
					t.Errorf("code = %v, want %v", code, tt.code)
				}
				if _, ok := event[errorMessageKey]; ok != tt.err {
					t.Errorf("error = %v, want one: %t", event[errorMessageKey], tt.err)
				}
				if strings.Contains(buf.String(), "PRIVATE") {
					t.Error("logged the reason from the client")
				}
			})
		}
	}
}

func TestReadCloseReason(t *testing.T) {
	for want, errs := range map[closeReason][]error{
		closeClientClosed:    {websocket.CloseError{Code: websocket.StatusGoingAway}},
		closeClientError:     {websocket.CloseError{Code: websocket.StatusInternalError}},
		closeMessageTooLarge: {websocket.ErrMessageTooBig},
		closeConnectionLost:  {net.ErrClosed, &net.OpError{Op: "read", Err: errors.New("reset")}, context.DeadlineExceeded},
		closeProtocolError:   {errors.New("received unmasked frame from client")},
	} {
		for _, err := range errs {
			if got := readCloseReason(fmt.Errorf("failed to read: %w", err)); got != want {
				t.Errorf("%v: %s, want %s", err, got, want)
			}
		}
	}
}

// Most tests make them without a logger, that can't panic.
func TestLoggingWithoutALogger(t *testing.T) {
	buf := captureLogger(t, slog.LevelDebug)
	p := &PopSocket{}
	p.LogInfo("info")
	p.noteClosing(t.Context(), &Client{UserID: 1, connID: "conn"}, closeTooSlow, nil)
	p.logClosed(t.Context(), &Client{UserID: 1, connID: "conn"})
	p.handleMessages(t.Context(), &Client{UserID: 1, connID: "conn"}, []byte("invalid"))
	events := buf.events(t)
	if len(events) != 4 {
		t.Fatalf("logged %d lines, want 4:\n%s", len(events), buf)
	}
	for _, event := range events[1:] {
		if event[userIDKey] != "1" || event[connIDKey] != "conn" {
			t.Errorf("no user or connection in %v", event)
		}
	}
	if _, ok := events[2][connDurationKey]; ok {
		t.Error("has a duration without knowing when it connected")
	}
}

func TestSweepLogsOutageOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, buf := newJSONLogger(slog.LevelDebug)
		p := &PopSocket{logger: logger, clients: map[int32]map[string]client{1: {"conn": &Client{UserID: 1, cancel: func(error) {}}}}}
		var err error
		store := &sweptSessionStore{invalid: func([]sessionRef) ([]int, error) { return nil, err }}
		for range 2 {
			for _, err = range []error{nil, context.Canceled, errors.New("unavailable"), errors.New("still unavailable"), nil, nil} {
				p.sweepOnce(t.Context(), store)
				time.Sleep(sessionCheckPeriod)
			}
		}
		failed, recovered := buf.named(t, "session sweep failed"), buf.named(t, "session sweep recovered")
		if len(failed) != 2 || len(recovered) != 2 || len(buf.events(t)) != 4 {
			t.Fatalf("logged for two outages:\n%s", buf)
		}
		if failed[0]["level"] != "ERROR" || failed[0][errorMessageKey] != "unavailable" {
			t.Errorf("failed: %v", failed[0])
		}
		if recovered[0]["level"] != "INFO" || recovered[0][outageDurationKey] != 6000.0 {
			t.Errorf("recovered: %v", recovered[0])
		}
	})
}

func TestSaveFailures(t *testing.T) {
	logger, buf := newJSONLogger(slog.LevelInfo)
	_, cache := newTestCache(t)
	for _, tt := range []struct {
		err   error
		kind  any
		level string
	}{
		{errors.New("unavailable"), nil, "ERROR"},
		{context.DeadlineExceeded, nil, "ERROR"},
		{ErrNotInConversation, errNotInConversation, "WARN"},
		{&pgconn.PgError{Code: "23503"}, errUnknownRecipient, "WARN"},
		{&pgconn.PgError{Code: "22P02", Message: "PRIVATE"}, errInvalidValue, "WARN"},
	} {
		p := &PopSocket{logger: logger, Valkey: cache, MessageService: NewMessageService(&funcStore{
			save: func(context.Context, *ipc.Message) (*ipc.Message, error) { return nil, tt.err },
		})}
		p.handleMessages(t.Context(), &Client{UserID: 1, connID: "conn"}, toWireFormat(textMessage(2, "PRIVATE")))
		events := buf.events(t)
		event := events[len(events)-1]
		if event["level"] != tt.level || event[errorTypeKey] != tt.kind || event[userIDKey] != "1" || event[connIDKey] != "conn" {
			t.Errorf("%v: logged %v", tt.err, event)
		}
	}
	if got := len(buf.events(t)); got != 5 {
		t.Errorf("logged %d lines for 5 failures", got)
	}
	if strings.Contains(buf.String(), "PRIVATE") {
		t.Error("logged what the message says")
	}
}

// Everything that goes right isn't worth more than Debug.
func TestMessagesAreNotLogged(t *testing.T) {
	p, buf, dial := startLoggedServer(t, slog.LevelInfo)
	conn := dial(1)
	waitFor(t, "the connection", func() bool { return connections(p, 1) == 1 })
	writeProto(t, conn, textMessage(2, "hi"))
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	for range 3 {
		readFrame(t, conn)
	}
	if got := len(buf.events(t)); got != 1 {
		t.Errorf("logged %d lines, want only that it connected:\n%s", got, buf)
	}
}

// The stores don't know the connection, they get it from the context.
func TestCacheFailureHasConnection(t *testing.T) {
	server, cache := newTestCache(t)
	server.Close()
	database := mock_db.New(t)
	database.SendBatchFunc = func(context.Context, *pgx.Batch) pgx.BatchResults { return &fakeBatch{} }
	shared := captureLogger(t, slog.LevelInfo)
	p := &PopSocket{Valkey: cache, MessageService: NewMessageService(NewMessageStore(cache, database))}
	c := &Client{UserID: 1, connID: "conn", send: make(chan []byte, 1)}
	p.conversations(withLogger(t.Context(), p.clientLogger(c)), c)
	p.conversations(t.Context(), c)
	events := shared.named(t, "conversations cache read failed")
	if len(events) != 2 || len(shared.events(t)) != 2 {
		t.Fatalf("logged %s", shared)
	}
	if events[0]["level"] != "WARN" || events[0][userIDKey] != "1" || events[0][connIDKey] != "conn" {
		t.Errorf("logged %v", events[0])
	}
	if events[1][userIDKey] != "1" {
		t.Errorf("without a connection it logged %v", events[1])
	}
}

func TestRejectedHandshakeIsNotAnError(t *testing.T) {
	logger, buf := newJSONLogger(slog.LevelInfo)
	p := &PopSocket{logger: logger, limits: newLimits()}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), USER_ID_KEY, int32(1)))
	serveWs(p, httptest.NewRecorder(), r)
	p.limits.connections[1] = maxConnections
	serveWs(p, httptest.NewRecorder(), r)
	rejected, limited := buf.named(t, "handshake rejected"), buf.named(t, "connection rejected")
	if len(rejected) != 1 || len(limited) != 1 {
		t.Fatalf("logged %s", buf)
	}
	for _, event := range buf.events(t) {
		if event["level"] != "WARN" || event[userIDKey] != "1" {
			t.Errorf("logged %v", event)
		}
	}
	if limited[0][errorTypeKey] != errTooManyConnections {
		t.Errorf("logged %v", limited[0])
	}
}

// The response is the same for all of them, so only the logs can tell.
func TestSessionFailuresAreVisible(t *testing.T) {
	const sid, discordID = "PRIVATE-sid", "PRIVATE-discord"
	secret, err := testutil.SetRandomTestSecretKey()
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := testutil.CreateSignedCookie(sid, secret)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("database unavailable")
	session := func(data string, expiresIn time.Duration) mock_db.RowFunc {
		return func(dest ...any) error {
			*dest[0].(*string) = sid
			*dest[1].(*[]byte) = []byte(data)
			*dest[2].(*time.Time) = time.Now().Add(expiresIn)
			return nil
		}
	}
	fails := func(err error) mock_db.RowFunc { return func(...any) error { return err } }
	user := session(`{"passport": {"user": {"id": 7}}}`, time.Hour)
	discordUser := session(`{"passport": {"user": {"discordId": "`+discordID+`"}}}`, time.Hour)

	for name, tt := range map[string]struct {
		userID any
		msg    string
		rows   []mock_db.RowFunc
	}{
		"missing":          {rows: []mock_db.RowFunc{fails(pgx.ErrNoRows)}},
		"expired":          {rows: []mock_db.RowFunc{session(`{}`, -time.Hour)}},
		"client left":      {rows: []mock_db.RowFunc{fails(context.Canceled)}},
		"lookup":           {rows: []mock_db.RowFunc{fails(unavailable)}, msg: "session lookup failed"},
		"broken session":   {rows: []mock_db.RowFunc{session(`{"passport": {"user": {"id": 99887766554433}}}`, time.Hour)}, msg: "session lookup failed"},
		"banned":           {rows: []mock_db.RowFunc{user, fails(pgx.ErrNoRows)}},
		"validation":       {rows: []mock_db.RowFunc{user, fails(unavailable)}, msg: "session validation failed", userID: "7"},
		"unknown discord":  {rows: []mock_db.RowFunc{discordUser, fails(pgx.ErrNoRows)}},
		"unlinked discord": {rows: []mock_db.RowFunc{discordUser, fails(nil)}},
		"discord":          {rows: []mock_db.RowFunc{discordUser, fails(unavailable)}, msg: "discord user lookup failed"},
	} {
		t.Run(name, func(t *testing.T) {
			buf := captureLogger(t, slog.LevelInfo)
			database := mock_db.New(t)
			calls := 0
			database.QueryRowFunc = func(context.Context, string, ...any) pgx.Row {
				calls++
				return tt.rows[calls-1]
			}
			sm := NewSessionMiddleware(NewSessionStore(database))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
			w := httptest.NewRecorder()
			sm.ValidateCookie(func(http.ResponseWriter, *http.Request) { t.Error("let in") })(w, r)

			if w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != SESSION_UNAUTHORIZED {
				t.Errorf("responded %d %q", w.Code, w.Body)
			}
			if calls != len(tt.rows) {
				t.Errorf("%d queries, want %d", calls, len(tt.rows))
			}
			events := buf.events(t)
			if tt.msg == "" {
				if len(events) != 0 {
					t.Errorf("logged %s, want nothing", buf)
				}
				return
			}
			if len(events) != 1 || events[0]["msg"] != tt.msg || events[0]["level"] != "ERROR" || events[0][userIDKey] != tt.userID {
				t.Errorf("logged %s, want %q once", buf, tt.msg)
			}
			for _, private := range []string{"PRIVATE", "99887766554433", secret} {
				if strings.Contains(buf.String(), private) {
					t.Errorf("logged a private value: %s", buf)
				}
			}
		})
	}
}
