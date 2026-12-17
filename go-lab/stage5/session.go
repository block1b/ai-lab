// stage5/session.go — 会话状态层。
//
// 职责边界：只忠实追加原文，不做窗口裁剪、不做摘要。
// 线程隔离由内部 sessions map[string] 承担，进程内共享一个实例即可；
// 生产替换成 Redis 实现时，保持 Append/History/Len/Clear 接口不变。 todo
package main

import (
	"sync"

	"github.com/cloudwego/eino/schema"
)

const defaultWindowTurns = 6

type SessionStore struct {
	mu         sync.RWMutex
	sessions   map[string][]*schema.Message  // todo redis(threadID) -> list<message>
	windowHint int
}

func newSessionStore(maxTurns int) *SessionStore {
	if maxTurns <= 0 {
		maxTurns = defaultWindowTurns
	}
	return &SessionStore{sessions: make(map[string][]*schema.Message), windowHint: maxTurns}
}

// WindowHint 返回读路径默认窗口轮数。
func (s *SessionStore) WindowHint() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.windowHint
}

// History 返回某 thread 的历史副本，避免外部改动内部切片。
func (s *SessionStore) History(threadID string) []*schema.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.sessions[threadID]
	out := make([]*schema.Message, len(src))
	copy(out, src)
	return out
}

// Append 只追加一轮问答原文；裁剪与摘要发生在读路径。
func (s *SessionStore) Append(threadID string, user, assistant *schema.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[threadID] = append(s.sessions[threadID], user, assistant)
}

func (s *SessionStore) Clear(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, threadID)
}

func (s *SessionStore) Len(threadID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions[threadID])
}
