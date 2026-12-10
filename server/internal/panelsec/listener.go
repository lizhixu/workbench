package panelsec

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"watchman/server/internal/settings"
)

// defaultSniffTimeout bounds how long a connection may stay silent before its
// first byte is classified as TLS or plaintext.
const defaultSniffTimeout = 1500 * time.Millisecond

// DynamicListener wraps a net.Listener to inspect incoming TCP connections.
// A connection whose first byte is a TLS ClientHello record (0x16) is wrapped
// in tls.Server so http.Server serves it as HTTPS; anything else is served as
// plaintext HTTP.
//
// Sniffing never runs on the Accept path: a background loop accepts raw
// sockets and classifies each one in its own goroutine (bounded by
// sniffTimeout), and Accept only hands out already-classified connections. A
// client that connects and sends nothing therefore cannot stall other
// clients. Classification must finish before Accept returns because
// http.Server type-asserts *tls.Conn before its first Read to populate
// Request.TLS; a lazily upgraded conn would make every TLS request look like
// plaintext.
type DynamicListener struct {
	net.Listener
	tlsConfig    *tls.Config
	settings     *settings.Store
	log          *slog.Logger
	sniffTimeout time.Duration

	startOnce sync.Once
	closeOnce sync.Once
	conns     chan net.Conn
	errs      chan error
	done      chan struct{}
	// sniffSem bounds the number of concurrent sniff goroutines so a flood of
	// half-open connections cannot spawn unbounded goroutines.
	sniffSem chan struct{}
}

// NewDynamicListener builds a sniffing dynamic TLS listener.
func NewDynamicListener(inner net.Listener, tlsConfig *tls.Config, st *settings.Store, log *slog.Logger) *DynamicListener {
	if log == nil {
		log = slog.Default()
	}
	return &DynamicListener{
		Listener:     inner,
		tlsConfig:    tlsConfig,
		settings:     st,
		log:          log,
		sniffTimeout: defaultSniffTimeout,
		conns:        make(chan net.Conn),
		errs:         make(chan error),
		done:         make(chan struct{}),
		sniffSem:     make(chan struct{}, 512),
	}
}

// prefixConn combines an already read byte slice with the remaining net.Conn stream.
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (l *DynamicListener) acceptLoop() {
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			select {
			case l.errs <- err:
			case <-l.done:
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Transient accept error: back off briefly instead of spinning.
			time.Sleep(20 * time.Millisecond)
			continue
		}
		// Bound concurrent sniffs: acquire a token without blocking the accept
		// loop; if all workers are busy, drop the connection instead of piling
		// up goroutines.
		select {
		case l.sniffSem <- struct{}{}:
			go l.sniff(raw)
		default:
			_ = raw.Close()
		}
	}
}

// sniff classifies one connection off the Accept path.
func (l *DynamicListener) sniff(raw net.Conn) {
	defer func() { <-l.sniffSem }()
	_ = raw.SetReadDeadline(time.Now().Add(l.sniffTimeout))
	var b [1]byte
	n, err := raw.Read(b[:])
	_ = raw.SetReadDeadline(time.Time{})
	if err != nil || n == 0 {
		// Client disconnected, timed out, or port-scanned without data.
		_ = raw.Close()
		return
	}
	pc := &prefixConn{Conn: raw, r: io.MultiReader(bytes.NewReader(b[:1]), raw)}
	var out net.Conn = pc
	if b[0] == 0x16 {
		out = tls.Server(pc, l.tlsConfig)
	}
	select {
	case l.conns <- out:
	case <-l.done:
		_ = out.Close()
	}
}

// Accept returns the next classified connection.
func (l *DynamicListener) Accept() (net.Conn, error) {
	if l.tlsConfig == nil {
		return l.Listener.Accept()
	}
	l.startOnce.Do(func() { go l.acceptLoop() })
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops handing out connections and closes the inner listener.
func (l *DynamicListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}
