package hub

import (
	"context"
	"sync"
)

// ForwardHub は貸出 ID ごとに進行中の中継キャンセル関数を保持する。
type ForwardHub struct {
	mu    sync.Mutex
	conns map[string]map[uint64]context.CancelFunc
	seq   uint64
}

// New は新しい ForwardHub を生成する。
func New() *ForwardHub {
	return &ForwardHub{
		conns: make(map[string]map[uint64]context.CancelFunc),
	}
}

// Register は貸出に紐づく中継接続を登録し、解除関数を返す。
func (h *ForwardHub) Register(leaseID string, cancel context.CancelFunc) func() {
	h.mu.Lock()
	h.seq++
	id := h.seq
	set, ok := h.conns[leaseID]
	if !ok {
		set = make(map[uint64]context.CancelFunc)
		h.conns[leaseID] = set
	}
	set[id] = cancel
	h.mu.Unlock()

	return func() {
		h.mu.Lock()
		if cur, ok := h.conns[leaseID]; ok {
			delete(cur, id)
			if len(cur) == 0 {
				delete(h.conns, leaseID)
			}
		}
		h.mu.Unlock()
	}
}

// Disconnect は指定貸出のすべての中継接続を即座に切断する。
func (h *ForwardHub) Disconnect(leaseID string) int {
	h.mu.Lock()
	set := h.conns[leaseID]
	delete(h.conns, leaseID)
	h.mu.Unlock()

	for _, cancel := range set {
		cancel()
	}
	return len(set)
}
