package popsocket

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type MessageStore interface {
	Convos(ctx context.Context, user_id int32) (*ipc.ContentConversationsResponse, error)
	// Save returns ErrAlreadySaved and the earlier message when the sender already
	// has one with this client id.
	Save(ctx context.Context, msg *ipc.Message) (*ipc.Message, error)
	// UpdateAsRead is for messages up to LastId, or all of them when that's 0.
	UpdateAsRead(ctx context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, ReadUpdate, error)
	// InConversation reports whether both users are in the conversation.
	InConversation(ctx context.Context, convid string, userID, otherID int32) (bool, error)
}

// ReadUpdate is what marking messages as read did.
type ReadUpdate struct {
	// LastSeen is the id of the latest message that wasn't read yet, or 0 when there
	// is none that the sender can know about.
	LastSeen int64
	// LastRead is the same, also when the sender can't know about it.
	LastRead int64
}

type MessageService struct {
	messageStore MessageStore
}

type messageStore struct {
	db db.DB
	// flights has the convos that are being queried.
	flights convosFlights
	// limitInbox is whether convos only have the latest inboxMessages each.
	limitInbox bool
}

// inboxMessages is how many messages of each conversation are in a limited inbox.
// kpoppop gets older ones by itself, unless there are fewer than this.
const inboxMessages = 50

// ErrNotInConversation is returned when either user isn't in the conversation.
var ErrNotInConversation = errors.New("sender or recipient isn't in the conversation")

// ErrAlreadySaved is returned when somebody sends a message again that was saved the
// first time, which they didn't hear about.
var ErrAlreadySaved = errors.New("message was already saved")

// NewMessageService creates a new instance of MessageService.
func NewMessageService(store MessageStore) MessageService {
	return MessageService{
		store,
	}
}

type messageStoreOption func(ms *messageStore)

// WithLimitedInbox leaves older messages out of convos. Only for a kpoppop that
// gets those when somebody scrolls up, others can't show them anymore.
func WithLimitedInbox(limited bool) messageStoreOption {
	return func(ms *messageStore) { ms.limitInbox = limited }
}

// NewMessageStore creates a new instance of messageStore.
func NewMessageStore(db db.DB, opts ...messageStoreOption) *messageStore {
	ms := &messageStore{db: db}
	for _, opt := range opts {
		opt(ms)
	}
	return ms
}

// Convos retrieves the user's conversations and messages.
func (ms *messageStore) Convos(ctx context.Context, user_id int32) (*ipc.ContentConversationsResponse, error) {
	encoded, err := ms.encodedConvos(ctx, user_id)
	if err != nil {
		return nil, err
	}
	result := &ipc.ContentConversationsResponse{}
	if err := proto.Unmarshal(encoded, result); err != nil {
		return nil, fmt.Errorf("decoding conversations: %w", err)
	}
	return result, nil
}

// encodedConvos is Convos in wire-format. It's shared with others that ask for them,
// and can't be changed.
//
// Nothing else keeps them: an instance that can't reach Valkey couldn't tell others
// that what they have is old.
func (ms *messageStore) encodedConvos(ctx context.Context, userID int32) ([]byte, error) {
	return ms.flights.do(ctx, userID, func(ctx context.Context) ([]byte, error) {
		return ms.queryConvos(ctx, userID)
	})
}

// Field numbers of ContentConversationsResponse and Conversation.
const (
	conversationsField protowire.Number = 1
	messagesField      protowire.Number = 7
)

// Encoded messages are put together in chunks, which are larger for an inbox that
// turns out to be large.
const (
	minChunkSize = 4 << 10
	maxChunkSize = 256 << 10
)

// queriedConvo is a conversation of which the messages are already encoded.
type queriedConvo struct {
	*ipc.Conversation
	// messages are parts of chunks, with any number of messages in each.
	messages [][]byte
	size     int
	// showSeen is whether both of them show when they've seen messages.
	showSeen bool
}

// queryConvos retrieves user's conversations and messages in the database, as a
// ContentConversationsResponse in wire-format. Messages are encoded as they
// come in, an inbox can have too many to decode all of them first.
func (ms *messageStore) queryConvos(ctx context.Context, userID int32) ([]byte, error) {
	batch := &pgx.Batch{}
	// All from the same moment. Otherwise a message could be counted as unread without
	// being in there, and be counted again when it's delivered.
	batch.Queue(`BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY`)
	// The first user of each conversation is who it's with, which is only the
	// user themselves when nobody else is in it.
	batch.Queue(`
		SELECT c.convid, u.id, u.username, u.displayname, u.photo, u.status, u."showSeen" AND self."showSeen"
		FROM "_ConversationToUser" me
		JOIN "User" self ON self.id = me."B"
		JOIN "Conversation" c ON c.id = me."A"
		JOIN "_ConversationToUser" other ON other."A" = c.id
		JOIN "User" u ON u.id = other."B"
		WHERE me."B" = $1
		ORDER BY c.id, u.id = $1, u.id`, userID)
	var limit *int // Without one, it's all of them.
	if ms.limitInbox {
		limit = new(inboxMessages)
	}
	batch.Queue(`
		SELECT m."convId", m.id, m."recipientId", m."userId", m.content, m."createdAt", m."fromSelf", m.read,
			CASE WHEN m."userId" = $1 THEN m."clientId"::text END
		FROM "_ConversationToUser" me
		JOIN "Conversation" c ON c.id = me."A"
		CROSS JOIN LATERAL (
			SELECT * FROM "Message" WHERE "convId" = c.convid
			ORDER BY "createdAt" DESC, id DESC LIMIT $2::int
		) m
		WHERE me."B" = $1
		ORDER BY m."convId", m."createdAt", m.id`, userID, limit)
	// Not only of the messages above, older ones can be unread too.
	batch.Queue(`
		SELECT "convId", count(*)
		FROM "Message"
		WHERE "recipientId" = $1 AND read = false AND "fromSelf" = false
		GROUP BY "convId"`, userID)
	batch.Queue(`COMMIT`)
	results := ms.db.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()

	if _, err := results.Exec(); err != nil {
		return nil, fmt.Errorf("beginning: %w", err)
	}
	rows, err := results.Query()
	if err != nil {
		return nil, fmt.Errorf("querying conversations: %w", err)
	}
	var convos []*queriedConvo
	// By the id as PostgreSQL sends it, to not decode it again for every message.
	byConvid := make(map[string]*queriedConvo)
	for rows.Next() {
		conv := &queriedConvo{Conversation: &ipc.Conversation{}}
		if err := rows.Scan(&conv.Convid, &conv.Id, &conv.Username, &conv.Displayname, &conv.Photo, &conv.Status, &conv.showSeen); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning conversation: %w", err)
		}
		if convid := rows.RawValues()[0]; byConvid[string(convid)] == nil {
			byConvid[string(convid)] = conv
			convos = append(convos, conv)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating conversations: %w", err)
	}

	rows, err = results.Query()
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	defer rows.Close()
	var (
		chunk     []byte
		last      *queriedConvo
		msg       ipc.Message
		content   pgtype.Text
		clientID  pgtype.Text
		createdAt time.Time
	)
	row := []any{nil, &msg.Id, &msg.To, &msg.From, &content, &createdAt, &msg.FromSelf, &msg.Read, &clientID}
	for rows.Next() {
		if err := rows.Scan(row...); err != nil {
			return nil, fmt.Errorf("scanning message: %w", err)
		}
		conv := byConvid[string(rows.RawValues()[0])]
		// A conversation can have been started in between the two queries. In the
		// one with only the user, messages from others aren't notes to themselves.
		if conv == nil || conv.Id == userID && !msg.FromSelf {
			continue
		}
		if msg.From == userID && !conv.showSeen {
			msg.Read = false
		}
		msg.Convid = conv.Convid
		msg.Content = nil
		if content.Valid {
			msg.Content = &content.String
		}
		msg.ClientId = nil
		if clientID.Valid {
			msg.ClientId = &clientID.String
		}
		msg.CreatedAt = createdAt.Format(time.RFC3339)

		msgSize := proto.Size(&msg)
		size := protowire.SizeTag(messagesField) + protowire.SizeBytes(msgSize)
		if cap(chunk)-len(chunk) < size {
			chunk = make([]byte, 0, max(size, minChunkSize, min(2*cap(chunk), maxChunkSize)))
			last = nil
		}
		start := len(chunk)
		chunk = protowire.AppendTag(chunk, messagesField, protowire.BytesType)
		chunk = protowire.AppendVarint(chunk, uint64(msgSize))
		if chunk, err = (proto.MarshalOptions{UseCachedSize: true}).MarshalAppend(chunk, &msg); err != nil {
			return nil, fmt.Errorf("encoding message: %w", err)
		}
		if conv == last {
			// It's right after the previous message.
			part := &conv.messages[len(conv.messages)-1]
			*part = (*part)[:len(*part)+size]
		} else {
			conv.messages = append(conv.messages, chunk[start:])
		}
		conv.size += size
		last = conv
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating messages: %w", err)
	}

	unread, err := results.Query()
	if err != nil {
		return nil, fmt.Errorf("querying unread messages: %w", err)
	}
	defer unread.Close()
	for unread.Next() {
		var count int32
		if err := unread.Scan(nil, &count); err != nil {
			return nil, fmt.Errorf("scanning unread messages: %w", err)
		}
		// Like above, those of others aren't in the one with only the user.
		if conv := byConvid[string(unread.RawValues()[0])]; conv != nil && conv.Id != userID {
			conv.Unread = count
		}
	}
	if err := unread.Err(); err != nil {
		return nil, fmt.Errorf("iterating unread messages: %w", err)
	}

	// kpoppop sorts by the latest message, so there has to be one.
	convos = slices.DeleteFunc(convos, func(conv *queriedConvo) bool { return len(conv.messages) == 0 })
	size := 0
	for _, conv := range convos {
		conv.size += proto.Size(conv.Conversation)
		size += protowire.SizeTag(conversationsField) + protowire.SizeBytes(conv.size)
	}
	encoded := make([]byte, 0, size)
	for _, conv := range convos {
		encoded = protowire.AppendTag(encoded, conversationsField, protowire.BytesType)
		encoded = protowire.AppendVarint(encoded, uint64(conv.size))
		if encoded, err = (proto.MarshalOptions{UseCachedSize: true}).MarshalAppend(encoded, conv.Conversation); err != nil {
			return nil, fmt.Errorf("encoding conversation: %w", err)
		}
		// Fields can be in any order, so these can come after the others.
		for _, part := range conv.messages {
			encoded = append(encoded, part...)
		}
	}
	return encoded, nil
}

// savedAt is the clock of the database. The inbox is in this order, and the clocks
// of several servers are never exactly the same.
const savedAt = `date_trunc('milliseconds', clock_timestamp())`

// createdAtFormat always has the same length, so that it sorts as text.
const createdAtFormat = "2006-01-02T15:04:05.000Z"

// Save adds a message to its conversation, which is started when there is none yet.
func (ms *messageStore) Save(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
	// Everything is in one batch, for a single round trip. It isn't in an explicit
	// transaction, but PostgreSQL still rolls back all of it when a statement fails.
	batch := &pgx.Batch{QueuedQueries: make([]*pgx.QueuedQuery, 0, 5)}
	var insert *pgx.QueuedQuery
	if msg.Convid == "" {
		insert = queueFirstMessage(batch, msg)
	} else {
		insert = queueMessage(batch, msg)
	}
	saved := false
	insert.QueryRow(func(row pgx.Row) error {
		var createdAt time.Time
		err := row.Scan(&msg.Id, &msg.Convid, &createdAt)
		saved = err == nil
		if db.IsNoRows(err) {
			return nil
		}
		if saved {
			msg.CreatedAt = createdAt.UTC().Format(createdAtFormat)
		}
		return err
	})

	var displayName, photo, username *string
	if !msg.FromSelf {
		batch.Queue(`
			SELECT displayname, photo, username
			FROM "User" WHERE id = $1`, msg.From).QueryRow(func(row pgx.Row) error {
			// The message is saved, even without a name.
			if err := row.Scan(&displayName, &photo, &username); !db.IsNoRows(err) {
				return err
			}
			return nil
		})
	}

	if err := ms.db.SendBatch(ctx, batch).Close(); err != nil {
		return nil, err
	}
	if !saved {
		return ms.savedBefore(ctx, msg)
	}

	if !msg.FromSelf {
		msg.FromPhoto = photo
		msg.FromUser = displayName
		if msg.FromUser == nil {
			msg.FromUser = username
		}
	}

	return msg, nil
}

// savedBefore is for a message that wasn't inserted. Not in the same batch, as nearly
// all of them are. It sees everything that the insert had to wait for.
func (ms *messageStore) savedBefore(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
	if msg.ClientId == nil {
		return nil, ErrNotInConversation
	}
	var createdAt time.Time
	saved := &ipc.Message{From: msg.From, ClientId: msg.ClientId}
	err := ms.db.QueryRow(ctx, `
		SELECT m.id, m."convId"::text, m."recipientId", m.content, m."createdAt", m."fromSelf",
			coalesce(u.displayname, u.username), u.photo
		FROM "Message" m
		JOIN "User" u ON u.id = m."userId"
		WHERE m."userId" = $1 AND m."clientId" = $2::uuid AND m."convId" IS NOT NULL`,
		msg.From, msg.ClientId).
		Scan(&saved.Id, &saved.Convid, &saved.To, &saved.Content, &createdAt, &saved.FromSelf, &saved.FromUser, &saved.FromPhoto)
	if db.IsNoRows(err) {
		return nil, ErrNotInConversation
	}
	if err != nil {
		return nil, fmt.Errorf("finding the message that was saved before: %w", err)
	}
	saved.CreatedAt = createdAt.UTC().Format(createdAtFormat)
	if saved.FromSelf { // The same as what Save returns.
		saved.FromUser, saved.FromPhoto = nil, nil
	}
	return saved, ErrAlreadySaved
}

// queueMessage is for a message with a convid, and returns the query that inserts
// it. That doesn't have a row when one of them isn't in the conversation, or when the
// sender already has one with this client id.
func queueMessage(batch *pgx.Batch, msg *ipc.Message) *pgx.QueuedQuery {
	// Waits for anyone else creating it. Statements after this one see theirs.
	batch.Queue(`INSERT INTO "Conversation" (convid) VALUES ($1)
		ON CONFLICT (convid) DO NOTHING`, msg.Convid)

	// Only when nobody is in it yet, messages don't have to wait for each other after
	// that. Whoever waits for it here sees who was added in the next statement.
	batch.Queue(`SELECT FROM "Conversation" c
		WHERE c.convid = $1
			AND NOT EXISTS (SELECT FROM "_ConversationToUser" WHERE "A" = c.id)
		FOR NO KEY UPDATE`, msg.Convid)

	// Only those who are in a conversation can send to it, and only to each other.
	// Nobody is ever added to one that has somebody in it, they could read everything
	// that was said before. That includes notes to yourself.
	batch.Queue(`INSERT INTO "_ConversationToUser" ("A", "B")
		SELECT c.id, member.id
		FROM "Conversation" c
		CROSS JOIN (VALUES ($2::int), ($3::int)) AS member(id)
		WHERE c.convid = $1
			AND NOT EXISTS (SELECT FROM "_ConversationToUser" WHERE "A" = c.id)
		ON CONFLICT DO NOTHING`, msg.Convid, msg.From, msg.To)

	return batch.Queue(
		`INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read, "clientId")
		SELECT c.convid, $2::int, $3::int, $4::text, `+savedAt+`, $5::boolean, $6::boolean, $7::uuid
		FROM "Conversation" c
		JOIN "_ConversationToUser" sender ON sender."A" = c.id AND sender."B" = $3::int
		JOIN "_ConversationToUser" recipient ON recipient."A" = c.id AND recipient."B" = $2::int
		WHERE c.convid = $1
		ON CONFLICT ("userId", "clientId") DO NOTHING
		RETURNING id, "convId"::text, "createdAt"`,
		msg.Convid, msg.To, msg.From, msg.Content, msg.FromSelf, msg.Read, msg.ClientId,
	)
}

// queueFirstMessage is for a message without a convid, and returns the query that
// inserts it. It's for the conversation both users already have, or else a new one:
// they can send several messages before they know it.
func queueFirstMessage(batch *pgx.Batch, msg *ipc.Message) *pgx.QueuedQuery {
	// Statements after this one see what somebody else did while it waited.
	batch.Queue(`SELECT pg_advisory_xact_lock(least($1::int, $2::int), greatest($1::int, $2::int))`, msg.From, msg.To)
	const between = `
		SELECT c.id, c.convid
		FROM "_ConversationToUser" me
		JOIN "Conversation" c ON c.id = me."A"
		WHERE me."B" = $1::int
			AND EXISTS (SELECT FROM "_ConversationToUser" WHERE "A" = c.id AND "B" = $2::int)
			AND NOT EXISTS (SELECT FROM "_ConversationToUser" WHERE "A" = c.id AND "B" NOT IN ($1::int, $2::int))`
	batch.Queue(`WITH created AS (
			INSERT INTO "Conversation" (convid) SELECT $3 WHERE NOT EXISTS (`+between+`) RETURNING id
		)
		INSERT INTO "_ConversationToUser" ("A", "B")
		SELECT created.id, member.id FROM created, (SELECT $1::int UNION SELECT $2::int) AS member(id)`,
		msg.From, msg.To, uuid.NewString())
	return batch.Queue(
		`INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read, "clientId")
		SELECT existing.convid, $2::int, $1::int, $3::text, `+savedAt+`, $4::boolean, $5::boolean, $6::uuid
		FROM (`+between+`) AS existing
		ORDER BY existing.id LIMIT 1
		ON CONFLICT ("userId", "clientId") DO NOTHING
		RETURNING id, "convId"::text, "createdAt"`,
		msg.From, msg.To, msg.Content, msg.FromSelf, msg.Read, msg.ClientId,
	)
}

// UpdateAsRead updates the message's read status in the `ContentMarkAsRead` as read in the database.
func (ms *messageStore) UpdateAsRead(ctx context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, ReadUpdate, error) {
	// It's updated either way, also when the rest doesn't use it.
	query := `
    WITH updated AS (
      UPDATE "Message"
      SET read = true
      WHERE "convId" = $1 AND "recipientId" = $2 AND "userId" = $3 AND read = false
        AND ($4::bigint = 0 OR id <= $4::bigint)
      RETURNING id
    )
    SELECT
      coalesce(max(id) FILTER (
        WHERE NOT EXISTS (SELECT FROM "User" WHERE id IN ($2, $3) AND NOT "showSeen")
      ), 0),
      coalesce(max(id), 0),
      -- Counted like in the inbox. It doesn't see what was just updated.
      (SELECT count(*) FROM "Message"
        WHERE $4::bigint <> 0 AND id > $4::bigint
          AND "convId" = $1 AND "recipientId" = $2 AND read = false AND "fromSelf" = false)
    FROM updated
  `

	var (
		update ReadUpdate
		unread int32
	)
	if err := ms.db.QueryRow(ctx, query, msg.Convid, msg.To, msg.From, msg.LastId).
		Scan(&update.LastSeen, &update.LastRead, &unread); err != nil {
		return &ipc.ContentMarkAsReadResponse{}, ReadUpdate{}, err
	}

	return &ipc.ContentMarkAsReadResponse{
		Convid: msg.Convid,
		Unread: unread,
		To:     msg.To,
		Read:   true,
		LastId: msg.LastId,
	}, update, nil
}

// InConversation reports whether both users are in the conversation.
func (ms *messageStore) InConversation(ctx context.Context, convid string, userID, otherID int32) (bool, error) {
	var found bool
	err := ms.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM "Conversation" c
			JOIN "_ConversationToUser" a ON a."A" = c.id AND a."B" = $2
			JOIN "_ConversationToUser" b ON b."A" = c.id AND b."B" = $3
			WHERE c.convid = $1
		)`, convid, userID, otherID).Scan(&found)
	return found, err
}
