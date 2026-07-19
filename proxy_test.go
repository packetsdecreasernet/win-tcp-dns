package main

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// buildQuery baut eine Standard-Query. bufsize > 0 haengt einen OPT-RR an.
func buildQuery(id uint16, name string, qtype uint16, bufsize uint16) []byte {
	var b bytes.Buffer
	hdr := make([]byte, headerLen)
	binary.BigEndian.PutUint16(hdr[0:2], id)
	hdr[2] = 0x01 // RD
	binary.BigEndian.PutUint16(hdr[4:6], 1)
	if bufsize > 0 {
		binary.BigEndian.PutUint16(hdr[10:12], 1) // ARCOUNT
	}
	b.Write(hdr)
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		b.WriteByte(byte(len(label)))
		b.WriteString(label)
	}
	b.WriteByte(0)
	_ = binary.Write(&b, binary.BigEndian, qtype)
	_ = binary.Write(&b, binary.BigEndian, uint16(1)) // IN
	if bufsize > 0 {
		b.WriteByte(0)                                     // root name
		_ = binary.Write(&b, binary.BigEndian, uint16(41)) // OPT
		_ = binary.Write(&b, binary.BigEndian, bufsize)    // "CLASS" = Buffergroesse
		b.Write([]byte{0, 0, 0, 0, 0, 0})                  // TTL + RDLEN
	}
	return b.Bytes()
}

// stubUpstream ist ein TCP-DNS-Server, der auf jede Query mit padLen Bytes
// Fuellmaterial hinter der Question antwortet.
func stubUpstream(t *testing.T, padLen int) (addr string, queries *int32Counter) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	counter := &int32Counter{}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					q, err := readMsg(c)
					if err != nil {
						return
					}
					counter.inc()
					end, err := questionEnd(q)
					if err != nil {
						return
					}
					resp := make([]byte, end, end+padLen)
					copy(resp, q[:end])
					resp[2] |= 0x80 // QR
					resp[3] |= 0x80 // RA
					binary.BigEndian.PutUint16(resp[6:8], 1)
					binary.BigEndian.PutUint16(resp[10:12], 0)
					resp = append(resp, bytes.Repeat([]byte{0xAB}, padLen)...)
					if writeMsg(c, resp) != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), counter
}

func newTestServer(t *testing.T, upstreamAddr string) *server {
	t.Helper()
	return &server{
		pool: NewPool([]*Upstream{{
			Addr: upstreamAddr, Timeout: 2 * time.Second, IdleAfter: 10 * time.Second,
		}}),
		sem: make(chan struct{}, 16),
	}
}

// listenLocal startet UDP+TCP auf einem freien Port und liefert die Adresse.
func listenLocal(t *testing.T, s *server) string {
	t.Helper()
	// Port zunaechst per UDP reservieren geht nicht portabel; wir probieren
	// hohe Ports durch, bis beide Protokolle frei sind.
	for port := 15300; port < 15400; port++ {
		addr := "127.0.0.1:" + itoa(port)
		if s.listenUDP(addr) != nil {
			continue
		}
		if s.listenTCP(addr) != nil {
			continue
		}
		return addr
	}
	t.Fatal("kein freier port")
	return ""
}

func TestUDPQueryForwardedOverTCP(t *testing.T) {
	up, counter := stubUpstream(t, 0)
	s := newTestServer(t, up)
	addr := listenLocal(t, s)

	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	q := buildQuery(0x1234, "example.com", 1, 4096)
	if _, err := c.Write(q); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	resp := buf[:n]

	if got := msgID(resp); got != 0x1234 {
		t.Errorf("transaction id = %#x, erwartet 0x1234", got)
	}
	if resp[2]&0x80 == 0 {
		t.Error("QR-bit nicht gesetzt")
	}
	if got := describe(resp); got != "example.com./A" {
		t.Errorf("question section = %q", got)
	}
	if counter.get() != 1 {
		t.Errorf("upstream sah %d queries, erwartet 1", counter.get())
	}
}

func TestTCPQueryAndConnectionReuse(t *testing.T) {
	up, counter := stubUpstream(t, 0)
	s := newTestServer(t, up)
	addr := listenLocal(t, s)

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Mehrere Queries ueber dieselbe Client-Verbindung, wie es der
	// Windows-Resolver macht.
	for i := 0; i < 3; i++ {
		id := uint16(100 + i)
		if err := writeMsg(c, buildQuery(id, "test.local", 28, 0)); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, err := readMsg(c)
		if err != nil {
			t.Fatal(err)
		}
		if msgID(resp) != id {
			t.Fatalf("query %d: id = %d", i, msgID(resp))
		}
	}
	if counter.get() != 3 {
		t.Errorf("upstream sah %d queries, erwartet 3", counter.get())
	}
	// Nach den Queries muss genau eine Upstream-Verbindung im Pool liegen —
	// sonst wird pro Query neu verbunden.
	u := s.pool.ups[0]
	u.mu.Lock()
	idle := len(u.idle)
	u.mu.Unlock()
	if idle != 1 {
		t.Errorf("%d leerlaufverbindungen im pool, erwartet 1", idle)
	}
}

func TestUDPResponseTruncatedWhenTooLarge(t *testing.T) {
	up, _ := stubUpstream(t, 2000) // Antwort deutlich groesser als 512 Byte
	s := newTestServer(t, up)
	addr := listenLocal(t, s)

	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Ohne EDNS: Limit 512 -> muss gekuerzt werden, TC gesetzt.
	if _, err := c.Write(buildQuery(1, "big.example", 1, 0)); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 65535)
	n, _ := c.Read(buf)
	if n > 512 {
		t.Errorf("antwort ist %d byte, erwartet <= 512", n)
	}
	if buf[2]&0x02 == 0 {
		t.Error("TC-bit nicht gesetzt")
	}

	// Mit EDNS 4096: passt, darf nicht gekuerzt werden.
	if _, err := c.Write(buildQuery(2, "big.example", 1, 4096)); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _ = c.Read(buf)
	if n < 2000 {
		t.Errorf("antwort ist %d byte, erwartet ungekuerzt (> 2000)", n)
	}
	if buf[2]&0x02 != 0 {
		t.Error("TC-bit gesetzt, obwohl die antwort passt")
	}
}

func TestServfailWhenUpstreamUnreachable(t *testing.T) {
	// Port 1 ist garantiert tot.
	s := &server{
		pool: NewPool([]*Upstream{{Addr: "127.0.0.1:1", Timeout: 500 * time.Millisecond, IdleAfter: time.Second}}),
		sem:  make(chan struct{}, 4),
	}
	addr := listenLocal(t, s)

	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(buildQuery(7, "example.com", 1, 4096)); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("keine antwort erhalten (windows liefe in den timeout): %v", err)
	}
	if msgID(buf[:n]) != 7 {
		t.Error("falsche transaction id in der SERVFAIL-antwort")
	}
	if got := rcode(buf[:n]); got != 2 {
		t.Errorf("rcode = %d, erwartet 2 (SERVFAIL)", got)
	}
}

func TestFailoverToSecondUpstream(t *testing.T) {
	good, counter := stubUpstream(t, 0)
	p := NewPool([]*Upstream{
		{Addr: "127.0.0.1:1", Timeout: 500 * time.Millisecond, IdleAfter: time.Second},
		{Addr: good, Timeout: time.Second, IdleAfter: time.Second},
	})
	resp, up, err := p.Exchange(buildQuery(9, "example.com", 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if msgID(resp) != 9 || counter.get() != 1 {
		t.Errorf("antwort kam nicht vom zweiten upstream (%s)", up)
	}
	// Der funktionierende Upstream muss jetzt der bevorzugte sein.
	if p.cur != 1 {
		t.Errorf("pool.cur = %d, erwartet 1 (sticky failover)", p.cur)
	}
}

func TestStaleConnectionIsRetried(t *testing.T) {
	up, counter := stubUpstream(t, 0)
	u := &Upstream{Addr: up, Timeout: time.Second, IdleAfter: time.Minute}

	if _, err := u.Exchange(buildQuery(1, "a.example", 1, 0)); err != nil {
		t.Fatal(err)
	}
	// Verbindung im Pool von aussen kaputt machen — simuliert einen Upstream,
	// der die Leerlaufverbindung seinerseits geschlossen hat.
	u.mu.Lock()
	u.idle[0].Conn.Close()
	u.mu.Unlock()

	if _, err := u.Exchange(buildQuery(2, "b.example", 1, 0)); err != nil {
		t.Fatalf("tote poolverbindung wurde nicht neu aufgebaut: %v", err)
	}
	if counter.get() != 2 {
		t.Errorf("upstream sah %d queries, erwartet 2", counter.get())
	}
}

func TestEDNSUDPSize(t *testing.T) {
	if got := ednsUDPSize(buildQuery(1, "example.com", 1, 0)); got != 512 {
		t.Errorf("ohne OPT: %d, erwartet 512", got)
	}
	if got := ednsUDPSize(buildQuery(1, "example.com", 1, 4096)); got != 4096 {
		t.Errorf("mit OPT 4096: %d", got)
	}
	if got := ednsUDPSize(buildQuery(1, "example.com", 1, 100)); got != 512 {
		t.Errorf("mit OPT 100: %d, erwartet 512 (untergrenze)", got)
	}
	// Kein Absturz bei Muell.
	ednsUDPSize([]byte{0, 1, 2})
	ednsUDPSize(append(buildQuery(1, "example.com", 1, 4096), 0xFF))
}

func TestMalformedInputDoesNotPanic(t *testing.T) {
	q := buildQuery(1, "example.com", 1, 4096)
	for i := 0; i < len(q); i++ {
		truncated := q[:i]
		ednsUDPSize(truncated)
		describe(truncated)
		errorReply(truncated, 2)
		truncate(truncated, 512)
	}
	// Namenslaenge zeigt ueber das Paketende hinaus.
	evil := append([]byte{}, q...)
	evil[headerLen] = 0xFF
	ednsUDPSize(evil)
	describe(evil)
	errorReply(evil, 2)
}

func TestWithPort(t *testing.T) {
	cases := map[string]string{
		"1.1.1.1":              "1.1.1.1:53",
		"1.1.1.1:5353":         "1.1.1.1:5353",
		"::1":                  "[::1]:53",
		"[::1]:53":             "[::1]:53",
		"dns.google":           "dns.google:53",
		"dns.google:853":       "dns.google:853",
		"2606:4700:4700::1111": "[2606:4700:4700::1111]:53",
	}
	for in, want := range cases {
		if got := withPort(in, "53"); got != want {
			t.Errorf("withPort(%q) = %q, erwartet %q", in, got, want)
		}
	}
}

type int32Counter struct {
	mu sync.Mutex
	n  int
}

func (c *int32Counter) inc() { c.mu.Lock(); c.n++; c.mu.Unlock() }
func (c *int32Counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
