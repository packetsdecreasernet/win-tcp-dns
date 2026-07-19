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
		listen   = flag.String("listen", "127.0.0.1:53,[::1]:53", "local addresses to listen on (UDP+TCP), comma separated")
		upstream = flag.String("upstream", "1.1.1.1,8.8.8.8", "upstream resolvers, comma separated, in order of preference")
		useTLS   = flag.Bool("tls", false, "use DNS over TLS towards the upstream (default port becomes 853)")
		tlsName  = flag.String("tls-name", "", "expected certificate name, e.g. cloudflare-dns.com (default: the host itself)")
		timeout  = flag.Duration("timeout", 4*time.Second, "timeout per upstream query")
		idle     = flag.Duration("idle", 25*time.Second, "how long upstream TCP connections are kept open")
		maxConc  = flag.Int("max-concurrent", 256, "maximum number of queries handled at the same time")
		v        = flag.Bool("v", false, "log every query")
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
		log.Fatal("no upstream given")
	}

	srv := &server{pool: NewPool(ups), sem: make(chan struct{}, *maxConc)}

	var started int
	for _, addr := range split(*listen) {
		addr = withPort(addr, "53")
		if err := srv.listenUDP(addr); err != nil {
			logf("UDP %s: %v", addr, err)
		} else {
			started++
			logf("listening on UDP %s", addr)
		}
		if err := srv.listenTCP(addr); err != nil {
			logf("TCP %s: %v", addr, err)
		} else {
			started++
			logf("listening on TCP %s", addr)
		}
	}
	if started == 0 {
		log.Fatal("could not start any listener - is port 53 already in use, or is this not running as administrator?")
	}
	for _, u := range ups {
		logf("upstream: %s", u)
	}
	logf("ready - point your network adapter's DNS server at this address")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	logf("shutting down")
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
		// 64 KiB: the largest possible UDP payload. Large EDNS queries do
		// show up over loopback.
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
	// Responses that do not fit the buffer the client announced must be
	// truncated. The client then retries over TCP and ends up here again.
	resp = truncate(resp, ednsUDPSize(q))
	if err := pc.SetWriteDeadline(time.Now().Add(2 * time.Second)); err == nil {
		if _, err := pc.WriteTo(resp, to); err != nil {
			vlogf("udp write to %s: %v", to, err)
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
		// The Windows resolver keeps TCP connections open and sends several
		// queries over them, hence the loop.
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

// resolve forwards the query to an upstream. On failure it answers SERVFAIL
// rather than staying silent, which would make Windows wait for its timeout.
func (s *server) resolve(q []byte, proto string) []byte {
	start := time.Now()
	resp, up, err := s.pool.Exchange(q)
	if err != nil {
		logf("%s %s: %v", proto, describe(q), err)
		return errorReply(q, 2) // SERVFAIL
	}
	vlogf("%s %s -> %s rcode=%d %d bytes in %v",
		proto, describe(q), up, rcode(resp), len(resp), time.Since(start).Round(time.Millisecond))
	return resp
}

// spawn caps the number of queries in flight so a query storm cannot open an
// unbounded number of upstream connections.
func (s *server) spawn(fn func()) {
	select {
	case s.sem <- struct{}{}:
	default:
		vlogf("query dropped: concurrency limit reached")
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

// withPort appends the default port if none was given. Handles IPv6 literals
// such as ::1 and [::1]:53.
func withPort(addr, port string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	if ip := net.ParseIP(addr); ip != nil && ip.To4() == nil {
		return fmt.Sprintf("[%s]:%s", addr, port)
	}
	return addr + ":" + port
}
