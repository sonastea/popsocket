package popsocket

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// sendQueueSize is how many messages can wait for a client. One that is further
// behind is disconnected, and gets everything it missed when it reconnects.
const sendQueueSize = 128

// maxQueuedBytes is how much can wait for a client, for the same reason. A single
// message can be larger, inboxes don't have a limit.
const maxQueuedBytes = 16 << 20

// minBytesPerSecond is the slowest connection that can still get a large inbox.
const minBytesPerSecond = 64 << 10

type client interface {
	Conn() *websocket.Conn
	ConnID() string
	ID() int32
	Send() chan []byte
}

type Client struct {
	conn      *websocket.Conn
	send      chan []byte
	cancel    context.CancelCauseFunc
	release   func()
	DiscordID *string `json:"discordId,omitempty"`
	connID    string
	SID       string `json:"sid"`
	// lastActive is when something was last received or sent, in Unix nanoseconds.
	lastActive atomic.Int64
	// queued is the number of bytes waiting to be sent.
	queued atomic.Int64
	// writing is whether something is being sent, which has its own timeout. Pings
	// have to wait for it.
	writing atomic.Bool
	UserID  int32 `json:"userId,omitempty"`
	// throttled is whether it was slowed down before.
	throttled bool
}

func (c *Client) setActive() {
	c.lastActive.Store(time.Now().UnixNano())
}

// isActive reports whether something was received or sent recently.
func (c *Client) isActive() bool {
	return c.writing.Load() || time.Since(time.Unix(0, c.lastActive.Load())) < pingTimeout
}

// reserve reports whether a message fits in the queue, and counts it if so.
func (c *Client) reserve(size int) bool {
	queued := c.queued.Add(int64(size))
	if queued > int64(size) && queued > maxQueuedBytes {
		c.queued.Add(-int64(size))
		return false
	}
	return true
}

func (c *Client) Conn() *websocket.Conn {
	return c.conn
}

func (c *Client) ConnID() string {
	return c.connID
}

func (c *Client) ID() int32 {
	return c.UserID
}

func (c *Client) Send() chan []byte {
	return c.send
}

// newClient returns an instance of Client with the corresponding user metadata.
func newClient(ctx context.Context, connKey string, conn *websocket.Conn) *Client {
	client := &Client{
		send:   make(chan []byte, sendQueueSize),
		conn:   conn,
		connID: connKey,
	}

	if userID, ok := ctx.Value(USER_ID_KEY).(int32); ok {
		client.UserID = userID
	}

	if discordID, ok := ctx.Value(DISCORD_ID_KEY).(string); ok {
		client.DiscordID = &discordID
	}

	if SID, ok := ctx.Value(SID_KEY).(string); ok {
		client.SID = SID
	}

	return client
}

// enqueue sends a message without waiting for the client. Waiting would hold up
// the messages of everyone else, so one that can't keep up is disconnected.
func (p *PopSocket) enqueue(client client, message []byte) {
	c, _ := client.(*Client)
	if c == nil || c.reserve(len(message)) {
		select {
		case client.Send() <- message:
			return
		default:
			if c != nil {
				c.queued.Add(-int64(len(message)))
			}
		}
	}

	p.LogWarn("Disconnecting client that can't keep up", "clientID", client.ID(), "connID", client.ConnID())
	if conn := client.Conn(); conn != nil {
		// In the background, because closing can take a while.
		go func() { _ = conn.CloseNow() }()
	}
}

// offer sends a message that somebody can do without. One that is behind doesn't
// get it, and isn't disconnected for it.
func (p *PopSocket) offer(client client, message []byte) {
	if len(client.Send()) > cap(client.Send())/2 {
		return
	}
	c, _ := client.(*Client)
	if c != nil && !c.reserve(len(message)) {
		return
	}
	select {
	case client.Send() <- message:
	default:
		if c != nil {
			c.queued.Add(-int64(len(message)))
		}
	}
}

// messageReceiver listens for incoming messages from the client
// and processes them based on the message type.
func (p *PopSocket) messageReceiver(ctx context.Context, client *Client, cancel context.CancelCauseFunc) {
	defer func() {
		cancel(nil)
		p.LogInfo(fmt.Sprintf("Disconnected, context done for conn %s: client %d.", client.connID, client.ID()))
		select {
		case p.unregister <- client:
		case <-p.done:
		}
		if client.release != nil {
			client.release()
		}
		status := websocket.StatusNormalClosure
		if errors.Is(context.Cause(ctx), errSessionExpired) {
			// kpoppop does nothing after a normal closure, as if it still works.
			status = websocket.StatusPolicyViolation
		}
		_ = client.Conn().Close(status, "Client disconnected")
	}()

	for {
		_, message, err := client.Conn().Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				p.LogInfo("Context was canceled, exiting messageReceiver.", "cause", context.Cause(ctx))
				return
			}

			closeStatus := websocket.CloseStatus(err)
			switch {
			case closeStatus == websocket.StatusNormalClosure || closeStatus == websocket.StatusGoingAway:
				return

			case closeStatus != -1:
				p.LogWarn(fmt.Sprintf("WebSocket closed for client %v, err: %+v", client.ID(), err))
				_ = client.Conn().Close(websocket.StatusNormalClosure, "Receiver error or context done.")
				return

			default:
				p.LogWarn(fmt.Sprintf("Error reading from client %v: %v", client.ID(), err))
				return
			}
		}

		client.setActive()
		p.handleMessages(ctx, client, message)
	}
}

// sendTimeout is how long sending a message of a size can take.
func sendTimeout(size int) time.Duration {
	return writeTimeout + time.Duration(size)*time.Second/minBytesPerSecond
}

// messageSender dispatches messages from the PopSocket server to the associated client.
func (p *PopSocket) messageSender(ctx context.Context, client *Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-client.Send():
			if !ok {
				return
			}
			client.queued.Add(-int64(len(message)))
			client.setActive()
			client.writing.Store(true)
			writeCtx, cancel := context.WithTimeout(ctx, sendTimeout(len(message)))
			err := client.Conn().Write(writeCtx, websocket.MessageBinary, message)
			// Cancel immediately instead of deferring: a defer inside this
			// loop would pile up one live timer per sent message until the
			// sender exits.
			cancel()
			client.setActive()
			client.writing.Store(false)
			if err != nil {
				p.LogError("messageSender write error", "error", err.Error())
				// Ends messageReceiver too, nothing can be sent to it anymore.
				_ = client.Conn().CloseNow()
				return
			}
		}
	}
}
