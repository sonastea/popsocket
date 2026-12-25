package popsocket

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

type MessageStore interface {
	Convos(ctx context.Context, user_id int32) (*ipc.ContentConversationsResponse, error)
	Save(ctx context.Context, msg *ipc.Message) (*ipc.Message, error)
	UpdateAsRead(ctx context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, error)
}

type MessageService struct {
	messageStore MessageStore
}

type messageStore struct {
	cache valkey.Client
	db    db.DB
}

const CONVERSATION_TTL = 604800 // 7 days in seconds

// ErrNotInConversation is returned when either user isn't in the conversation.
var ErrNotInConversation = errors.New("sender or recipient isn't in the conversation")

// NewMessageService creates a new instance of MessageService.
func NewMessageService(store MessageStore) MessageService {
	return MessageService{
		store,
	}
}

// NewMessageStore creates a new instance of sessionStore.
func NewMessageStore(cache valkey.Client, db db.DB) *messageStore {
	return &messageStore{
		cache: cache,
		db:    db,
	}
}

// Convos retrieves user's conversations and messages in the cache or the database on a cache miss.
func (ms *messageStore) Convos(ctx context.Context, user_id int32) (*ipc.ContentConversationsResponse, error) {
	result, _ := ms.convosInCache(ctx, user_id)
	if result != nil {
		return result, nil
	}

	query := `
        WITH user_conversations AS (
          SELECT DISTINCT c.id, c.convid
          FROM "Conversation" c
          JOIN "_ConversationToUser" cu ON c.id = cu."A"
          WHERE cu."B" = $1
        ),
        conversation_users AS (
          SELECT uc.id, uc.convid, u.id as user_id, u.username, u.displayname, u.photo, u.status
          FROM user_conversations uc
          JOIN "_ConversationToUser" cu ON uc.id = cu."A"
          JOIN "User" u ON cu."B" = u.id
          WHERE u.id != $1
        ),
        conversation_messages AS (
          SELECT c.id, c.convid, m.*
          FROM user_conversations c
          LEFT JOIN "Message" m ON c.convid = m."convId"
        )
        SELECT
          cu.user_id as id, cu.convid, cu.username, cu.displayname, cu.photo, cu.status,
          cm."recipientId", cm."userId", cm.content, cm."createdAt", cm."fromSelf", cm.read
        FROM conversation_users cu
        LEFT JOIN conversation_messages cm ON cu.convid = cm.convid
        ORDER BY cu.id, cm."createdAt" asc
        `

	rows, err := ms.db.Query(ctx, query, user_id)
	if err != nil {
		return nil, fmt.Errorf("querying conversations: %w", err)
	}
	defer rows.Close()

	conversationsMap := make(map[string]*ipc.Conversation)

	for rows.Next() {
		var conv ipc.Conversation
		var msg ipc.Message
		var recipientID, fromUserID *int32
		var createdAt time.Time

		err := rows.Scan(
			&conv.Id,
			&conv.Convid,
			&conv.Username,
			&conv.Displayname,
			&conv.Photo,
			&conv.Status,
			&recipientID,
			&fromUserID,
			&msg.Content,
			&createdAt,
			&msg.FromSelf,
			&msg.Read,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning row: %w", err)
		}

		existingConv, exists := conversationsMap[conv.Convid]
		if !exists {
			conv.Messages = make([]*ipc.Message, 0, 8)
			conv.Unread = 0
			conversationsMap[conv.Convid] = &conv
			existingConv = &conv
		}

		msg.Convid = conv.Convid
		if recipientID != nil {
			msg.To = *recipientID
		}
		if fromUserID != nil {
			msg.From = *fromUserID
		}
		msg.CreatedAt = createdAt.Format(time.RFC3339)
		existingConv.Messages = append(existingConv.Messages, &msg)
		if !msg.Read && !msg.FromSelf && msg.To == user_id {
			existingConv.Unread++
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating conversation rows: %w", err)
	}

	selfQuery := `
		SELECT
				u.id, c.convid, u.username, u.displayname, u.photo, u.status,
				m."recipientId", m."userId", m.content, m."createdAt", m."fromSelf", m.read
		FROM "Conversation" c
		JOIN "_ConversationToUser" cu ON c.id = cu."A"
		JOIN "User" u ON cu."B" = u.id
		LEFT JOIN "Message" m ON c.convid = m."convId"
		WHERE cu."B" = $1 AND (m."fromSelf" = true OR m."fromSelf" IS NULL)
		ORDER BY m."createdAt" asc
		`

	selfRows, err := ms.db.Query(ctx, selfQuery, user_id)
	if err != nil {
		return nil, fmt.Errorf("querying self conversation: %w", err)
	}
	defer selfRows.Close()

	for selfRows.Next() {
		var conv ipc.Conversation
		var msg ipc.Message
		var recipientID, fromUserID *int32
		var createdAt time.Time
		err := selfRows.Scan(
			&conv.Id,
			&conv.Convid,
			&conv.Username,
			&conv.Displayname,
			&conv.Photo,
			&conv.Status,
			&recipientID,
			&fromUserID,
			&msg.Content,
			&createdAt,
			&msg.FromSelf,
			&msg.Read,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning self conversation row: %w", err)
		}

		existingConv, exists := conversationsMap[conv.Convid]
		if !exists {
			conv.Messages = make([]*ipc.Message, 0, 8)
			conv.Unread = 0
			conversationsMap[conv.Convid] = &conv
			existingConv = &conv
		}

		msg.Convid = conv.Convid
		if recipientID != nil {
			msg.To = *recipientID
		}
		if fromUserID != nil {
			msg.From = *fromUserID
		}
		msg.CreatedAt = createdAt.Format(time.RFC3339)
		existingConv.Messages = append(existingConv.Messages, &msg)
	}

	result = &ipc.ContentConversationsResponse{
		Conversations: make([]*ipc.Conversation, 0, len(conversationsMap)),
	}

	for _, conv := range conversationsMap {
		result.Conversations = append(result.Conversations, conv)
	}
	ms.saveConversationSessions(ctx, conversationsMap)
	ms.convosToCache(ctx, result, user_id)

	return result, nil
}

// Save upserts a Conversations between users and adds or updates connected messages to the db.
func (ms *messageStore) Save(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
	// Everything is in one batch, for a single round trip. It isn't in an explicit
	// transaction, but PostgreSQL still rolls back all of it when a statement fails.
	batch := &pgx.Batch{QueuedQueries: make([]*pgx.QueuedQuery, 0, 4)}
	// Waits for anyone else creating it. Statements after this one see theirs.
	batch.Queue(`INSERT INTO "Conversation" (convid) VALUES ($1)
		ON CONFLICT (convid) DO NOTHING`, msg.Convid)

	// Only those who are in a conversation can send to it, and only to each other.
	// Otherwise knowing its id would be enough to join it and read everything.
	// It's in order, so that two users who add each other don't deadlock.
	batch.Queue(`INSERT INTO "_ConversationToUser" ("A", "B")
		SELECT c.id, member.id
		FROM "Conversation" c
		CROSS JOIN LATERAL (
			SELECT ARRAY(SELECT cu."B" FROM "_ConversationToUser" cu WHERE cu."A" = c.id) AS ids
		) AS existing
		CROSS JOIN (VALUES ($2::int), ($3::int)) AS member(id)
		WHERE c.convid = $1
			AND (existing.ids <@ ARRAY[$2::int] OR existing.ids @> ARRAY[$2::int, $3::int])
		ORDER BY member.id
		ON CONFLICT DO NOTHING`, msg.Convid, msg.From, msg.To)

	var saved int64
	batch.Queue(`INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read)
		SELECT c.convid, $2::int, $3::int, $4::text, $5::timestamptz, $6::boolean, $7::boolean
		FROM "Conversation" c
		JOIN "_ConversationToUser" sender ON sender."A" = c.id AND sender."B" = $3::int
		JOIN "_ConversationToUser" recipient ON recipient."A" = c.id AND recipient."B" = $2::int
		WHERE c.convid = $1`,
		msg.Convid, msg.To, msg.From, msg.Content, msg.CreatedAt, msg.FromSelf, msg.Read,
	).Exec(func(tag pgconn.CommandTag) error {
		saved = tag.RowsAffected()
		return nil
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
	if saved == 0 {
		return nil, ErrNotInConversation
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

// UpdateAsRead updates the message's read status in the `ContentMarkAsRead` as read in the database.
func (ms *messageStore) UpdateAsRead(ctx context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, error) {
	query := `
    UPDATE "Message"
    SET read = true
    WHERE "convId" = $1 AND "recipientId" = $2 AND "userId" = $3 AND read = false
  `

	_, err := ms.db.Exec(ctx, query, msg.Convid, msg.To, msg.From)
	if err != nil {
		return &ipc.ContentMarkAsReadResponse{}, err
	}

	return &ipc.ContentMarkAsReadResponse{
		Convid: msg.Convid,
		Unread: 0,
		To:     msg.To,
		Read:   true,
	}, nil
}

// convosInCache retrieves convos in the cache and returns nil on a cache miss.
func (ms *messageStore) convosInCache(ctx context.Context, user_id int32) (*ipc.ContentConversationsResponse, error) {
	bd, err := ms.cache.Do(ctx, ms.cache.B().Get().Key(convosKey(user_id)).Build()).AsBytes()
	if err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, nil
		}
		Logger().Error(fmt.Sprintf("Error retrieving convos in cache: %v", err))
	}

	res := &ipc.ContentConversationsResponse{}
	err = proto.Unmarshal(bd, res)
	if err != nil {
		return nil, errors.New("error unmarshalling convos from cache")
	}

	return res, nil
}

// saveConversationSessions saves each conversation's user id as a hashed key
// to the cache, batched into a single DoMulti round trip instead of one
// command per conversation.
// This is a leftover implementation from the nestjs implementation.
func (ms *messageStore) saveConversationSessions(ctx context.Context, conversations map[string]*ipc.Conversation) {
	if len(conversations) == 0 {
		return
	}

	cmds := make([]valkey.Completed, 0, len(conversations))
	for _, conv := range conversations {
		cmds = append(cmds, ms.cache.B().Hset().
			Key("convosession:"+strconv.FormatInt(int64(conv.Id), 10)).
			FieldValue().FieldValue("id", strconv.FormatInt(int64(conv.Id), 10)).
			Build())
	}
	ms.cache.DoMulti(ctx, cmds...)
}

// convosToCache saves the response from `Convos` to the cache for faster retrieval.
func (ms *messageStore) convosToCache(ctx context.Context, convosResp *ipc.ContentConversationsResponse, user_id int32) {
	bd, _ := proto.Marshal(convosResp)
	ms.cache.Do(
		ctx,
		ms.cache.B().Set().Key(convosKey(user_id)).Value(string(bd)).Build(),
	)
}

// toWireFormat simply serializes the ipc messages to wire-format in []byte.
func toWireFormat(msg proto.Message) []byte {
	b, err := proto.Marshal(msg)
	if err != nil {
		Logger().Error("[PARSE REG ERROR] " + err.Error())
		return nil
	}

	return b
}
