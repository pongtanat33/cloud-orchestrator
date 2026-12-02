package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/gorilla/websocket"

	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/planner"
)

const (
	wsAuthTimeout = 10 * time.Second
	wsWriteWait   = 10 * time.Second
	wsPongWait    = 60 * time.Second
	wsPingPeriod  = 25 * time.Second
)

// clientFrame is sent by the browser. The first one must have type "auth":
// browsers cannot set headers on a WebSocket, and a token in the URL would end
// up in access logs. Sending "auth" again replaces an expiring token.
type clientFrame struct {
	Type  string `json:"type"` // auth | chat
	Token string `json:"token"`
	chatRequest
}

// serverFrame is sent to the browser.
type serverFrame struct {
	Type   string        `json:"type"` // ready | step | answer | error
	Step   *planner.Step `json:"step,omitempty"`
	Result *chatResponse `json:"result,omitempty"`
	Error  *apiError     `json:"error,omitempty"`
}

// chatSocket serves chat over a WebSocket, reporting each tool call as it
// happens. Questions on one socket are answered one at a time.
func (s *Server) chatSocket(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		return origin == "" || slices.Contains(s.AllowedOrigins, origin)
	}}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has replied
	}
	defer conn.Close()
	conn.SetReadLimit(maxBody)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan clientFrame, 4)
	_ = conn.SetReadDeadline(time.Now().Add(wsAuthTimeout))
	go func() {
		// Reading continues while a question is being answered, so that closing
		// the page cancels the work.
		defer cancel()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var f clientFrame
			if json.Unmarshal(data, &f) != nil {
				f = clientFrame{}
			}
			select {
			case frames <- f:
			default:
				return // too many questions queued
			}
		}
	}()

	send := func(f serverFrame) {
		_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
		if conn.WriteJSON(f) != nil {
			cancel()
		}
	}

	var user auth.User
	select {
	case <-ctx.Done():
		return
	case f := <-frames:
		if f.Type == "auth" {
			user, err = s.verify(ctx, f.Token)
		}
		if f.Type != "auth" || err != nil {
			send(serverFrame{Type: "error", Error: errUnauthorized})
			return
		}
	}
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(wsPongWait)) })
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	go func() {
		tick := time.NewTicker(wsPingPeriod)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// WriteControl may run concurrently with other writes.
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait))
			}
		}
	}()
	send(serverFrame{Type: "ready"})

	for {
		select {
		case <-ctx.Done():
			return
		case f := <-frames:
			switch f.Type {
			case "auth":
				renewed, err := s.verify(ctx, f.Token)
				if err != nil || renewed.ID != user.ID {
					send(serverFrame{Type: "error", Error: errUnauthorized})
					return
				}
				user = renewed
				send(serverFrame{Type: "ready"})
			case "chat":
				if time.Now().After(user.Expires) {
					send(serverFrame{Type: "error", Error: errUnauthorized})
					continue
				}
				res, err := s.chat(ctx, user, f.chatRequest, func(st planner.Step) {
					send(serverFrame{Type: "step", Step: &st})
				})
				if err != nil {
					send(serverFrame{Type: "error", Error: s.public(err)})
					continue
				}
				send(serverFrame{Type: "answer", Result: res})
			default:
				send(serverFrame{Type: "error", Error: &apiError{Code: "bad_request", Message: `type must be "auth" or "chat"`}})
			}
		}
	}
}
