package main

import (
	"encoding/binary"
	"errors"
	"strings"
)

// Minimal DNS wire format helpers. We deliberately parse only as much as we
// need: the EDNS buffer size (for correct UDP truncation), the QNAME (for
// logging) and the header (for SERVFAIL replies). Everything else is passed
// through untouched.

const headerLen = 12

var errFormat = errors.New("malformed dns message")

// skipName skips a (possibly compressed) domain name starting at off and
// returns the offset of the first byte after it.
func skipName(b []byte, off int) (int, error) {
	for off < len(b) {
		l := int(b[off])
		switch {
		case l == 0:
			return off + 1, nil
		case l&0xC0 == 0xC0: // pointer: two bytes, and the name ends there
			if off+1 >= len(b) {
				return 0, errFormat
			}
			return off + 2, nil
		case l&0xC0 != 0:
			return 0, errFormat
		default:
			off += 1 + l
		}
	}
	return 0, errFormat
}

// questionEnd returns the offset just past the question section.
func questionEnd(b []byte) (int, error) {
	if len(b) < headerLen {
		return 0, errFormat
	}
	off := headerLen
	for i := 0; i < int(binary.BigEndian.Uint16(b[4:6])); i++ {
		var err error
		if off, err = skipName(b, off); err != nil {
			return 0, err
		}
		off += 4 // QTYPE + QCLASS
		if off > len(b) {
			return 0, errFormat
		}
	}
	return off, nil
}

// ednsUDPSize returns the UDP buffer size the client announced via its OPT RR.
// Without an OPT RR the classic 512 byte limit applies (RFC 1035).
func ednsUDPSize(q []byte) int {
	off, err := questionEnd(q)
	if err != nil {
		return 512
	}
	an := int(binary.BigEndian.Uint16(q[6:8]))
	ns := int(binary.BigEndian.Uint16(q[8:10]))
	ar := int(binary.BigEndian.Uint16(q[10:12]))

	for i := 0; i < an+ns+ar; i++ {
		if off, err = skipName(q, off); err != nil {
			return 512
		}
		if off+10 > len(q) {
			return 512
		}
		rrType := binary.BigEndian.Uint16(q[off : off+2])
		if rrType == 41 && i >= an+ns { // OPT, only valid in the additional section
			size := int(binary.BigEndian.Uint16(q[off+2 : off+4])) // the CLASS field carries the buffer size
			if size < 512 {
				size = 512
			}
			if size > 65535 {
				size = 65535
			}
			return size
		}
		off += 10 + int(binary.BigEndian.Uint16(q[off+8:off+10]))
		if off > len(q) {
			return 512
		}
	}
	return 512
}

// truncate cuts an oversized response back to header plus question and sets the
// TC bit, so the client retries over TCP - which lands here again.
func truncate(resp []byte, max int) []byte {
	if len(resp) <= max {
		return resp
	}
	end, err := questionEnd(resp)
	if err != nil || end > max {
		end = headerLen
	}
	out := make([]byte, end)
	copy(out, resp[:end])
	out[2] |= 0x02 // TC
	if end == headerLen {
		binary.BigEndian.PutUint16(out[4:6], 0)
	}
	binary.BigEndian.PutUint16(out[6:8], 0)
	binary.BigEndian.PutUint16(out[8:10], 0)
	binary.BigEndian.PutUint16(out[10:12], 0)
	return out
}

// errorReply builds a response with the given RCODE out of the query. Without
// one, the Windows resolver sits through its full retry timeout.
func errorReply(q []byte, rcode byte) []byte {
	if len(q) < headerLen {
		return nil
	}
	end, err := questionEnd(q)
	if err != nil {
		end = headerLen
	}
	out := make([]byte, end)
	copy(out, q[:end])
	out[2] = 0x80 | (q[2] & 0x7A)  // QR=1, keep opcode and RD
	out[3] = 0x80 | (rcode & 0x0F) // RA=1
	if end == headerLen {
		binary.BigEndian.PutUint16(out[4:6], 0)
	}
	binary.BigEndian.PutUint16(out[6:8], 0)
	binary.BigEndian.PutUint16(out[8:10], 0)
	binary.BigEndian.PutUint16(out[10:12], 0)
	return out
}

func msgID(b []byte) uint16 {
	if len(b) < 2 {
		return 0
	}
	return binary.BigEndian.Uint16(b[:2])
}

func rcode(b []byte) byte {
	if len(b) < headerLen {
		return 0
	}
	return b[3] & 0x0F
}

// describe renders "example.com/A" for log output.
func describe(q []byte) string {
	if len(q) < headerLen || binary.BigEndian.Uint16(q[4:6]) == 0 {
		return "?"
	}
	var sb strings.Builder
	off := headerLen
	for off < len(q) {
		l := int(q[off])
		if l == 0 {
			off++
			break
		}
		if l&0xC0 != 0 || off+1+l > len(q) {
			return "?"
		}
		sb.Write(q[off+1 : off+1+l])
		sb.WriteByte('.')
		off += 1 + l
	}
	name := sb.String()
	if name == "" {
		name = "."
	}
	if off+2 > len(q) {
		return name
	}
	return name + "/" + qtypeName(binary.BigEndian.Uint16(q[off:off+2]))
}

func qtypeName(t uint16) string {
	switch t {
	case 1:
		return "A"
	case 2:
		return "NS"
	case 5:
		return "CNAME"
	case 6:
		return "SOA"
	case 12:
		return "PTR"
	case 15:
		return "MX"
	case 16:
		return "TXT"
	case 28:
		return "AAAA"
	case 33:
		return "SRV"
	case 65:
		return "HTTPS"
	case 255:
		return "ANY"
	}
	return "TYPE" + itoa(int(t))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
