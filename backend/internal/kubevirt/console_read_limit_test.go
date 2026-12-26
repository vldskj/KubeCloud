package kubevirt

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A browser may not send the API one message larger than a console needs: the proxy would hold it in memory
// whole before passing it on.
func TestConsoleProxyRefusesHugeClientMessages(t *testing.T) {
	received := make(chan int, 1)
	upgrader := websocket.Upgrader{}
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			received <- len(payload)
		}
	}))
	defer upstreamServer.Close()
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(upstreamServer.URL, "http"), nil)
		if err != nil {
			t.Errorf("dial upstream: %v", err)
			return
		}
		client, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		proxyWebSockets(client, upstream, func() int { return websocket.CloseNormalClosure })
	}))
	defer proxyServer.Close()

	browser, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	_ = browser.WriteMessage(websocket.BinaryMessage, make([]byte, consoleReadLimit+1))
	select {
	case n := <-received:
		t.Fatalf("a %d-byte message reached the VM", n)
	case <-time.After(2 * time.Second):
	}
	_ = browser.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := browser.ReadMessage(); err == nil {
		t.Fatal("the connection stayed open")
	}
}
