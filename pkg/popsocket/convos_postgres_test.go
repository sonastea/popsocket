package popsocket

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// poolDB does something after convos are queried, but before they're cached.
type poolDB struct {
	db.DB
	pool    *pgxpool.Pool
	onClose func()
}

func (d *poolDB) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	return &hookedBatch{d.pool.SendBatch(ctx, batch), d.onClose}
}

type hookedBatch struct {
	pgx.BatchResults
	onClose func()
}

func (b *hookedBatch) Close() error {
	defer b.onClose()
	return b.BatchResults.Close()
}

func newConvosPostgres(t *testing.T) (*pgxpool.Pool, *miniredis.Miniredis, valkey.Client) {
	t.Helper()
	pool, _ := newSavePostgres(t)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO "User" VALUES (3, 'third', NULL, NULL);
		INSERT INTO "Conversation" (id, convid) VALUES (1, test_convid('other')), (2, test_convid('self')), (3, test_convid('empty')), (4, test_convid('strangers'));
		INSERT INTO "_ConversationToUser" VALUES (1, 1), (1, 2), (2, 1), (3, 1), (3, 3), (4, 2), (4, 3);
		INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read) VALUES
			(test_convid('other'), 1, 2, 'third', '2026-01-03', false, false),
			(test_convid('other'), 2, 1, 'first', '2026-01-01', false, false),
			(test_convid('other'), 1, 2, 'second', '2026-01-02', false, true),
			(test_convid('other'), 1, 2, 'fourth', '2026-01-03', false, false),
			(test_convid('self'), 1, 1, 'note', '2026-01-01', true, false),
			(test_convid('strangers'), 2, 3, 'private', '2026-01-01', false, false);
	`); err != nil {
		t.Fatal(err)
	}
	server := miniredis.RunT(t)
	cache, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{server.Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	return pool, server, cache
}

func assertConvos(t *testing.T, convos *ipc.ContentConversationsResponse) {
	t.Helper()
	if len(convos.Conversations) != 2 {
		t.Fatalf("got %d conversations, want the 2 with messages: %v", len(convos.Conversations), convos)
	}
	for _, conv := range convos.Conversations {
		want, id, username, unread := []string{"first", "second", "third", "fourth"}, int32(2), "recipient", int32(2)
		if conv.Convid == testConvid("self") {
			want, id, username, unread = []string{"note"}, 1, "sender", 0
		}
		if conv.Id != id || conv.Username != username || conv.Unread != unread || conv.Status != "ACTIVE" {
			t.Errorf("%s: id %d, username %q, unread %d", conv.Convid, conv.Id, conv.Username, conv.Unread)
		}
		if len(conv.Messages) != len(want) {
			t.Fatalf("%s: got messages %v, want %v", conv.Convid, conv.Messages, want)
		}
		for i, msg := range conv.Messages {
			if msg.GetContent() != want[i] || msg.Convid != conv.Convid {
				t.Errorf("%s: message %d = %v, want %q", conv.Convid, i, msg, want[i])
			}
			if _, err := time.Parse(time.RFC3339, msg.CreatedAt); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestConvosPostgres(t *testing.T) {
	pool, server, cache := newConvosPostgres(t)
	store := NewMessageStore(cache, pool)
	p := &PopSocket{MessageService: NewMessageService(store)}
	for _, state := range []string{"miss", "hit"} {
		encoded, err := p.encodedConvos(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		var event ipc.EventMessage
		if err := proto.Unmarshal(encoded, &event); err != nil || event.Event != ipc.EventType_CONVERSATIONS {
			t.Fatalf("%s: %v, %v", state, &event, err)
		}
		assertConvos(t, event.GetRespConvos())
		if ttl := server.TTL(convosKey(1)); ttl != convosTTL {
			t.Errorf("%s: TTL = %v, want %v", state, ttl, convosTTL)
		}
	}
	convos, err := store.Convos(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	assertConvos(t, convos)

	// Earlier versions cached them forever.
	cached, err := server.Get(convosKey(1))
	if err != nil {
		t.Fatal(err)
	}
	server.Del(convosKey(1))
	if err := server.Set(convosKey(1), cached); err != nil {
		t.Fatal(err)
	}
	if ttl := server.TTL(convosKey(1)); ttl != 0 {
		t.Fatalf("TTL = %v, want none", ttl)
	}
	if _, err := store.Convos(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if ttl := server.TTL(convosKey(1)); ttl != convosTTL {
		t.Errorf("TTL of convos without one = %v, want %v", ttl, convosTTL)
	}

	// Something else in the cache is a miss.
	if err := server.Set(convosKey(1), "corrupt"); err != nil {
		t.Fatal(err)
	}
	if convos, err = store.Convos(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	assertConvos(t, convos)

	// So is a cache that doesn't work, rather than an empty inbox.
	server.SetError("ERR unavailable")
	if convos, err = store.Convos(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	assertConvos(t, convos)
}

func TestConvosPostgresEmptyInbox(t *testing.T) {
	pool, _, cache := newConvosPostgres(t)
	p := &PopSocket{MessageService: NewMessageService(NewMessageStore(cache, pool))}
	for range 2 { // From the database, then from the cache
		encoded, err := p.encodedConvos(t.Context(), 999)
		if err != nil {
			t.Fatal(err)
		}
		var event ipc.EventMessage
		// kpoppop waits for a response that has it, even when it's empty.
		if err := proto.Unmarshal(encoded, &event); err != nil || event.GetRespConvos() == nil {
			t.Fatalf("%v, %v", &event, err)
		}
	}
}

func TestConvosPostgresAreNotCachedWhenTheyChange(t *testing.T) {
	pool, server, cache := newConvosPostgres(t)
	p := &PopSocket{Valkey: cache}
	hooked := &poolDB{pool: pool, onClose: func() { p.delConvosCache(t.Context(), 1, 2) }}
	store := NewMessageStore(cache, hooked)
	if _, err := store.Convos(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if server.Exists(convosKey(1)) {
		t.Error("cached convos from before the change")
	}
	hooked.onClose = func() {}
	if _, err := store.Convos(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if !server.Exists(convosKey(1)) {
		t.Error("convos weren't cached")
	}
}

func TestConversationsIncludeMessageDeliveredMeanwhile(t *testing.T) {
	pool, _, cache := newConvosPostgres(t)
	store := NewMessageStore(cache, pool)
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger, Valkey: cache, clients: make(map[int32]map[string]client)}
	c := newClient(context.WithValue(t.Context(), USER_ID_KEY, int32(1)), "conn", nil)
	p.clients[1] = map[string]client{"conn": c}
	reads := 0
	p.messageStore = NewMessageStore(cache, &poolDB{pool: pool, onClose: func() {
		if reads++; reads > 1 {
			return
		}
		msg := saveTestMessage(testConvid("other"))
		msg.From, msg.To = 2, 1
		if _, err := store.Save(t.Context(), msg); err != nil {
			t.Error(err)
		}
		p.delConvosCache(t.Context(), 1, 2)
		p.processRegularMessage(toWireFormat(msg), msg)
	}})
	p.conversations(t.Context(), c)

	<-c.send // The message itself
	var event ipc.EventMessage
	if err := proto.Unmarshal(<-c.send, &event); err != nil {
		t.Fatal(err)
	}
	for _, conv := range event.GetRespConvos().GetConversations() {
		if conv.Convid == testConvid("other") && len(conv.Messages) != 5 {
			t.Errorf("got %d messages, want 5 including the new one", len(conv.Messages))
		}
	}
	if len(c.send) != 0 {
		t.Errorf("%d more responses, want 1", len(c.send))
	}
}

// Messages are encoded in chunks, none of them can get lost or end up in another
// conversation in between two chunks.
func TestConvosPostgresLargeInbox(t *testing.T) {
	pool, _, cache := newConvosPostgres(t)
	sizes := []int{0, 1, 2, 100, 127, 128, 5000, minChunkSize, maxChunkSize + 1}
	contents := make([]string, len(sizes))
	for i, size := range sizes {
		contents[i] = strings.Repeat("é", size/2) + strings.Repeat("a", size%2)
	}
	other, self := testConvid("other"), testConvid("self")
	want := map[string][]string{other: nil, self: nil}
	if _, err := pool.Exec(t.Context(), `DELETE FROM "Message"`); err != nil {
		t.Fatal(err)
	}
	batch := &pgx.Batch{}
	for i := range 300 {
		// One after the other, while they're read by conversation.
		convid, from := other, 2
		if i%3 == 0 {
			convid, from = self, 1
		}
		content := contents[i%7]
		if i%100 == 50 {
			content = contents[7+i/100%2]
		}
		want[convid] = append(want[convid], content)
		batch.Queue(`INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read)
			VALUES ($1, 1, $2, $3, '2026-01-01', $4, false)`, convid, from, content, convid == self)
	}
	if err := pool.SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatal(err)
	}

	convos, err := NewMessageStore(cache, pool).Convos(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(convos.Conversations) != len(want) {
		t.Fatalf("got %d conversations, want %d", len(convos.Conversations), len(want))
	}
	for _, conv := range convos.Conversations {
		want := want[conv.Convid]
		if len(conv.Messages) != len(want) {
			t.Fatalf("%s: got %d messages, want %d", conv.Convid, len(conv.Messages), len(want))
		}
		for i, msg := range conv.Messages {
			if msg.Convid != conv.Convid || msg.GetContent() != want[i] {
				t.Fatalf("%s: message %d of %q has %d bytes, or is different", conv.Convid, i, msg.Convid, len(msg.GetContent()))
			}
		}
	}
}

func TestConvosPostgresLimitedInbox(t *testing.T) {
	pool, _, cache := newConvosPostgres(t)
	// Many at the same time, those are in the order of their id. The oldest one
	// has the highest id.
	if _, err := pool.Exec(t.Context(), `
		DELETE FROM "Message";
		INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read)
			SELECT test_convid('other'), 1, 2, i, '2026-01-01'::timestamptz + i / 40 * interval '1 hour', false, i >= 10 AND i < 118
			FROM generate_series(0, 119) i;
		INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read) VALUES
			(test_convid('other'), 2, 1, 'mine', '2025-01-01', false, false),
			(test_convid('self'), 1, 1, 'note', '2026-01-01', true, false);
	`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		limited     bool
		first, want int
	}{{true, 70, inboxMessages}, {false, 0, 121}} {
		// Another cache for each, it doesn't know which of them it has.
		if err := cache.Do(t.Context(), cache.B().Flushall().Build()).Error(); err != nil {
			t.Fatal(err)
		}
		convos, err := NewMessageStore(cache, pool, WithLimitedInbox(tc.limited)).Convos(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(convos.Conversations) != 2 {
			t.Fatalf("limited %t: got %d conversations, want 2", tc.limited, len(convos.Conversations))
		}
		for _, conv := range convos.Conversations {
			if conv.Convid == testConvid("self") {
				if len(conv.Messages) != 1 || conv.Unread != 0 {
					t.Errorf("limited %t: %d notes, %d unread", tc.limited, len(conv.Messages), conv.Unread)
				}
				continue
			}
			// Also counts the ones that are too old to be in it.
			if len(conv.Messages) != tc.want || conv.Unread != 12 {
				t.Fatalf("limited %t: %d messages, %d unread; want %d, 12", tc.limited, len(conv.Messages), conv.Unread, tc.want)
			}
			messages := conv.Messages
			if !tc.limited {
				if messages[0].GetContent() != "mine" {
					t.Errorf("oldest message = %q", messages[0].GetContent())
				}
				messages = messages[1:]
			}
			for i, msg := range messages {
				if want := strconv.Itoa(tc.first + i); msg.GetContent() != want {
					t.Fatalf("limited %t: message %d = %q, want %q", tc.limited, i, msg.GetContent(), want)
				}
			}
		}
	}
}
