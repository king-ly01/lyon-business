package model

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"unicode/utf8"
)

// The AWS event stream carries binary frames:
//
//	total length (u32) | headers length (u32) | prelude CRC (u32) | headers | payload | message CRC (u32)
//
// Both lengths and the prelude CRC form the 12-byte prelude; the total
// counts every byte of the frame including the trailing CRC, so a frame is
// at least 16 bytes. Both checksums are IEEE CRC-32: the prelude's over
// its first 8 bytes, the message's over the frame minus its trailing CRC.
// Nothing inside a frame is trusted before both checksums verify.
const (
	eventPreludeLen    = 12
	eventCRCLen        = 4
	eventMinFrameLen   = eventPreludeLen + eventCRCLen
	eventMaxFrameLen   = 16 << 20
	eventMaxHeadersLen = 128 << 10
)

// errEventMalformed is the failure of a frame that violates the framing
// rules; its cause is fixed text and never quotes the frame.
var errEventMalformed = errors.New("upstream event stream frame is malformed")

// eventMalformedError names what was wrong with a frame in fixed words.
type eventMalformedError struct{ what string }

func (e *eventMalformedError) Error() string { return errEventMalformed.Error() + ": " + e.what }
func (e *eventMalformedError) Unwrap() error { return errEventMalformed }

func eventBad(what string) error { return &eventMalformedError{what: what} }

// eventHeader is one typed header of a frame. The pseudo headers of the
// runtime start with a colon: :message-type, :event-type, :exception-type
// and :content-type.
type eventHeader struct {
	Name  string
	Type  byte
	Value any // bool, int8, int16, int32, int64, []byte, string, int64 (timestamp, ms since epoch) or [16]byte (uuid)
}

// eventFrame is one verified frame: its typed headers and raw payload.
type eventFrame struct {
	Headers []eventHeader
	Payload []byte
}

// string returns the value of the first string-typed header named name.
func (f eventFrame) string(name string) (string, bool) {
	for _, h := range f.Headers {
		if h.Name == name {
			s, ok := h.Value.(string)
			return s, ok
		}
	}
	return "", false
}

// Pseudo header names of the Bedrock runtime stream.
const (
	eventMessageType   = ":message-type"
	eventEventType     = ":event-type"
	eventExceptionType = ":exception-type"
	eventContentType   = ":content-type"
)

// validate applies the framing rules that involve the whole header set:
// every pseudo header appears at most once, :message-type is present as
// the string "event" or "exception", and an exception names its type.
func (f eventFrame) validate() error {
	seen := make(map[string]bool, 4)
	for _, h := range f.Headers {
		if h.Name == "" || h.Name[0] != ':' {
			continue
		}
		if seen[h.Name] {
			return eventBad("duplicate pseudo header")
		}
		seen[h.Name] = true
	}
	kind, ok := f.string(eventMessageType)
	if !ok {
		return eventBad("frame without a message type")
	}
	switch kind {
	case "event":
	case "exception":
		if code, _ := f.string(eventExceptionType); code == "" {
			return eventBad("exception frame without an exception type")
		}
	default:
		return eventBad("unknown message type")
	}
	return nil
}

// readEventFrame reads and verifies the next frame of r. A reader that
// hands out one byte at a time is reassembled; a stream that ends between
// frames reports io.EOF and one that ends inside a frame io.ErrUnexpectedEOF.
func readEventFrame(r io.Reader) (eventFrame, error) {
	var prelude [eventPreludeLen]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return eventFrame{}, err
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	preludeCRC := binary.BigEndian.Uint32(prelude[8:12])
	if total < eventMinFrameLen || total > eventMaxFrameLen {
		return eventFrame{}, eventBad("frame length out of range")
	}
	if int64(headersLen) > int64(total)-eventMinFrameLen || headersLen > eventMaxHeadersLen {
		return eventFrame{}, eventBad("headers length out of range")
	}
	if crc32.ChecksumIEEE(prelude[:8]) != preludeCRC {
		return eventFrame{}, eventBad("prelude checksum mismatch")
	}
	buf := make([]byte, total)
	copy(buf, prelude[:])
	if _, err := io.ReadFull(r, buf[eventPreludeLen:]); err != nil {
		// A prelude was read, so a bare EOF here is still a frame cut
		// short: EOF is reserved for a clean end between frames.
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return eventFrame{}, err
	}
	messageCRC := binary.BigEndian.Uint32(buf[total-eventCRCLen:])
	if crc32.ChecksumIEEE(buf[:total-eventCRCLen]) != messageCRC {
		return eventFrame{}, eventBad("message checksum mismatch")
	}
	headers, err := parseEventHeaders(buf[eventPreludeLen : eventPreludeLen+headersLen])
	if err != nil {
		return eventFrame{}, err
	}
	f := eventFrame{Headers: headers, Payload: buf[eventPreludeLen+headersLen : total-eventCRCLen]}
	if err := f.validate(); err != nil {
		return eventFrame{}, err
	}
	return f, nil
}

// parseEventHeaders decodes the typed header sequence. Every known type is
// read by its fixed or length-prefixed width; a name that is not printable
// ASCII, a string value that is not valid UTF-8, or an unknown type fails
// the frame.
func parseEventHeaders(b []byte) ([]eventHeader, error) {
	var out []eventHeader
	for len(b) > 0 {
		nameLen := int(b[0])
		if nameLen == 0 || len(b) < 2+nameLen {
			return nil, eventBad("truncated header name")
		}
		name := string(b[1 : 1+nameLen])
		if !validHeaderName(name) {
			return nil, eventBad("invalid header name")
		}
		typ := b[1+nameLen]
		b = b[2+nameLen:]
		var value any
		switch typ {
		case 0:
			value = true
		case 1:
			value = false
		case 2:
			if len(b) < 1 {
				return nil, eventBad("truncated byte header")
			}
			value = int8(b[0])
			b = b[1:]
		case 3:
			if len(b) < 2 {
				return nil, eventBad("truncated int16 header")
			}
			value = int16(binary.BigEndian.Uint16(b))
			b = b[2:]
		case 4:
			if len(b) < 4 {
				return nil, eventBad("truncated int32 header")
			}
			value = int32(binary.BigEndian.Uint32(b))
			b = b[4:]
		case 5, 8:
			if len(b) < 8 {
				return nil, eventBad("truncated int64 header")
			}
			value = int64(binary.BigEndian.Uint64(b))
			b = b[8:]
		case 6, 7:
			if len(b) < 2 {
				return nil, eventBad("truncated length-prefixed header")
			}
			n := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			if len(b) < n {
				return nil, eventBad("truncated length-prefixed header")
			}
			raw := b[:n]
			b = b[n:]
			if typ == 6 {
				value = append([]byte(nil), raw...)
				break
			}
			if !utf8.Valid(raw) {
				return nil, eventBad("string header is not UTF-8")
			}
			value = string(raw)
		case 9:
			if len(b) < 16 {
				return nil, eventBad("truncated uuid header")
			}
			var id [16]byte
			copy(id[:], b)
			value = id
			b = b[16:]
		default:
			return nil, eventBad("unknown header type")
		}
		out = append(out, eventHeader{Name: name, Type: typ, Value: value})
	}
	return out, nil
}

// validHeaderName keeps header names to printable ASCII: a control byte or
// a non-ASCII byte never came from the runtime.
func validHeaderName(name string) bool {
	for i := 0; i < len(name); i++ {
		if c := name[i]; c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// ---- exception mapping ----

// awsExceptionType reduces an exception-type name to its code: the Bedrock
// runtime names failures by a short type, sometimes behind a coral
// namespace (com.amazon.coral.throttling#ThrottlingException) or followed
// by a colon and detail; the part after the last # and before the first
// colon is kept, within the provider code allowlist.
func awsExceptionType(raw string) string {
	if i := strings.LastIndexByte(raw, '#'); i >= 0 {
		raw = raw[i+1:]
	}
	if i := strings.IndexByte(raw, ':'); i >= 0 {
		raw = raw[:i]
	}
	return providerCode(raw)
}

// awsRetryableException reports whether an AWS exception type names a
// capacity problem the same request may survive: throttling, an unavailable
// or not-ready model, an interrupted stream, or a server fault. A malformed
// request, a missing model or a refused credential is final.
func awsRetryableException(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "throttlingexception", "serviceunavailableexception", "modelstreamerrorexception",
		"modelnotreadyexception", "internalserverexception", "ondemandthroughputexceededexception":
		return true
	}
	return false
}
