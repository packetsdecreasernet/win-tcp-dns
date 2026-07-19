package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

var verbose bool

func logf(format string, a ...any) {
	log.Printf(format, a...)
}

func vlogf(format string, a ...any) {
	if verbose {
		log.Printf(format, a...)
	}
}

func main() {
	var (
		listen   = flag.String("listen", "127.0.0.1:53,[::1]:53", "Lokale Adressen (UDP+TCP), kommagetrennt")
		upstream = flag.String("upstream", "1.1.1.1,8.8.8.8", "Upstream-Resolver, kommagetrennt. Reihenfolge = Prioritaet")
		useTLS   = flag.Bool("tls", false, "DNS over TLS zum Upstream (Port 853 statt 53)")
		tlsName  = flag.String("tls-name", "", "Erwarteter Zertifikatsname, z.B. cloudflare-dns.com (Standard: die IP/der Host selbst)")
		timeout  = flag.Duration("timeout", 4*time.Second, "Timeout pro Upstream-Anfrage")
		idle     = flag.Duration("idle", 25*time.Second, "Wie lange TCP-Verbindungen zum Upstream offen bleiben")
		maxConc  = flag.Int("max-concurrent", 256, "Maximal gleichzeitig bearbeitete Anfragen")
		v        = flag.Bool("v", false, "Jede Anfrage protokollieren")
	)
	flag.Parse()
	verbose = *v

	log.SetFlags(log.Ltime)

	defPort := "53"
	if *useTLS {
		defPort = "853"
	}
	var ups []*Upstream
	for _, a := range split(*upstream) {
		ups = append(ups, &Upstream{
			Addr:      withPort(a, defPort),
			TLS:       *useTLS,
			TLSName:   *tlsName,
			Timeout:   *timeout,
			IdleAfter: *idle,
		})
	}
	if len(ups) == 0 {
		log.Fatal("kein upstream angegeben")
	}

	srv := &server{pool: NewPool(ups), sem: make(chan struct{}, *maxConc)}

	var started int
	for _, addr := range split(*listen) {
		addr = withPort(addr, "53")
		if err := srv.listenUDP(addr); err != nil {
			logf("UDP %s: %v", addr, err)
		} else {
			started++
			logf("lausche UDP %s", addr)
		}
		if err := srv.listenTCP(addr); err != nil {
			logf("TCP %s: %v", addr, err)
		} else {
			started++
			logf("lausche TCP %s", addr)
		}
	}
	if started == 0 {
		log.Fatal("kein listener konnte gestartet werden (port 53 belegt oder keine adminrechte?)")
	}
	for _, u := range ups {
		logf("upstream: %s", u)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	logf("beende")
}

type server struct {
	pool *Pool
	sem  chan struct{}
	wg   sync.WaitGroup
}

func (s *server) listenUDP(addr string) error {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	go func() {
		// 64 KiB: die maximale Groesse einer UDP-Nutzlast. Ueber Loopback
		// kommen durchaus grosse EDNS-Queries an.
		buf := make([]byte, 65535)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				logf("udp read: %v", err)
				return
			}
			if n < headerLen {
				continue
			}
			q := make([]byte, n)
			copy(q, buf[:n])
			s.spawn(func() { s.handleUDP(pc, from, q) })
		}
	}()
	return nil
}

func (s *server) handleUDP(pc net.PacketConn, to net.Addr, q []byte) {
	resp := s.resolve(q, "udp")
	if resp == nil {
		return
	}
	// Antworten, die nicht in den vom Client angekuendigten Puffer passen,
	// muessen gekuerzt werden — der Client fragt dann per TCP nach und landet
	// wieder bei uns.
	resp = truncate(resp, ednsUDPSize(q))
	if err := pc.SetWriteDeadline(time.Now().Add(2 * time.Second)); err == nil {
		if _, err := pc.WriteTo(resp, to); err != nil {
			vlogf("udp write an %s: %v", to, err)
		}
	}
}

func (s *server) listenTCP(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				logf("tcp accept: %v", err)
				return
			}
			s.spawn(func() { s.handleTCP(c) })
		}
	}()
	return nil
}

func (s *server) handleTCP(c net.Conn) {
	defer c.Close()
	for {
		// Der Windows-Resolver haelt TCP-Verbindungen offen und stellt
		// mehrere Anfragen darueber, daher die Schleife.
		if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return
		}
		q, err := readMsg(c)
		if err != nil {
			return
		}
		resp := s.resolve(q, "tcp")
		if resp == nil {
			return
		}
		if err := c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		if err := writeMsg(c, resp); err != nil {
			return
		}
	}
}

// resolve reicht die Anfrage an den Upstream weiter. Bei Fehlern gibt es eine
// SERVFAIL-Antwort statt gar nichts — sonst wartet Windows in den Timeout.
func (s *server) resolve(q []byte, proto string) []byte {
	start := time.Now()
	resp, up, err := s.pool.Exchange(q)
	if err != nil {
		logf("%s %s: %v", proto, describe(q), err)
		return errorReply(q, 2) // SERVFAIL
	}
	vlogf("%s %s -> %s rcode=%d %d byte in %v",
		proto, describe(q), up, rcode(resp), len(resp), time.Since(start).Round(time.Millisecond))
	return resp
}

// spawn begrenzt die Zahl paralleler Anfragen, damit ein Query-Sturm nicht
// beliebig viele Upstream-Verbindungen aufmacht.
func (s *server) spawn(fn func()) {
	select {
	case s.sem <- struct{}{}:
	default:
		vlogf("anfrage verworfen: limit erreicht")
		return
	}
	s.wg.Add(1)
	go func() {
		defer func() { <-s.sem; s.wg.Done() }()
		fn()
	}()
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// withPort haengt den Standardport an, falls keiner angegeben wurde.
// Beruecksichtigt IPv6-Literale wie ::1 bzw. [::1]:53.
func withPort(addr, port string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	if ip := net.ParseIP(addr); ip != nil && ip.To4() == nil {
		return fmt.Sprintf("[%s]:%s", addr, port)
	}
	return addr + ":" + port
}
