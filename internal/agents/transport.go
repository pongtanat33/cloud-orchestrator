package agents

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// Subprotocol is what the agent offers in the WebSocket handshake.
	Subprotocol = "mcp"

	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second // must be shorter than pongWait
	maxMessage = 16 << 20         // one query result or document page
)

// transport is an MCP transport over an accepted WebSocket: one JSON-RPC
// message per text frame. It is the counterpart of internal/tunnel in
// mcp-local-agent.
type transport struct {
	conn *websocket.Conn
	log  *slog.Logger
	done chan struct{}
	once sync.Once
	wmu  sync.Mutex // gorilla/websocket allows one concurrent writer
}

func newTransport(conn *websocket.Conn, log *slog.Logger) *transport {
	t := &transport{conn: conn, log: log, done: make(chan struct{})}
	conn.SetReadLimit(maxMessage)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	go t.keepAlive()
	return t
}

// Connect implements mcp.Transport.
func (t *transport) Connect(context.Context) (mcp.Connection, error) { return t, nil }

// SessionID implements mcp.Connection. Sessions are not resumable.
func (t *transport) SessionID() string { return "" }

// Read implements mcp.Connection. Close unblocks it.
func (t *transport) Read(context.Context) (jsonrpc.Message, error) {
	for {
		kind, data, err := t.conn.ReadMessage()
		if err != nil {
			select {
			case <-t.done:
				return nil, io.EOF
			default:
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				return nil, io.EOF
			}
			return nil, err
		}
		if kind != websocket.TextMessage {
			continue
		}
		msg, err := jsonrpc.DecodeMessage(data)
		if err != nil {
			t.log.Warn("discarding malformed JSON-RPC message", "err", err)
			continue
		}
		return msg, nil
	}
}

// Write implements mcp.Connection.
func (t *transport) Write(_ context.Context, msg jsonrpc.Message) error {
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_ = t.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return t.conn.WriteMessage(websocket.TextMessage, data)
}

// Close implements mcp.Connection.
func (t *transport) Close() error {
	var err error
	t.once.Do(func() {
		close(t.done)
		_ = t.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		if err = t.conn.Close(); errors.Is(err, websocket.ErrCloseSent) {
			err = nil
		}
	})
	return err
}

func (t *transport) keepAlive() {
	ping := time.NewTicker(pingPeriod)
	defer ping.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ping.C:
			if err := t.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				_ = t.Close()
				return
			}
		}
	}
}
