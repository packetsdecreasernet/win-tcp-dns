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

// Upstream ist ein DNS-Server, den wir ausschliesslich per TCP ansprechen
// (optional TLS-verschluesselt = DNS over TLS, RFC 7858).
//
// Offene Verbindungen werden gepoolt: ohne Wiederverwendung kostet jede Query
// einen TCP-Handshake (bei DoT zusaetzlich einen TLS-Handshake), was die
// Aufloesung spuerbar verlangsamt. RFC 7766 erlaubt und empfiehlt Keep-Alive.
type Upstream struct {
	Addr      string // host:port
	TLS       bool
	TLSName   string // ServerName fuer die Zertifikatspruefung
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

// get liefert eine gepoolte Verbindung oder baut eine neue auf. reused sagt,
// ob die Verbindung aus dem Pool kam — eine solche kann vom Server bereits
// geschlossen worden sein, ohne dass wir es wissen, daher ist ein Fehler
// darauf kein echter Fehler, sondern ein Grund fuer genau einen Retry.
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

// reap schliesst abgelaufene Leerlaufverbindungen, damit wir keine Sockets
// halten, solange nichts los ist.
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

// Exchange schickt die Query per TCP zum Upstream und liefert die Antwort.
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
			break // frische Verbindung kaputt -> echter Fehler, kein Retry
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
	// Auf einer wiederverwendeten Verbindung kann theoretisch noch eine
	// verspaetete Antwort einer abgebrochenen Query liegen; wir verwerfen
	// alles, bis die Transaction-ID passt.
	for i := 0; i < 4; i++ {
		resp, err := readMsg(c)
		if err != nil {
			return nil, err
		}
		if msgID(resp) == msgID(q) {
			return resp, nil
		}
	}
	return nil, errors.New("kein passender transaction-id in der antwort")
}

// writeMsg schreibt eine DNS-Nachricht im TCP-Format: 2 Byte Laenge (Big
// Endian) gefolgt von der Nachricht selbst (RFC 1035 4.2.2).
func writeMsg(w io.Writer, msg []byte) error {
	if len(msg) > 65535 {
		return fmt.Errorf("dns-nachricht zu gross: %d byte", len(msg))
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

// Pool haelt mehrere Upstreams und merkt sich den zuletzt funktionierenden,
// damit nach einem Ausfall nicht jede Query erneut in den Timeout laeuft.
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
		logf("upstream %s fehlgeschlagen: %v", p.ups[idx], err)
	}
	return nil, nil, lastErr
}
