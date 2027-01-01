package popsocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// Instances that use the same database and Valkey work together in two ways, see
// docs/instances.md. They don't know how many there are. What one of them delivers is
// published in Valkey, for the others to deliver right away. That can fail without
// anyone knowing, so each of them also looks for messages in the database that it
// doesn't have yet, see catchup.go.

const (
	// eventsVersion is another one when older versions can't read the events.
	eventsVersion = "1"

	// maxQueuedEvents is how many events can wait to be published.
	maxQueuedEvents = 1024

	// maxPublishedEvents is how many are published in a single round trip.
	maxPublishedEvents = 64

	// publishTimeout is how long to wait for Valkey. It can still publish them later.
	publishTimeout = 500 * time.Millisecond

	// lastPublishTimeout is for everything that is left when it stops.
	lastPublishTimeout = time.Second

	// instanceRetryPeriod is how long to wait before trying something again.
	instanceRetryPeriod = time.Second

	// maxEventAge is for events that are wrong when something else happened since. The
	// clocks of servers can be a bit different.
	maxEventAge = 3 * time.Second
)

type instanceEventKind string

const (
	// messageKind is a message, as it's sent to browsers.
	messageKind instanceEventKind = "message"
	// stateKind is what was read or seen.
	stateKind  instanceEventKind = "state"
	typingKind instanceEventKind = "typing"
	// refreshKind is for users that can have missed any of the above.
	refreshKind instanceEventKind = "refresh"
)

type instanceEvent struct {
	Instance string            `json:"instance"`
	Kind     instanceEventKind `json:"kind"`
	Users    []int32           `json:"users"`
	// Read is which messages a state event is about.
	Read *readUpTo `json:"read,omitempty"`
	// Frame is what is sent to the browsers of the users.
	Frame []byte `json:"frame,omitempty"`
	// SentAt is in Unix milliseconds.
	SentAt int64 `json:"sentAt"`
}

// readUpTo is the last message of a conversation that somebody read.
type readUpTo struct {
	Convid string `json:"convid"`
	LastID int64  `json:"lastId"`
	Reader int32  `json:"reader"`
}

// instances has what is needed to work together with other ones.
type instances struct {
	// subscriber is only for that: whoever is slow to handle an event holds up
	// everything else on the same connection.
	subscriber valkey.Client
	queue      chan instanceEvent
	// unpublished has the users of events that others can have missed.
	unpublished userSet
	refreshes   refreshes
	id          string
	// channel is the same for all instances that use this database, and only those.
	channel string
	// The next ones are only used by whoever catches up.
	advancedAt time.Time
	stuck      outage
	missing    missingEvents
	handled    handledMessages
	// troubleAt is when something last went wrong here that makes this instance miss
	// what others publish, or not know its own messages. In Unix nanoseconds.
	troubleAt atomic.Int64
	// publishingFails is whether the last attempt did.
	publishingFails atomic.Bool
	// delivering is held while a message is delivered, so that what handled says about
	// the order is also how browsers get them.
	delivering sync.Mutex
	running    sync.WaitGroup
}

// WithInstances makes it work together with all other instances that use the same
// database and Valkey. The subscriber can't be used for anything else.
func WithInstances(subscriber valkey.Client) option {
	return func(ps *PopSocket) error {
		ps.instances = newInstances(subscriber)
		ps.logger = ps.log().With(slog.String(instanceIDKey, ps.instances.id))
		return nil
	}
}

func newInstances(subscriber valkey.Client) *instances {
	return &instances{
		subscriber: subscriber,
		queue:      make(chan instanceEvent, maxQueuedEvents),
		refreshes:  refreshes{wake: make(chan struct{}, 1)},
		stuck:      outage{minor: true},
		missing:    missingEvents{outage: outage{minor: true}},
		id:         uuid.NewString(),
	}
}

// joinInstances starts what is needed to work together, until ctx is done. Nobody
// can be connected before it returns.
func (p *PopSocket) joinInstances(startCtx, ctx context.Context) error {
	store, ok := p.messageStore.(recentMessageStore)
	if !ok {
		return errors.New("this message store doesn't support several instances")
	}
	group, err := store.groupID(startCtx)
	if err != nil {
		return fmt.Errorf("failed to identify the database, which other instances are found by: %w", err)
	}
	p.instances.channel = "popsocket:" + group + ":" + eventsVersion
	if err := p.startCatchUp(startCtx, store); err != nil {
		return err
	}
	in := p.instances
	in.running.Go(func() { p.catchUp(ctx, store) })
	in.running.Go(func() { p.refreshInboxes(ctx) })
	in.running.Go(func() { p.publishEvents(ctx) })
	in.running.Go(func() { p.receiveEvents(ctx) })
	return nil
}

// publish sends something to the other instances, in the background.
func (in *instances) publish(kind instanceEventKind, frame []byte, users ...int32) {
	in.enqueue(instanceEvent{Kind: kind, Users: users, Frame: frame})
}

func (in *instances) publishRead(frame []byte, userID int32, read readUpTo) {
	in.enqueue(instanceEvent{Kind: stateKind, Users: []int32{userID}, Frame: frame, Read: &read})
}

func (in *instances) enqueue(event instanceEvent) {
	event.Instance, event.SentAt = in.id, time.Now().UnixMilli()
	select {
	case in.queue <- event:
	default:
		in.missed(event)
	}
}

// missed is for an event that others can't have received, or aren't sure to have.
// Messages are found in the database too. They're still in here because an event
// about one can have arrived before it, which the browser ignored then.
func (in *instances) missed(event instanceEvent) {
	if event.Kind != typingKind {
		in.unpublished.add(event.Users...)
	}
}

func (p *PopSocket) publishEvents(ctx context.Context) {
	in := p.instances
	failing := outage{minor: true}
	retry := time.NewTicker(instanceRetryPeriod)
	defer retry.Stop()
	for {
		var events []instanceEvent
		select {
		case <-ctx.Done():
			p.publishLastEvents(context.WithoutCancel(ctx))
			return
		case event := <-in.queue:
			events = in.nextEvents(event)
		case <-retry.C:
			events = in.nextEvents()
			if len(events) == 0 && in.publishingFails.Load() {
				// For nobody, to find out whether it works again.
				events = append(events, instanceEvent{Instance: in.id, Kind: refreshKind, SentAt: time.Now().UnixMilli()})
			}
		}
		if len(events) == 0 {
			continue
		}
		err := p.publishBatch(context.WithoutCancel(ctx), events) // Also when it just stopped.
		in.publishingFails.Store(err != nil)
		if err != nil {
			in.hadTrouble()
		}
		if err == nil {
			failing.recovered(ctx, p.log(), "publishing to other instances recovered")
			continue
		}
		failing.failed(ctx, p.log(), "publishing to other instances failed", err)
		// Only who missed something is kept until it works again.
		select {
		case <-ctx.Done():
		case <-time.After(instanceRetryPeriod):
		}
		for len(in.queue) > 0 {
			in.missed(<-in.queue)
		}
	}
}

// publishLastEvents doesn't take longer than lastPublishTimeout.
func (p *PopSocket) publishLastEvents(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lastPublishTimeout)
	defer cancel()
	for events := p.instances.nextEvents(); len(events) > 0; events = p.instances.nextEvents() {
		if p.publishBatch(ctx, events) != nil {
			return
		}
	}
}

func (in *instances) hadTrouble() { in.troubleAt.Store(time.Now().UnixNano()) }

// nextEvents adds what is waiting to events, without waiting for more.
func (in *instances) nextEvents(events ...instanceEvent) []instanceEvent {
	for len(events) < maxPublishedEvents && len(in.queue) > 0 {
		events = append(events, <-in.queue)
	}
	if users := in.unpublished.takeAll(); len(users) > 0 {
		events = append(events, instanceEvent{
			Instance: in.id, Kind: refreshKind, Users: users, SentAt: time.Now().UnixMilli(),
		})
	}
	return events
}

// publishBatch publishes events in order, and returns the first error.
func (p *PopSocket) publishBatch(ctx context.Context, events []instanceEvent) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	cmds := make([]valkey.Completed, len(events))
	for i, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return err // It only has types that can be encoded.
		}
		cmds[i] = p.Valkey.B().Publish().Channel(p.instances.channel).Message(valkey.BinaryString(encoded)).Build()
	}
	var failed error
	for i, result := range p.Valkey.DoMulti(ctx, cmds...) {
		if err := result.Error(); err != nil {
			p.instances.missed(events[i])
			if failed == nil {
				failed = err
			}
		}
	}
	return failed
}

// receiveEvents delivers what other instances publish. Receive subscribes again by
// itself after it lost the connection, and only returns for other errors.
func (p *PopSocket) receiveEvents(ctx context.Context) {
	in := p.instances
	failing := outage{minor: true}
	var mu sync.Mutex // The hook is called by the connection.
	subscribeCtx := valkey.WithOnSubscriptionHook(ctx, func(s valkey.PubSubSubscription) {
		if s.Kind != "subscribe" {
			return
		}
		// Nobody knows what was published in the meantime.
		in.refreshes.everyone()
		in.hadTrouble()
		mu.Lock()
		defer mu.Unlock()
		failing.recovered(ctx, p.log(), "receiving from other instances recovered")
		p.log().LogAttrs(ctx, slog.LevelInfo, "listening to other instances")
	})
	for {
		err := in.subscriber.Receive(subscribeCtx, in.subscriber.B().Subscribe().Channel(p.instances.channel).Build(), p.receiveEvent)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("unsubscribed")
		}
		mu.Lock()
		failing.failed(ctx, p.log(), "receiving from other instances failed", err)
		mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(instanceRetryPeriod):
		}
	}
}

// receiveEvent can't wait for anything, Valkey disconnects those that are behind.
func (p *PopSocket) receiveEvent(msg valkey.PubSubMessage) {
	in := p.instances
	var event instanceEvent
	if err := json.Unmarshal([]byte(msg.Message), &event); err != nil {
		p.log().LogAttrs(context.Background(), slog.LevelWarn, "event of another instance rejected", slog.String(errorTypeKey, errMalformed))
		return
	}
	if event.Instance == in.id {
		return
	}
	// It can have been waiting in Valkey, after its instance gave up on it.
	age := time.Since(time.UnixMilli(event.SentAt)).Abs()

	switch event.Kind {
	case messageKind:
		msg := &ipc.Message{}
		if err := proto.Unmarshal(event.Frame, msg); err == nil {
			p.deliverOnce(event.Frame, msg)
		}
	case stateKind:
		if age > maxEventAge || event.Read == nil {
			in.refreshes.add(event.Users...)
			return
		}
		for _, userID := range event.Users {
			p.deliverRead(event.Frame, userID, *event.Read)
		}
	case typingKind:
		if age > maxEventAge {
			return
		}
		for _, userID := range event.Users {
			p.deliverTyping(event.Frame, userID)
		}
	case refreshKind:
		in.refreshes.add(event.Users...)
	}
}

// deliverOnce delivers a message, unless this instance already did. It can come from
// a client, another instance and the database, in any order.
func (p *PopSocket) deliverOnce(send []byte, m *ipc.Message) (isNew bool) {
	in := p.instances
	in.delivering.Lock()
	defer in.delivering.Unlock()
	isNew, isWrong := in.handled.add(m)
	if !isNew {
		return false
	}
	p.deliver(send, m)
	if isWrong {
		// Browsers show it last and as unread. The inbox has where it belongs, and
		// whether it was read.
		in.refreshes.addFirst(m.To, m.From)
	}
	return true
}

// deliverRead delivers what was read by one of two users, to either of them.
func (p *PopSocket) deliverRead(encoded []byte, userID int32, read readUpTo) {
	in := p.instances
	in.delivering.Lock()
	defer in.delivering.Unlock()
	isWrong := in.handled.read(read)
	p.deliverState(encoded, userID)
	if isWrong && userID == read.Reader {
		// Browsers don't count anything as unread now, including what came after it.
		in.refreshes.addFirst(userID)
	}
}
