package popsocket

import (
	"testing"
	"testing/synctest"
	"time"
)

func newTypingSocket(t *testing.T) (p *PopSocket, writer, recipient *Client) {
	t.Helper()
	logger, _ := newTestLogger()
	writer, recipient = newClient(t.Context(), "writer", nil), newClient(t.Context(), "recipient", nil)
	writer.UserID, recipient.UserID = 1, 2
	p = &PopSocket{
		logger:         logger,
		MessageService: NewMessageService(&stubMessageStore{}),
		limits:         newLimits(),
		clients: map[int32]map[string]client{
			1: {"writer": writer},
			2: {"recipient": recipient},
		},
	}
	return p, writer, recipient
}

// Messages wait in line behind these.
func TestTooMuchTypingIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, writer, recipient := newTypingSocket(t)
		start := time.Now()
		for range 50 {
			p.handleMessages(t.Context(), writer, typingEvent("conversation", 2, 1, true))
		}
		if waited := time.Since(start); waited > 0 {
			t.Errorf("waited %v", waited)
		}
		if got := len(recipient.send); got == 0 || got > 15 {
			t.Errorf("recipient got %d, want only the first ones", got)
		}
	})
}

// It's not worth losing the connection, or the place of a message.
func TestTypingIsNotForClientsThatAreBehind(t *testing.T) {
	p, writer, recipient := newTypingSocket(t)
	for len(recipient.send) < sendQueueSize {
		p.enqueue(recipient, []byte("message"))
	}
	queued := recipient.queued.Load()
	p.handleMessages(t.Context(), writer, typingEvent("conversation", 2, 1, true))
	if got := recipient.queued.Load(); got != queued || len(recipient.send) != sendQueueSize {
		t.Errorf("%d bytes queued, want still %d", got, queued)
	}
}
