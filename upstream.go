package main

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Upstream is a DNS server we talk to over TCP only, optionally wrapped in TLS
// (DNS over TLS, RFC 7858).
//
// Open connections are pooled: without reuse every query costs a TCP handshake,
// plus a TLS handshake when DoT is on, which is clearly noticeable during name
// resolution. RFC 7766 explicitly allows and recommends keeping them alive.
type Upstream struct {
	Addr      string // host:port
	TLS       bool
	TLSName   string // ServerName used for certificate verification
	Timeout   time.Duration
	IdleAfter time.Duration

	mu   sync.Mutex
	idle []*pooledConn
}

type pooledConn struct {
	net.Conn
	expires time.Time
}

func (u *Upstream) String() string {
	if u.TLS {
		return "tls://" + u.Addr
	}
	return "tcp://" + u.Addr
}

func (u *Upstream) dial() (net.Conn, error) {
	d := &net.Dialer{Timeout: u.Timeout}
	if !u.TLS {
		c, err := d.Dial("tcp", u.Addr)
		if err != nil {
			return nil, err
		}
		_ = c.(*net.TCPConn).SetKeepAlive(true)
		return c, nil
	}
	name := u.TLSName
	if name == "" {
		host, _, err := net.SplitHostPort(u.Addr)
		if err != nil {
			return nil, err
		}
		name = host
	}
	return tls.DialWithDialer(d, "tcp", u.Addr, &tls.Config{
		ServerName: name,
		MinVersion: tls.VersionTLS12,
	})
}

// get returns a pooled connection or dials a new one. reused reports whether it
// came from the pool - such a connection may have been closed by the server
// without us noticing, so an error on it is not a real failure but a reason for
// exactly one retry.
func (u *Upstream) get() (c net.Conn, reused bool, err error) {
	u.mu.Lock()
	now := time.Now()
	for len(u.idle) > 0 {
		pc := u.idle[len(u.idle)-1]
		u.idle = u.idle[:len(u.idle)-1]
		if pc.expires.After(now) {
			u.mu.Unlock()
			return pc.Conn, true, nil
		}
		pc.Close()
	}
	u.mu.Unlock()

	c, err = u.dial()
	return c, false, err
}

func (u *Upstream) put(c net.Conn) {
	u.mu.Lock()
	if len(u.idle) >= 8 {
		u.mu.Unlock()
		c.Close()
		return
	}
	u.idle = append(u.idle, &pooledConn{Conn: c, expires: time.Now().Add(u.IdleAfter)})
	u.mu.Unlock()
}

// reap closes expired idle connections so we do not hold sockets open while
// nothing is going on.
func (u *Upstream) reap() {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now()
	keep := u.idle[:0]
	for _, pc := range u.idle {
		if pc.expires.After(now) {
			keep = append(keep, pc)
		} else {
			pc.Close()
		}
	}
	u.idle = keep
}

// Exchange sends the query to the upstream over TCP and returns the response.
func (u *Upstream) Exchange(q []byte) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		c, reused, err := u.get()
		if err != nil {
			return nil, err
		}
		resp, err := roundtrip(c, q, u.Timeout)
		if err == nil {
			u.put(c)
			return resp, nil
		}
		c.Close()
		lastErr = err
		if !reused {
			break // a fresh connection failing is a real error, not worth retrying
		}
	}
	return nil, lastErr
}

func roundtrip(c net.Conn, q []byte, timeout time.Duration) ([]byte, error) {
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	if err := writeMsg(c, q); err != nil {
		return nil, err
	}
	// A reused connection may still carry a late response to a query we gave
	// up on, so discard anything until the transaction ID matches.
	for i := 0; i < 4; i++ {
		resp, err := readMsg(c)
		if err != nil {
			return nil, err
		}
		if msgID(resp) == msgID(q) {
			return resp, nil
		}
	}
	return nil, errors.New("no response with a matching transaction id")
}

// writeMsg writes a DNS message in TCP framing: two length bytes (big endian)
// followed by the message itself (RFC 1035 section 4.2.2).
func writeMsg(w io.Writer, msg []byte) error {
	if len(msg) > 65535 {
		return fmt.Errorf("dns message too large: %d bytes", len(msg))
	}
	buf := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(buf, uint16(len(msg)))
	copy(buf[2:], msg)
	_, err := w.Write(buf)
	return err
}

func readMsg(r io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint16(l[:])
	if n < headerLen {
		return nil, errFormat
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// Pool holds several upstreams and remembers the last one that worked, so that
// after an outage not every single query runs into the same timeout again.
type Pool struct {
	ups []*Upstream
	mu  sync.Mutex
	cur int
}

func NewPool(ups []*Upstream) *Pool {
	p := &Pool{ups: ups}
	go func() {
		for range time.Tick(15 * time.Second) {
			for _, u := range p.ups {
				u.reap()
			}
		}
	}()
	return p
}

func (p *Pool) Exchange(q []byte) ([]byte, *Upstream, error) {
	p.mu.Lock()
	start := p.cur
	p.mu.Unlock()

	var lastErr error
	for i := 0; i < len(p.ups); i++ {
		idx := (start + i) % len(p.ups)
		resp, err := p.ups[idx].Exchange(q)
		if err == nil {
			if i != 0 {
				p.mu.Lock()
				p.cur = idx
				p.mu.Unlock()
			}
			return resp, p.ups[idx], nil
		}
		lastErr = err
		logf("upstream %s failed: %v", p.ups[idx], err)
	}
	return nil, nil, lastErr
}
