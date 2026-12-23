package main

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errPopupClosed       = errors.New("mattermost window is closed")
	errPopupCloseTimeout = errors.New("timed out waiting for mattermost window to close")
)

type popupSession struct {
	readyCh chan struct{}
	doneCh  chan struct{}
	initErr error
	closing atomic.Bool
}

type popupSessionCallbacks struct {
	startThread   func(sess *popupSession)
	postOpen      func(handle uintptr)
	postClose     func(handle uintptr)
	onStateChange func(open bool)
	closeTimeout  time.Duration
}

type popupSessionManager struct {
	cb popupSessionCallbacks

	mu         sync.Mutex
	closed     bool
	handle     uintptr
	pendingURL string
	hasPending bool
	session    *popupSession
}

func newPopupSessionManager(cb popupSessionCallbacks) *popupSessionManager {
	if cb.closeTimeout <= 0 {
		cb.closeTimeout = 3 * time.Second
	}
	return &popupSessionManager{cb: cb}
}

func (m *popupSessionManager) Open(rawURL string) error {
	targetURL := strings.TrimSpace(rawURL)
	if targetURL == "" {
		return errors.New("url is required")
	}

	var sess *popupSession
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return errPopupClosed
		}
		if m.session != nil && m.session.closing.Load() {
			closingSess := m.session
			m.mu.Unlock()
			select {
			case <-closingSess.doneCh:
			case <-time.After(m.cb.closeTimeout):
				return errors.New("mattermost window is still closing")
			}
			continue
		}
		m.pendingURL = targetURL
		m.hasPending = true
		sess = m.session
		if sess == nil {
			sess = &popupSession{
				readyCh: make(chan struct{}),
				doneCh:  make(chan struct{}),
			}
			m.session = sess
			go m.cb.startThread(sess)
		}
		m.mu.Unlock()
		break
	}

	<-sess.readyCh
	if sess.initErr != nil {
		return sess.initErr
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errPopupClosed
	}
	if m.session != sess || sess.closing.Load() || m.handle == 0 {
		m.mu.Unlock()
		return errors.New("mattermost window is unavailable")
	}
	handle := m.handle
	m.mu.Unlock()

	if m.cb.postOpen != nil {
		m.cb.postOpen(handle)
	}
	return nil
}

// ForceClose tears down the active popup session without permanently closing the opener.
// If teardown times out, the live session reference is preserved so subsequent Open() calls
// cannot spawn a second concurrent session against the same WebView2 user data directory.
func (m *popupSessionManager) ForceClose() error {
	m.mu.Lock()
	sess := m.session
	handle := m.handle
	if sess == nil {
		m.mu.Unlock()
		return nil
	}
	sess.closing.Store(true)
	m.pendingURL = ""
	m.hasPending = false
	m.mu.Unlock()

	if handle == 0 {
		select {
		case <-sess.readyCh:
		case <-sess.doneCh:
		case <-time.After(m.cb.closeTimeout):
		}
		m.mu.Lock()
		if m.session == sess {
			handle = m.handle
		}
		m.mu.Unlock()
	}

	if handle != 0 && m.cb.postClose != nil {
		m.cb.postClose(handle)
	}

	select {
	case <-sess.doneCh:
		return nil
	case <-time.After(m.cb.closeTimeout):
		return errPopupCloseTimeout
	}
}

// IsOpen reports whether an active popup window currently exists (including one still tearing down).
func (m *popupSessionManager) IsOpen() bool {
	m.mu.Lock()
	open := m.session != nil && m.handle != 0 && !m.closed
	m.mu.Unlock()
	return open
}

func (m *popupSessionManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	sess := m.session
	handle := m.handle
	if sess != nil {
		sess.closing.Store(true)
	}
	m.pendingURL = ""
	m.hasPending = false
	m.mu.Unlock()

	if sess == nil {
		return
	}
	if handle == 0 {
		select {
		case <-sess.readyCh:
		case <-sess.doneCh:
		case <-time.After(m.cb.closeTimeout):
		}
		m.mu.Lock()
		if m.session == sess {
			handle = m.handle
		}
		m.mu.Unlock()
	}
	if handle != 0 && m.cb.postClose != nil {
		m.cb.postClose(handle)
	}

	select {
	case <-sess.doneCh:
	case <-time.After(m.cb.closeTimeout):
	}
}

func (m *popupSessionManager) isClosed() bool {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	return closed
}

// publishHandle records the created window handle on the active session unless shutdown already began.
func (m *popupSessionManager) publishHandle(sess *popupSession, handle uintptr) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || sess.closing.Load() || m.session != sess {
		return false
	}
	m.handle = handle
	return true
}

// takePendingURL atomically pops the latest queued URL if the session is still open.
func (m *popupSessionManager) takePendingURL() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasPending || m.closed || (m.session != nil && m.session.closing.Load()) {
		return "", false
	}
	target := m.pendingURL
	m.pendingURL = ""
	m.hasPending = false
	return target, true
}

// finishSession must be deferred by the session's owning goroutine/thread so session cleanup
// happens strictly after all OS/WebView2 resources and directory locks have been released.
func (m *popupSessionManager) finishSession(sess *popupSession, notifiedOpen bool) {
	m.mu.Lock()
	if m.session == sess {
		m.session = nil
		m.handle = 0
		m.pendingURL = ""
		m.hasPending = false
	}
	m.mu.Unlock()

	if notifiedOpen && m.cb.onStateChange != nil {
		m.cb.onStateChange(false)
	}
	close(sess.doneCh)
}

func (m *popupSessionManager) notifyOpen() {
	if m.cb.onStateChange != nil {
		m.cb.onStateChange(true)
	}
}
