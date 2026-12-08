package panelsec

import (
	"net"
	"sync"
)

// ReloadableListener lets the panel move to another listen port without
// restarting the process.
//
// http.Server.Serve keeps accepting on this wrapper for its whole lifetime.
// Swap closes the old socket and continues on the new one; because Accept
// treats "the socket I was waiting on was swapped away" as a retry rather than
// an error, Serve never sees the close and the process stays up. Only Close —
// the real shutdown — ends Accept with net.ErrClosed, which Serve reports as
// http.ErrServerClosed.
type ReloadableListener struct {
	mu     sync.Mutex
	cur    net.Listener
	closed bool
}

// NewReloadableListener wraps the bootstrap listener.
func NewReloadableListener(inner net.Listener) *ReloadableListener {
	return &ReloadableListener{cur: inner}
}

// Accept waits on the current socket. A connection error caused by a Swap is
// swallowed and retried on the new socket; any other error is returned so the
// server can surface it.
func (l *ReloadableListener) Accept() (net.Conn, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, net.ErrClosed
		}
		cur := l.cur
		l.mu.Unlock()

		conn, err := cur.Accept()
		if err == nil {
			return conn, nil
		}

		l.mu.Lock()
		closed := l.closed
		moved := l.cur != cur
		l.mu.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
		if moved {
			// The old socket was closed by Swap; keep serving on the new one.
			continue
		}
		return nil, err
	}
}

// Swap installs next as the live socket and closes the previous one. It
// returns the previous listener (already closed) for logging.
func (l *ReloadableListener) Swap(next net.Listener) net.Listener {
	l.mu.Lock()
	old := l.cur
	l.cur = next
	l.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return old
}

// Close ends Accept with net.ErrClosed so http.Server shuts down normally.
func (l *ReloadableListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	cur := l.cur
	l.mu.Unlock()
	if cur == nil {
		return nil
	}
	return cur.Close()
}

// Addr reports the address of the live socket.
func (l *ReloadableListener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == nil {
		return nil
	}
	return l.cur.Addr()
}
