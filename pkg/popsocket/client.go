package popsocket

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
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
	connectedAt time.Time
	conn        *websocket.Conn
	send        chan []byte
	cancel      context.CancelCauseFunc
	release     func()
	// logger has the user and the connection, see clientLogger.
	logger *slog.Logger
	// closing is the first reason the connection has to close, which causes others.
	closing   atomic.Pointer[closeCause]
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

// closeReason is why a connection closed.
type closeReason string

const (
	closeClientClosed        closeReason = "client_closed"
	closeClientError         closeReason = "client_error"
	closeConnectionLost      closeReason = "connection_lost"
	closeConversationsFailed closeReason = "conversations_failed"
	closeMessageTooLarge     closeReason = "message_too_large"
	closePingFailed          closeReason = "ping_failed"
	closeProtocolError       closeReason = "protocol_error"
	closeServerShutdown      closeReason = "server_shutdown"
	// closeSessionInvalid is for a session that expired or doesn't exist anymore,
	// and for a banned user.
	closeSessionInvalid closeReason = "session_invalid"
	closeTooSlow        closeReason = "too_slow"
	closeWriteFailed    closeReason = "write_failed"
)

// level is Warn when the client misbehaved or was limited.
func (r closeReason) level() slog.Level {
	switch r {
	case closeClientError, closeMessageTooLarge, closeProtocolError, closeTooSlow:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

// readCloseReason is for an error while reading.
func readCloseReason(err error) closeReason {
	switch websocket.CloseStatus(err) {
	case -1:
	case websocket.StatusNormalClosure, websocket.StatusGoingAway, websocket.StatusNoStatusRcvd:
		return closeClientClosed
	default:
		return closeClientError
	}
	if errors.Is(err, websocket.ErrMessageTooBig) {
		return closeMessageTooLarge
	}
	_, isNetwork := errors.AsType[net.Error](err)
	if isNetwork || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return closeConnectionLost
	}
	return closeProtocolError
}

type closeCause struct {
	err    error
	reason closeReason
}

// noteClosing keeps why the connection is about to close, for when it has. Call it
// before closing, only the first reason counts.
func (p *PopSocket) noteClosing(ctx context.Context, client client, reason closeReason, err error) {
	c, ok := client.(*Client)
	if !ok || c.closing.Load() != nil || !c.closing.CompareAndSwap(nil, &closeCause{err, reason}) {
		return
	}
	p.clientLogger(c).LogAttrs(ctx, slog.LevelDebug, "connection closing", slog.String(closeReasonKey, string(reason)))
}

// logClosed logs the only event there is for a connection that closed.
func (p *PopSocket) logClosed(ctx context.Context, client *Client) {
	cause := client.closing.Load()
	if cause == nil {
		cause = &closeCause{reason: closeConnectionLost}
	}
	logger, level := p.clientLogger(client), cause.reason.level()
	if !logger.Enabled(ctx, level) {
		return
	}
	attrs := make([]slog.Attr, 0, 4)
	attrs = append(
		attrs,
		slog.String(closeReasonKey, string(cause.reason)),
		slog.Int(connectedUsersKey, p.totalClients()),
	)
	if !client.connectedAt.IsZero() {
		attrs = append(attrs, slog.Int64(connDurationKey, time.Since(client.connectedAt).Milliseconds()))
	}
	if code := websocket.CloseStatus(cause.err); code != -1 {
		attrs = append(attrs, slog.Int(closeCodeKey, int(code)))
	} else if cause.err != nil {
		attrs = append(attrs, ErrorAttr(cause.err))
	}
	logger.LogAttrs(ctx, level, "connection closed", attrs...)
}

// newClient returns an instance of Client with the corresponding user metadata.
func newClient(ctx context.Context, connKey string, conn *websocket.Conn) *Client {
	client := &Client{
		send:        make(chan []byte, sendQueueSize),
		conn:        conn,
		connID:      connKey,
		connectedAt: time.Now(),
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

	p.noteClosing(context.Background(), client, closeTooSlow, nil)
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
		select {
		case p.unregister <- client:
		case <-p.done:
			p.logClosed(ctx, client)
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
				reason := closeConnectionLost
				if errors.Is(context.Cause(ctx), errSessionExpired) {
					reason = closeSessionInvalid
				}
				p.noteClosing(ctx, client, reason, nil)
				return
			}

			p.noteClosing(ctx, client, readCloseReason(err), err)
			switch websocket.CloseStatus(err) {
			case -1, websocket.StatusNormalClosure, websocket.StatusGoingAway:
			default:
				_ = client.Conn().Close(websocket.StatusNormalClosure, "Receiver error or context done.")
			}
			return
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
				switch {
				case ctx.Err() != nil || errors.Is(err, net.ErrClosed):
					// It was already closing, whoever did that knows why.
				case errors.Is(err, context.DeadlineExceeded):
					p.noteClosing(ctx, client, closeTooSlow, err)
				default:
					p.noteClosing(ctx, client, closeWriteFailed, err)
				}
				// Ends messageReceiver too, nothing can be sent to it anymore.
				_ = client.Conn().CloseNow()
				return
			}
		}
	}
}
