package cli_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/cli"
)

func TestBridgeTCPAndWSDoesNotDeadlockOnPingWhileWriteBlocked(t *testing.T) {
	// サーバー側が「全量を送り終えてから受信を読む」かつ途中で ping を送る条件でも固まらないこと
	const totalBytes = 16 * 1024 * 1024
	chunk := bytes.Repeat([]byte("B"), 32*1024)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srvErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			srvErr <- err
			return
		}
		defer c.Close()

		var wmu sync.Mutex
		stopPing := make(chan struct{})
		pingDone := make(chan struct{})
		go func() {
			defer close(pingDone)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopPing:
					return
				case <-ticker.C:
					if !wmu.TryLock() {
						continue
					}
					err := c.WriteMessage(websocket.PingMessage, []byte("p"))
					wmu.Unlock()
					if err != nil {
						return
					}
				}
			}
		}()

		sent := 0
		for sent < totalBytes {
			n := len(chunk)
			if totalBytes-sent < n {
				n = totalBytes - sent
			}
			wmu.Lock()
			err := c.WriteMessage(websocket.BinaryMessage, chunk[:n])
			wmu.Unlock()
			if err != nil {
				close(stopPing)
				<-pingDone
				srvErr <- err
				return
			}
			sent += n
		}
		close(stopPing)
		<-pingDone

		received := 0
		for received < totalBytes {
			msgType, data, err := c.ReadMessage()
			if err != nil {
				srvErr <- err
				return
			}
			if msgType == websocket.BinaryMessage {
				received += len(data)
			}
		}
		srvErr <- nil
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	c1, c2 := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- cli.BridgeTCPAndWS(ctx, c2, wsConn)
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	ioErr := make(chan error, 2)
	go func() {
		defer wg.Done()
		sent := 0
		for sent < totalBytes {
			n := len(chunk)
			if totalBytes-sent < n {
				n = totalBytes - sent
			}
			if _, err := c1.Write(chunk[:n]); err != nil {
				ioErr <- err
				return
			}
			sent += n
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		got := 0
		for got < totalBytes {
			n, err := c1.Read(buf)
			if err != nil && err != io.EOF {
				ioErr <- err
				return
			}
			got += n
		}
	}()

	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	select {
	case err := <-ioErr:
		t.Fatalf("bridge io failed: %v", err)
	case <-allDone:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("BridgeTCPAndWS deadlocked on ping while Write was blocked")
	}
	_ = c1.Close()

	select {
	case err := <-srvErr:
		if err != nil {
			t.Fatalf("server error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish reading")
	}
}
