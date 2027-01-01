package popsocket

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// testInstances share a database and Valkey, like they do in production.
type testInstances struct {
	pool   *pgxpool.Pool
	valkey *miniredis.Miniredis
	conns  int
}

func newTestInstances(t *testing.T) *testInstances {
	t.Helper()
	pool, server, _ := newConvosPostgres(t)
	if _, err := pool.Exec(t.Context(), `TRUNCATE "Conversation" CASCADE; TRUNCATE "Message"`); err != nil {
		t.Fatal(err)
	}
	return &testInstances{pool: pool, valkey: server}
}

func (ti *testInstances) client(t *testing.T) valkey.Client {
	t.Helper()
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{ti.valkey.Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

// prepare returns an instance that doesn't do anything by itself yet.
func (ti *testInstances) prepare(t *testing.T) *PopSocket {
	t.Helper()
	logger, _ := newTestLogger()
	publisher := ti.client(t)
	p := &PopSocket{
		logger: logger, Valkey: publisher, clients: make(map[int32]map[string]client),
		MessageService: NewMessageService(NewMessageStore(ti.pool)),
		instances:      newInstances(ti.client(t)),
	}
	p.instances.handled.reset(0)
	p.instances.channel = "prepared"
	return p
}

func (ti *testInstances) start(t *testing.T) *PopSocket {
	t.Helper()
	p := ti.prepare(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		p.instances.running.Wait()
	})
	before := ti.subscribers()
	if err := p.joinInstances(t.Context(), ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it subscribes", func() bool {
		return ti.subscribers() > before
	})
	return p
}

func (ti *testInstances) subscribers() (n int) {
	for _, subscribed := range ti.valkey.PubSubNumSub(ti.valkey.PubSubChannels("")...) {
		n += subscribed
	}
	return n
}

func (ti *testInstances) connect(t *testing.T, p *PopSocket, userID int32) *Client {
	t.Helper()
	ti.conns++
	c := newClient(t.Context(), strconv.Itoa(ti.conns), nil)
	c.UserID = userID
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients[userID] == nil {
		p.clients[userID] = make(map[string]client)
	}
	p.clients[userID][c.connID] = c
	return c
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// nextMessage and nextEvent skip everything else.
func nextMessage(t *testing.T, c *Client) *ipc.Message {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case data := <-c.send:
			m := &ipc.Message{}
			if !hasEventField(data) && proto.Unmarshal(data, m) == nil {
				return m
			}
		case <-timeout:
			t.Fatal("no message")
		}
	}
}

func nextEvent(t *testing.T, c *Client, want ipc.EventType) *ipc.EventMessage {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case data := <-c.send:
			e := &ipc.EventMessage{}
			if hasEventField(data) && proto.Unmarshal(data, e) == nil && e.Event == want {
				return e
			}
		case <-timeout:
			t.Fatalf("no %s", want)
		}
	}
}

func inboxOf(t *testing.T, e *ipc.EventMessage) (contents []string) {
	t.Helper()
	for _, conv := range e.GetRespConvos().GetConversations() {
		for _, m := range conv.Messages {
			contents = append(contents, m.GetContent())
		}
	}
	return contents
}

func TestInstancesDeliverToEachOther(t *testing.T) {
	ti := newTestInstances(t)
	a, b := ti.start(t), ti.start(t)
	sender, otherTab, recipient := ti.connect(t, a, 1), ti.connect(t, b, 1), ti.connect(t, b, 2)

	start := time.Now()
	a.handleMessages(t.Context(), sender, textTo(2, "", "hi"))
	got := nextMessage(t, recipient)
	if took := time.Since(start); took > catchUpPeriod/2 {
		t.Errorf("took %v, which isn't from being published", took)
	}
	sent, copied := nextMessage(t, sender), nextMessage(t, otherTab)
	if got.GetContent() != "hi" || !proto.Equal(got, sent) || !proto.Equal(got, copied) {
		t.Errorf("recipient got %v, sender %v, other tab %v", got, sent, copied)
	}

	a.handleMessages(t.Context(), sender, toWireFormat(&ipc.EventMessage{
		Event:   ipc.EventType_TYPING,
		Content: &ipc.EventMessage_Typing{Typing: &ipc.ContentTyping{Convid: got.Convid, To: 2, From: 1, Typing: true}},
	}))
	if typing := nextEvent(t, recipient, ipc.EventType_TYPING).GetTyping(); typing.From != 1 || !typing.Typing {
		t.Errorf("typing = %v", typing)
	}

	markAsRead(t, b, recipient, got.Convid, 1)
	if seen := nextEvent(t, sender, ipc.EventType_SEEN).GetSeen(); seen.LastId != got.Id || seen.By != 2 {
		t.Errorf("seen = %v, want %d", seen, got.Id)
	}

	// Each of them still looks in the database, and already has it.
	time.Sleep(2*catchUpPeriod + catchUpPeriod/2)
	for name, c := range map[string]*Client{"sender": sender, "other tab": otherTab, "recipient": recipient} {
		for len(c.send) > 0 {
			if data := <-c.send; !hasEventField(data) {
				t.Errorf("%s got a message again", name)
			}
		}
	}
}

func TestInstancesWithoutValkey(t *testing.T) {
	ti := newTestInstances(t)
	a, b := ti.start(t), ti.start(t)
	sender, recipient := ti.connect(t, a, 1), ti.connect(t, b, 2)
	a.handleMessages(t.Context(), sender, textTo(2, "", "before"))
	convid := nextMessage(t, recipient).Convid

	ti.valkey.Close()
	for i := range 3 {
		a.handleMessages(t.Context(), sender, textTo(2, convid, strconv.Itoa(i)))
	}
	var last *ipc.Message
	for i := range 3 {
		if last = nextMessage(t, recipient); last.GetContent() != strconv.Itoa(i) {
			t.Errorf("message %d = %q", i, last.GetContent())
		}
	}
	markAsRead(t, b, recipient, convid, 1)
	time.Sleep(catchUpPeriod)
	for len(sender.send) > 0 {
		<-sender.send
	}

	if err := ti.valkey.Restart(); err != nil {
		t.Fatal(err)
	}
	// What was seen in the meantime is in the inbox that everyone gets.
	for _, conv := range nextEvent(t, sender, ipc.EventType_CONVERSATIONS).GetRespConvos().Conversations {
		for _, m := range conv.Messages {
			if !m.Read {
				t.Errorf("%q isn't seen after the outage", m.GetContent())
			}
		}
	}
	eventually(t, "both subscribe again", func() bool {
		return ti.subscribers() == 2
	})
	a.handleMessages(t.Context(), sender, textTo(2, convid, "after"))
	if got := nextMessage(t, recipient).GetContent(); got != "after" {
		t.Errorf("got %q after the outage", got)
	}
}

// saveSlowly takes the id of a message, and saves it when finish is called.
func (ti *testInstances) saveSlowly(t *testing.T, convid, content string) (id int64, finish func()) {
	t.Helper()
	tx, err := ti.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err := tx.QueryRow(t.Context(), `INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt")
		VALUES ($1, 2, 1, $2, date_trunc('milliseconds', clock_timestamp())) RETURNING id`, convid, content).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id, func() {
		t.Helper()
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// Messages with a higher id can be there first, for however long.
func TestCatchUpWaitsForMessagesThatAreBeingSaved(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	store := p.messageStore.(recentMessageStore)
	recipient := ti.connect(t, p, 2)
	first := saveTestMessage("")
	if _, err := p.messageStore.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	slowID, finish := ti.saveSlowly(t, first.Convid, "slow")
	second := saveTestMessage(first.Convid)
	if _, err := p.messageStore.Save(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if second.Id < slowID {
		t.Fatalf("ids are %d and %d", slowID, second.Id)
	}
	check := func() {
		t.Helper()
		if more, err := p.catchUpOnce(t.Context(), store); err != nil || more {
			t.Fatalf("more = %t, %v", more, err)
		}
	}
	for range 5 {
		check()
	}
	if floor, _ := p.instances.handled.window(); floor >= slowID {
		t.Errorf("the floor is %d, while %d is still being saved", floor, slowID)
	}
	finish()
	check()
	for _, want := range []int64{first.Id, second.Id, slowID} {
		if got := nextMessage(t, recipient).Id; got != want {
			t.Errorf("got %d, want %d", got, want)
		}
	}
	// The browser has it last now, which isn't where it belongs.
	if userID, ok := p.instances.refreshes.first.take(); !ok || userID != 1 && userID != 2 {
		t.Errorf("nobody gets their inbox in the right order")
	}

	for range 2 {
		check()
	}
	floor, known := p.instances.handled.window()
	if floor != second.Id || len(known) != 0 {
		t.Errorf("floor = %d with %v, want %d and nothing", floor, known, second.Id)
	}
	if len(recipient.send) != 0 {
		t.Errorf("%d more", len(recipient.send))
	}
}

// Without waiting, nobody would deliver it: it's not in the inbox of whoever
// connects, and the instance thinks that it is.
func TestStartWaitsForMessagesThatAreBeingSaved(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	first := saveTestMessage("")
	if _, err := p.messageStore.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	_, finish := ti.saveSlowly(t, first.Convid, "slow")
	if _, err := p.messageStore.Save(t.Context(), saveTestMessage(first.Convid)); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { started <- p.startCatchUp(t.Context(), p.messageStore.(recentMessageStore)) }()
	select {
	case err := <-started:
		t.Fatalf("started before it was saved: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	finish()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

// One that was without the database for a while, or for which the ids start again.
func TestCatchUpWithManyMessages(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	store := p.messageStore.(recentMessageStore)
	recipient := ti.connect(t, p, 2)
	first := saveTestMessage("")
	if _, err := p.messageStore.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := ti.pool.Exec(t.Context(), `INSERT INTO "Message" ("convId", "recipientId", "userId", content)
		SELECT $1, 2, 1, i::text FROM generate_series(1, $2::int) i`, first.Convid, maxRecentMessages); err != nil {
		t.Fatal(err)
	}
	if more, err := p.catchUpOnce(t.Context(), store); err != nil || !more {
		t.Fatalf("more = %t, %v", more, err)
	}
	if len(recipient.send) != 0 {
		t.Errorf("%d were delivered one by one", len(recipient.send))
	}
	if more, err := p.catchUpOnce(t.Context(), store); err != nil || more || len(recipient.send) != 1 {
		t.Errorf("more = %t, %v, and %d delivered", more, err, len(recipient.send))
	}
	if n := len(p.instances.refreshes.first.takeAll()); n != 2 {
		t.Errorf("%d users get their inbox, want 2", n)
	}

	for range 2 {
		if _, err := p.catchUpOnce(t.Context(), store); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ti.pool.Exec(t.Context(), `ALTER SEQUENCE "Message_id_seq" RESTART WITH 5; TRUNCATE "Message"`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := p.messageStore.Save(t.Context(), saveTestMessage(first.Convid)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.catchUpOnce(t.Context(), store); err != nil {
			t.Fatal(err)
		}
	}
	if len(recipient.send) != 2 {
		t.Errorf("%d delivered with ids that start again, want 1 more", len(recipient.send)-1)
	}
}

func TestEventsThatCameLate(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	c := ti.connect(t, p, 1)
	receive := func(kind instanceEventKind, instance string, age time.Duration) {
		encoded, err := json.Marshal(instanceEvent{
			Instance: instance, Kind: kind, Users: []int32{1}, Frame: []byte{8, 1},
			SentAt: time.Now().Add(-age).UnixMilli(), Read: &readUpTo{Convid: "c", LastID: 1, Reader: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.receiveEvent(valkey.PubSubMessage{Message: string(encoded)})
	}
	for _, test := range []struct {
		kind              instanceEventKind
		instance          string
		age               time.Duration
		frames, refreshes int
	}{
		{stateKind, "other", 0, 1, 0},
		{stateKind, "other", time.Minute, 0, 1},
		{typingKind, "other", 0, 1, 0},
		{typingKind, "other", time.Minute, 0, 0},
		{refreshKind, "other", time.Minute, 0, 1},
		{stateKind, p.instances.id, 0, 0, 0},
	} {
		t.Run(fmt.Sprintf("%s/%v", test.kind, test.age), func(t *testing.T) {
			receive(test.kind, test.instance, test.age)
			if got := len(c.send); got != test.frames {
				t.Errorf("%d frames, want %d", got, test.frames)
			}
			if got := len(p.instances.refreshes.later.takeAll()); got != test.refreshes {
				t.Errorf("%d refreshes, want %d", got, test.refreshes)
			}
			for len(c.send) > 0 {
				<-c.send
			}
		})
	}
	p.receiveEvent(valkey.PubSubMessage{Message: "{"})

	// A message can come from another instance after it was found in the database.
	m := saveTestMessage("conversation")
	m.Id = 1 << 40
	encoded, err := json.Marshal(instanceEvent{Instance: "other", Kind: messageKind, Frame: toWireFormat(m)})
	if err != nil {
		t.Fatal(err)
	}
	p.deliverOnce(toWireFormat(m), m)
	p.receiveEvent(valkey.PubSubMessage{Message: string(encoded)})
	if len(c.send) != 1 {
		t.Errorf("a message was delivered %d times", len(c.send))
	}
}

// Nothing waits for Valkey, and who missed something is told when it's back.
func TestUnpublishedEventsAreRefreshed(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	start := time.Now()
	for range maxQueuedEvents {
		p.instances.publish(typingKind, nil, 5)
	}
	p.instances.publish(typingKind, nil, 6)
	p.instances.publish(stateKind, nil, 7)
	if took := time.Since(start); took > time.Second {
		t.Errorf("publishing took %v", took)
	}
	if got := p.instances.unpublished.takeAll(); len(got) != 1 || got[0] != 7 {
		t.Errorf("unpublished = %v, want 7", got)
	}

	ti.valkey.SetError("LOADING")
	if err := p.publishBatch(t.Context(), []instanceEvent{{Kind: typingKind, Users: []int32{5}}, {Kind: messageKind, Users: []int32{7, 8}}}); err == nil {
		t.Error("published without Valkey")
	}
	if got := p.instances.unpublished.takeAll(); len(got) != 2 {
		t.Errorf("unpublished = %v, want 7 and 8", got)
	}
}

// Others could publish while this one wasn't subscribed, and don't know about it.
func TestLostSubscriptionRefreshesInboxes(t *testing.T) {
	ti := newTestInstances(t)
	c := ti.connect(t, ti.start(t), 1)
	time.Sleep(50 * time.Millisecond) // The first subscription can be for everyone too.
	for len(c.send) > 0 {
		<-c.send
	}
	ti.valkey.Close()
	if err := ti.valkey.Restart(); err != nil {
		t.Fatal(err)
	}
	nextEvent(t, c, ipc.EventType_CONVERSATIONS)
}

// One instance delivers a message while another one delivers that it was read.
func TestReadAndMessageOvertakeEachOther(t *testing.T) {
	ti := newTestInstances(t)
	message := func(id int64) *ipc.Message {
		m := saveTestMessage("conversation")
		m.Id, m.CreatedAt = id, fmt.Sprintf("2026-10-01T12:00:00.%03dZ", id)
		return m
	}
	for name, test := range map[string]struct {
		messages, after []int64
		read            int64
		refreshes       int
	}{
		"read after its message":    {[]int64{1, 2}, nil, 2, 0},
		"read before a new message": {[]int64{1}, []int64{2}, 1, 0},
		"read before its message":   {[]int64{1}, []int64{2}, 2, 2},
		"read after a new message":  {[]int64{1, 2}, nil, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			p := ti.prepare(t)
			for _, id := range test.messages {
				p.deliverOnce(nil, message(id))
			}
			p.deliverRead(nil, 2, readUpTo{Convid: "conversation", LastID: test.read, Reader: 2})
			p.deliverRead(nil, 1, readUpTo{Convid: "conversation", LastID: test.read, Reader: 2})
			for _, id := range test.after {
				p.deliverOnce(nil, message(id))
			}
			if got := len(p.instances.refreshes.first.takeAll()); got != test.refreshes {
				t.Errorf("%d users get their inbox, want %d", got, test.refreshes)
			}
		})
	}
}

// The read event waited in Valkey, while the message was found in the database.
func TestReadComesAfterMessagesWereForgotten(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	store := p.messageStore.(recentMessageStore)
	first, second := saveTestMessage(""), saveTestMessage("")
	for _, m := range []*ipc.Message{first, second} {
		if _, err := p.messageStore.Save(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if _, err := p.catchUpOnce(t.Context(), store); err != nil {
			t.Fatal(err)
		}
	}
	if _, known := p.instances.handled.window(); len(known) != 0 {
		t.Fatalf("still knows %v", known)
	}
	p.deliverRead(nil, 2, readUpTo{Convid: first.Convid, LastID: first.Id, Reader: 2})
	if got := p.instances.refreshes.first.takeAll(); len(got) != 1 || got[0] != 2 {
		t.Errorf("refreshes %v, want the reader, who has an unread message", got)
	}
}

// An inbox that a tab asked for can be from before one that it gets without asking.
func TestRefreshIsNotFollowedByAnOlderInbox(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	store := &busyStore{}
	p.MessageService = NewMessageService(store)
	c := ti.connect(t, p, 1)
	store.after = func(n int) {
		if n == 1 { // While the tab waits for its own.
			store.saved = append(store.saved, textMessage(1, "new"))
			if err := p.refreshInbox(t.Context(), 1); err != nil {
				t.Error(err)
			}
		}
	}
	p.conversations(t.Context(), c)
	var last []string
	for len(c.send) > 0 {
		last = inboxOf(t, nextEvent(t, c, ipc.EventType_CONVERSATIONS))
	}
	if len(last) != 1 {
		t.Errorf("the last inbox has %q, want the new message", last)
	}
}

func TestCatchUpNeedsIdsInOrder(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.prepare(t)
	if _, err := ti.pool.Exec(t.Context(), `ALTER SEQUENCE "Message_id_seq" CACHE 32`); err != nil {
		t.Fatal(err)
	}
	if err := p.startCatchUp(t.Context(), p.messageStore.(recentMessageStore)); err == nil {
		t.Error("started with ids that aren't in order")
	}
}

// Stopping is quick, also when there is a lot left and Valkey doesn't respond.
func TestLastEventsArePublished(t *testing.T) {
	ti := newTestInstances(t)
	b := ti.start(t)
	a := ti.prepare(t)
	a.instances.channel = b.instances.channel
	c := ti.connect(t, b, 1)
	for range 3 * maxPublishedEvents / 2 {
		a.instances.publish(typingKind, []byte{8, 1}, 9)
	}
	a.instances.publishRead([]byte{8, byte(ipc.EventType_SEEN)}, 1, readUpTo{Convid: "c", LastID: 1, Reader: 2})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a.publishEvents(ctx)
	nextEvent(t, c, ipc.EventType_SEEN)

	ti.valkey.SetError("LOADING")
	for range maxQueuedEvents {
		a.instances.publish(stateKind, nil, 1)
	}
	start := time.Now()
	a.publishEvents(ctx)
	if took := time.Since(start); took > 2*lastPublishTimeout {
		t.Errorf("stopping took %v", took)
	}
}

// Like staging and production, where the ids of messages are the same.
func TestInstancesWithAnotherDatabaseAreSeparate(t *testing.T) {
	ti := newTestInstances(t)
	other := newTestInstances(t)
	other.valkey = ti.valkey
	a, same, b := ti.start(t), ti.start(t), other.start(t)
	if a.instances.channel != same.instances.channel || a.instances.channel == b.instances.channel {
		t.Errorf("channels are %q, %q and %q", a.instances.channel, same.instances.channel, b.instances.channel)
	}
	for _, p := range []*PopSocket{a, b} {
		c := ti.connect(t, p, 1)
		p.handleMessages(t.Context(), c, textTo(2, "", "hi"))
	}
	stranger, recipient := ti.connect(t, b, 2), ti.connect(t, same, 2)
	a.handleMessages(t.Context(), ti.connect(t, a, 1), textTo(2, "", "only here"))
	for nextMessage(t, recipient).GetContent() != "only here" {
	}
	time.Sleep(catchUpPeriod + catchUpPeriod/2)
	for len(stranger.send) > 0 {
		if data := <-stranger.send; !hasEventField(data) {
			t.Error("got a message from another database")
		}
	}
}

// Nobody would notice otherwise, messages still arrive.
func TestInstanceWithAnotherValkeyIsNoticed(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*testInstances, *PopSocket)
		age     time.Duration
		want    int
	}{
		"not published": {func(*testInstances, *PopSocket) {}, time.Second, 1},
		// It can be on its way, which isn't worth a warning.
		"just saved":          {func(*testInstances, *PopSocket) {}, 0, 0},
		"valkey doesn't work": {func(ti *testInstances, _ *PopSocket) { ti.valkey.SetError("LOADING") }, time.Second, 0},
		"something was just wrong": {func(_ *testInstances, p *PopSocket) {
			p.instances.hadTrouble()
		}, time.Second, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ti := newTestInstances(t)
			p := ti.prepare(t)
			logger, buf := newJSONLogger(slog.LevelInfo)
			p.logger = logger
			test.prepare(ti, p)
			store := p.messageStore.(recentMessageStore)
			other := saveTestMessage("")
			for i := range maxMissing + 1 {
				other.Convid = ""
				if _, err := p.messageStore.Save(t.Context(), other); err != nil {
					t.Fatal(err)
				}
				if _, err := ti.pool.Exec(t.Context(), `UPDATE "Message" SET "createdAt" = "createdAt" - $2::interval WHERE id = $1`, other.Id, test.age); err != nil {
					t.Fatal(err)
				}
				if got := len(buf.named(t, "messages aren't published by another instance")); i < maxMissing-1 && got != 0 {
					t.Errorf("warned after %d", i)
				}
				if _, err := p.catchUpOnce(t.Context(), store); err != nil {
					t.Fatal(err)
				}
			}
			if got := len(buf.events(t)); got != test.want {
				t.Errorf("logged %d lines, want %d:\n%s", got, test.want, buf)
			}
		})
	}
}

// Typing isn't sent to others while that doesn't work, so it can't be what finds out.
func TestPublishingRecoversWithoutMessages(t *testing.T) {
	ti := newTestInstances(t)
	p := ti.start(t)
	p.instances.troubleAt.Store(0)
	ti.valkey.SetError("LOADING")
	p.instances.publish(typingKind, []byte{8, 1}, 2)
	eventually(t, "publishing fails", p.instances.publishingFails.Load)
	ti.valkey.SetError("")
	eventually(t, "it works again", func() bool { return !p.instances.publishingFails.Load() })
	if p.instances.troubleAt.Load() == 0 {
		t.Error("another instance would be blamed for what was missed")
	}
}
