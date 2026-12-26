package kubevirt

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"k8s.io/client-go/rest"
)

func TestConsoleWebSocketURLBuildsKubeVirtConsoleSubresourceURL(t *testing.T) {
	rawURL, err := consoleWebSocketURL("https://10.96.0.1:6443", "fjord-vms", "platform-portal-02", "console")
	if err != nil {
		t.Fatalf("build console websocket url: %v", err)
	}

	want := "wss://10.96.0.1:6443/apis/subresources.kubevirt.io/v1/namespaces/fjord-vms/virtualmachineinstances/platform-portal-02/console"
	if rawURL != want {
		t.Fatalf("expected %q, got %q", want, rawURL)
	}
}

func TestConsoleWebSocketURLRejectsUnsupportedScheme(t *testing.T) {
	if _, err := consoleWebSocketURL("ftp://10.96.0.1:6443", "fjord-vms", "platform-portal-02", "console"); err == nil {
		t.Fatalf("expected unsupported scheme error")
	}
}

func TestConsoleWebSocketURLForScreen(t *testing.T) {
	got, err := consoleWebSocketURL("https://10.0.0.1:6443", "fjord-vms", "platform-a", "vnc")
	want := "wss://10.0.0.1:6443/apis/subresources.kubevirt.io/v1/namespaces/fjord-vms/virtualmachineinstances/platform-a/vnc"
	if err != nil || got != want {
		t.Fatalf("%q %v", got, err)
	}
}

func TestScreenAndSerialSessionsAreSeparate(t *testing.T) {
	s := &ConsoleStreamer{}
	s.screens.begin("a")
	if s.ConsoleInUse("a") || !s.ScreenInUse("a") {
		t.Fatalf("serial in use %t, screen in use %t", s.ConsoleInUse("a"), s.ScreenInUse("a"))
	}
}

// A user who loses access has the request cancelled, and the console must end with it.
func TestConsoleEndsWithItsRequest(t *testing.T) {
	upgrader := websocket.Upgrader{}
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("login:"))
		_, _, _ = conn.ReadMessage()
	}))
	defer cluster.Close()
	streamer := &ConsoleStreamer{namespace: "fjord-vms", restConfig: &rest.Config{Host: cluster.URL}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = streamer.StreamVirtualMachineConsole(w, r.WithContext(ctx), domain.VirtualMachine{ID: "vm"})
	}))
	defer api.Close()
	browser, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(api.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	_ = browser.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, message, err := browser.ReadMessage(); err != nil || string(message) != "login:" {
		t.Fatalf("%q %v", message, err)
	}
	cancel()
	_, _, err = browser.ReadMessage()
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("still open: %v", err)
	}
}
