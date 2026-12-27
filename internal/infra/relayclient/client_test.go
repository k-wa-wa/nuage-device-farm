package relayclient_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/infra/relayclient"
)

func TestWSStreamCloseUnblocksStalledWrite(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	peerClosed := make(chan struct{})
	srvDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(srvDone)
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		// 意図的に一切読まず、送信側の Write を詰まらせる
		<-peerClosed
	}))
	defer func() {
		close(peerClosed)
		<-srvDone
		srv.Close()
	}()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	stream := relayclient.NewWSStream(conn)

	writeDone := make(chan error, 1)
	go func() {
		chunk := make([]byte, 32*1024)
		for {
			if _, err := stream.Write(chunk); err != nil {
				writeDone <- err
				return
			}
		}
	}()

	// TCP 送信バッファが埋まって Write が詰まるまで待つ
	time.Sleep(150 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.Close()
	}()

	select {
	case <-closeDone:
	case <-time.After(1 * time.Second):
		t.Fatal("WSStream.Close blocked on stalled Write")
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected Write to fail after Close")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("stalled Write did not unblock after Close")
	}
}

func TestWSStreamDoesNotDeadlockOnPingWhileWriteBlocked(t *testing.T) {
	// 相手が「全量を送り終えてから受信を読む」かつ途中で ping を送る条件でも固まらないこと
	const totalBytes = 16 * 1024 * 1024
	chunk := bytes.Repeat([]byte("A"), 32*1024)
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

		// 先に全量を送り切る（この間は受信を読まない）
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

		// 送り終えてからクライアントが送ってきた全量を読む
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
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	stream := relayclient.NewWSStream(conn)
	defer stream.Close()

	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sent := 0
		for sent < totalBytes {
			n := len(chunk)
			if totalBytes-sent < n {
				n = totalBytes - sent
			}
			if _, err := stream.Write(chunk[:n]); err != nil {
				select {
				case done <- err:
				default:
				}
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
			n, err := stream.Read(buf)
			if err != nil {
				select {
				case done <- err:
				default:
				}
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
	case err := <-done:
		t.Fatalf("stream failed: %v", err)
	case <-allDone:
	case <-time.After(10 * time.Second):
		t.Fatal("WSStream deadlocked on ping while Write was blocked")
	}

	select {
	case err := <-srvErr:
		if err != nil {
			t.Fatalf("server error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish reading")
	}
}
