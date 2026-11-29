package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A proxied agent socket must announce the version of the server that
// served the UI, not the holder's, and pass every other frame through.
func TestForwardWebSocketLocalizesConnected(t *testing.T) {
	const later = `{"type":"connected","version":"v-holder","n":2}`
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_ = writeJSON(r.Context(), c, agentConnectedMsg("v-holder"))
		_ = c.Write(r.Context(), websocket.MessageText, []byte(later))
		_, _, _ = c.Read(r.Context())
	}))
	defer holder.Close()

	s := &Server{version: "v-hub"}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.forwardWebSocketToPeer(w, r, peerWSForward{
			addr: holder.URL, path: "/ws", mapFirst: s.localizeConnected,
		})
	}))
	defer hub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, hub.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	for i, want := range []string{`{"type":"connected","version":"v-hub"}`, later} {
		_, got, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("frame %d = %s, want %s", i, got, want)
		}
	}
}

func TestLocalizeConnectedLeavesOtherFrames(t *testing.T) {
	s := &Server{version: "v-hub"}
	for _, in := range []string{`{"type":"error"}`, `not json`, ``} {
		if got := string(s.localizeConnected([]byte(in))); got != in {
			t.Errorf("localizeConnected(%q) = %q", in, got)
		}
	}
}
