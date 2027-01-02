package popsocket

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
	"google.golang.org/protobuf/proto"
)

const (
	// catchUpPeriod is how long a message can take when it isn't published.
	catchUpPeriod = time.Second

	// maxRecentMessages is how many are looked at in a single query.
	maxRecentMessages = 500

	// startCatchUpTimeout is how long starting waits for messages that are being
	// saved, which don't take longer than saveTimeout.
	startCatchUpTimeout = 15 * time.Second

	// stuckCatchUpTimeout is when to say that a transaction is open for too long. All
	// ids since then are remembered, which makes looking for others slower.
	stuckCatchUpTimeout = time.Minute

	// receivedPeriod is how long an event about an earlier message can come after it.
	receivedPeriod = 2 * maxEventAge

	// missingPeriod and maxMissing are how often messages can be found that should have
	// been published by then, before saying so. An instance that stops can cause one.
	missingPeriod = time.Minute
	maxMissing    = 3
)

// recentMessageStore is a MessageStore that several instances can share.
type recentMessageStore interface {
	// groupID is the same for stores with the same messages, and only for those.
	groupID(ctx context.Context) (string, error)
	// recentMessages returns messages with a higher id than after, except known ones.
	recentMessages(ctx context.Context, after int64, known []int64) (recentMessages, error)
}

type recentMessages struct {
	// unpublished has the ids of messages that are older than publishing one takes.
	unpublished map[int64]struct{}
	// writers are the transactions that can have been saving a message, right before
	// the rest was read.
	writers []string
	// messages are in the order of their ids, at most maxRecentMessages.
	messages []*ipc.Message
	// lastID is the highest one that was given to a message, which can still be saving.
	lastID int64
}

// groupID has the schema too, an application can have several in the same database.
func (ms *messageStore) groupID(ctx context.Context) (id string, err error) {
	err = ms.db.QueryRow(ctx, `
		SELECT concat_ws('-', s.system_identifier, d.oid, c.relnamespace)
		FROM pg_control_system() s, pg_database d, pg_class c
		WHERE d.datname = current_database() AND c.oid = '"Message"'::regclass`).Scan(&id)
	return id, err
}

func (ms *messageStore) recentMessages(ctx context.Context, after int64, known []int64) (recentMessages, error) {
	if known == nil {
		known = []int64{} // NULL isn't the same as none.
	}
	recent := recentMessages{unpublished: make(map[int64]struct{})}
	batch := &pgx.Batch{}
	// Each statement sees what was committed before it, in this order. The default can
	// be something else.
	batch.Queue(`BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY`)
	// This lock is taken before a message gets its id, and kept until others can see
	// the message. Reading doesn't take it, so a backup isn't in here.
	batch.Queue(`
		SELECT coalesce(array_agg(virtualtransaction), '{}')
		FROM pg_locks
		WHERE locktype = 'relation'
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND relation = '"Message"'::regclass
			AND mode = 'RowExclusiveLock'`).
		QueryRow(func(row pgx.Row) error { return row.Scan(&recent.writers) })
	// With a cache, connections give out ids that are lower than the last one.
	batch.Queue(`
		SELECT coalesce(pg_sequence_last_value(seqrelid), 0)
		FROM pg_sequence
		WHERE seqrelid = pg_get_serial_sequence('"Message"', 'id')::regclass
			AND seqcache = 1 AND seqincrement > 0 AND NOT seqcycle`).
		QueryRow(func(row pgx.Row) error {
			err := row.Scan(&recent.lastID)
			if db.IsNoRows(err) {
				return errors.New("the ids of messages have to be from a sequence without a cache")
			}
			return err
		})
	batch.Queue(`
		SELECT m.id, m."convId"::text, m."recipientId", m."userId", m.content, m."createdAt", m."fromSelf",
			m."clientId"::text, coalesce(u.displayname, u.username), u.photo, m."createdAt" < clock_timestamp() - $4::interval
		FROM "Message" m
		JOIN "User" u ON u.id = m."userId"
		WHERE m.id > $1 AND m.id <> ALL($2::bigint[]) AND m."convId" IS NOT NULL
		ORDER BY m.id
		LIMIT $3`, after, known, maxRecentMessages, publishTimeout).
		Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var createdAt time.Time
				var unpublished bool
				m := &ipc.Message{}
				if err := rows.Scan(&m.Id, &m.Convid, &m.To, &m.From, &m.Content, &createdAt, &m.FromSelf, &m.ClientId, &m.FromUser, &m.FromPhoto, &unpublished); err != nil {
					return err
				}
				m.CreatedAt = createdAt.UTC().Format(createdAtFormat)
				if m.FromSelf { // The same as what Save returns.
					m.FromUser, m.FromPhoto = nil, nil
				}
				recent.messages = append(recent.messages, m)
				if unpublished {
					recent.unpublished[m.Id] = struct{}{}
				}
			}
			return rows.Err()
		})
	batch.Queue(`COMMIT`)
	if err := ms.db.SendBatch(ctx, batch).Close(); err != nil {
		return recentMessages{}, err
	}
	return recent, nil
}

// handledMessages knows which messages this instance already delivered, whoever
// they were for.
//
// Ids aren't in the order in which others can see the messages: one with a lower id
// can still be saving. So it remembers every id, until nobody can be saving one
// before it anymore. How long that takes isn't a guess, it goes by the transactions.
type handledMessages struct {
	ids map[int64]struct{}
	// latest is the last message of each conversation, in the order of the inbox.
	latest map[string]messageOrder
	// received and reads are the last message to somebody in a conversation, and the
	// last one that they read. One can overtake the other, from different instances.
	received map[conversationOf]receivedMessage
	reads    map[conversationOf]int64
	// waiting are the transactions that can still have an id up to next. It's nil
	// until it's known who those are.
	waiting map[string]struct{}
	// floor is the highest id of which all before it are handled.
	floor, next int64
	mu          sync.Mutex
}

type conversationOf struct {
	convid string
	userID int32
}

type receivedMessage struct {
	at time.Time
	id int64
}

type messageOrder struct {
	createdAt string
	id        int64
}

func (o messageOrder) before(other messageOrder) bool {
	if o.createdAt != other.createdAt {
		return o.createdAt < other.createdAt
	}
	return o.id < other.id
}

// add reports whether the message is new here, and whether browsers show it wrong:
// when it belongs before one that was already delivered, or was already read.
func (h *handledMessages) add(m *ipc.Message) (isNew, isWrong bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.ids[m.Id]; ok || m.Id <= h.floor {
		return false, false
	}
	h.ids[m.Id] = struct{}{}
	to := conversationOf{m.Convid, m.To}
	h.received[to] = receivedMessage{time.Now(), max(h.received[to].id, m.Id)}
	isWrong = m.Id <= h.reads[to]

	order := messageOrder{m.CreatedAt, m.Id}
	if latest, ok := h.latest[m.Convid]; ok && order.before(latest) {
		return true, true
	}
	h.latest[m.Convid] = order
	return true, isWrong
}

// read reports whether a later message to the reader was already delivered.
func (h *handledMessages) read(read readUpTo) (isWrong bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	by := conversationOf{read.Convid, read.Reader}
	if read.LastID > h.floor {
		h.reads[by] = max(h.reads[by], read.LastID)
	}
	return h.received[by].id > read.LastID
}

// window returns what to look for in the database: what is after the floor, and
// isn't known.
func (h *handledMessages) window() (floor int64, known []int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.floor, slices.AppendSeq(make([]int64, 0, len(h.ids)), maps.Keys(h.ids))
}

// reset forgets everything, messages up to lastID are in the inbox.
func (h *handledMessages) reset(lastID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids, h.latest = make(map[int64]struct{}), make(map[string]messageOrder)
	h.received, h.reads = make(map[conversationOf]receivedMessage), make(map[conversationOf]int64)
	h.floor, h.next, h.waiting = lastID, lastID, nil
}

// advance raises the floor when that is safe, and reports whether it did. Everything
// in recent has to be added already.
func (h *handledMessages) advance(recent recentMessages) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Whoever had an id up to next was a writer when that was the last id. They're in
	// the writers that were read after it, unless they were done by then.
	before := h.waiting
	h.waiting = make(map[string]struct{})
	for _, writer := range recent.writers {
		if _, ok := before[writer]; ok || before == nil {
			h.waiting[writer] = struct{}{}
		}
	}
	if len(h.waiting) > 0 {
		return false
	}
	// They were done before the messages were read, so none of theirs is missing.
	h.floor, h.next, h.waiting = max(h.floor, h.next), recent.lastID, nil
	maps.DeleteFunc(h.ids, func(id int64, _ struct{}) bool { return id <= h.floor })
	maps.DeleteFunc(h.latest, func(_ string, o messageOrder) bool { return o.id <= h.floor })
	maps.DeleteFunc(h.received, func(_ conversationOf, m receivedMessage) bool { return time.Since(m.at) > receivedPeriod })
	maps.DeleteFunc(h.reads, func(_ conversationOf, id int64) bool { return id <= h.floor })
	return true
}

// startCatchUp waits until every message up to the last one can be seen. Whoever
// connects after that has those in their inbox.
func (p *PopSocket) startCatchUp(ctx context.Context, store recentMessageStore) error {
	ctx, cancel := context.WithTimeout(ctx, startCatchUpTimeout)
	defer cancel()
	handled := &p.instances.handled
	first, err := store.recentMessages(ctx, 1<<62, nil)
	if err != nil {
		return fmt.Errorf("failed to find the last message: %w", err)
	}
	handled.reset(first.lastID)
	for {
		recent, err := store.recentMessages(ctx, 1<<62, nil)
		if err != nil {
			return fmt.Errorf("failed to wait for messages that are being saved: %w", err)
		}
		if handled.advance(recent) {
			p.instances.advancedAt = time.Now()
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("messages are still being saved: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// catchUp delivers messages that were saved by another instance, and weren't
// published. It always runs: an instance can't tell that another one couldn't.
func (p *PopSocket) catchUp(ctx context.Context, store recentMessageStore) {
	var failing outage
	ticker := time.NewTicker(catchUpPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for more := true; more && ctx.Err() == nil; {
			var err error
			if more, err = p.catchUpOnce(ctx, store); err != nil {
				failing.failed(ctx, p.log(), "check for missed messages failed", err)
				break
			}
			failing.recovered(ctx, p.log(), "check for missed messages recovered")
		}
	}
}

// catchUpOnce reports whether there can be more.
func (p *PopSocket) catchUpOnce(ctx context.Context, store recentMessageStore) (more bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	in := p.instances
	floor, known := in.handled.window()
	recent, err := store.recentMessages(ctx, floor, known)
	if err != nil {
		return false, err
	}
	if recent.lastID < floor {
		// The database is from a backup, and uses the same ids again.
		defer in.refreshes.everyone()
		return false, p.startCatchUp(ctx, store)
	}

	if len(recent.messages) == maxRecentMessages {
		// It was without the database for a while. This many would disconnect those who
		// can't keep up. They get their inbox instead, like when they connect again:
		// kpoppop gets what is older than that when somebody scrolls up.
		for _, m := range recent.messages {
			if isNew, _ := in.handled.add(m); isNew {
				in.refreshes.addFirst(m.To, m.From)
			}
		}
		return true, nil
	}

	isMissing := false
	for _, m := range recent.messages {
		encoded, err := proto.Marshal(m)
		if err != nil {
			return false, fmt.Errorf("encoding message: %w", err)
		}
		_, unpublished := recent.unpublished[m.Id]
		isMissing = p.deliverOnce(encoded, m) && unpublished || isMissing
	}
	if in.handled.advance(recent) {
		in.advancedAt = time.Now()
		in.stuck.recovered(ctx, p.log(), "messages are saved in time again")
	} else if open := time.Since(in.advancedAt); open > stuckCatchUpTimeout {
		in.stuck.failed(ctx, p.log(), "a message is being saved for too long", fmt.Errorf("transaction is open for %v", open.Round(time.Second)))
	}
	p.checkPublished(ctx, isMissing)
	return false, nil
}

// missingEvents is when messages were found that weren't published, while this
// instance can reach Valkey.
type missingEvents struct {
	outage outage
	at     []time.Time
}

// checkPublished warns when messages of other instances never come from Valkey. The
// other one can use another Valkey or not be able to reach it, nobody would notice.
func (p *PopSocket) checkPublished(ctx context.Context, isMissing bool) {
	in, now := p.instances, time.Now()
	missing := &in.missing
	missing.at = slices.DeleteFunc(missing.at, func(at time.Time) bool { return now.Sub(at) > missingPeriod })
	if isMissing && !p.explainsMissing(ctx, now) {
		missing.at = append(missing.at, now)
	}
	if len(missing.at) >= maxMissing {
		missing.outage.failed(ctx, p.log(), "messages aren't published by another instance", errNotPublished)
	} else if len(missing.at) == 0 {
		missing.outage.recovered(ctx, p.log(), "messages are published by other instances again")
	}
}

var errNotPublished = errors.New("it can't reach Valkey, or REDIS_URL isn't the same")

// explainsMissing reports whether something is or was just wrong here: Valkey doesn't
// respond, or saving took so long that this instance gave up on its own messages.
func (p *PopSocket) explainsMissing(ctx context.Context, now time.Time) bool {
	if now.Sub(time.Unix(0, p.instances.troubleAt.Load())) < missingPeriod {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	return p.Valkey.Do(ctx, p.Valkey.B().Ping().Build()).Error() != nil
}
