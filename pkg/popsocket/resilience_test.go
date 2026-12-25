package popsocket

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// stubMessageStore saves nothing, for tests of what happens around the store.
type stubMessageStore struct {
	convos    *ipc.ContentConversationsResponse
	convosErr error
}

func (s *stubMessageStore) Convos(context.Context, int32) (*ipc.ContentConversationsResponse, error) {
	return s.convos, s.convosErr
}

func (*stubMessageStore) Save(_ context.Context, msg *ipc.Message) (*ipc.Message, error) {
	return msg, nil
}

func (*stubMessageStore) UpdateAsRead(_ context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, error) {
	return &ipc.ContentMarkAsReadResponse{Convid: msg.Convid, To: msg.To, Read: true}, nil
}

// startSocketServer serves real sockets, for the user in the query of the URL.
func startSocketServer(t *testing.T, store MessageStore) (*PopSocket, func(userID int32) *websocket.Conn) {
	t.Helper()
	logger, _ := newTestLogger()
	cache, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{miniredis.RunT(t).Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	p := &PopSocket{
		logger:         logger,
		Valkey:         cache,
		MessageService: NewMessageService(store),
		SessionMiddleware: NewSessionMiddleware(&MockSessionStore{
			IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
		}),
		clients:    make(map[int32]map[string]client),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.manageConnections(ctx)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("user"))
		serveWs(p, w, r.WithContext(context.WithValue(r.Context(), USER_ID_KEY, int32(id))))
	}))
	t.Cleanup(server.Close)

	return p, func(userID int32) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(t.Context(), server.URL+"?user="+strconv.Itoa(int(userID)), nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetReadLimit(-1)
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
}

func writeProto(t *testing.T, conn *websocket.Conn, msg proto.Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, toWireFormat(msg)); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// These used to panic outside of a request, which stops the server for everyone.
func TestMalformedReadDoesNotStopServer(t *testing.T) {
	_, dial := startSocketServer(t, &stubMessageStore{})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_MARK_AS_READ})
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	var reply ipc.EventMessage
	if err := proto.Unmarshal(readFrame(t, conn), &reply); err != nil || reply.Event != ipc.EventType_CONNECT {
		t.Fatalf("reply = %v, %v", &reply, err)
	}
}

func TestConvosErrorMakesClientReconnect(t *testing.T) {
	_, dial := startSocketServer(t, &stubMessageStore{convosErr: errors.New("database unavailable")})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	// kpoppop doesn't connect again after a normal closure.
	if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
		t.Fatalf("close status = %v (%v), want %v", got, err, websocket.StatusTryAgainLater)
	}
}
