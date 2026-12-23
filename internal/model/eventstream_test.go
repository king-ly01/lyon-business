package model

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// ---- test encoders ----

// hdrRaw encodes one header with its value bytes already in wire form.
func hdrRaw(name string, typ byte, value []byte) []byte {
	out := []byte{byte(len(name))}
	out = append(out, name...)
	out = append(out, typ)
	return append(out, value...)
}

func hdrStr(name, value string) []byte {
	n := len(value)
	return append(hdrRaw(name, 7, []byte{byte(n >> 8), byte(n)}), value...)
}

func encodeEventFrame(headers, payload []byte) []byte {
	total := eventPreludeLen + len(headers) + len(payload) + eventCRCLen
	buf := make([]byte, total)
	binary.BigEndian.PutUint32(buf[0:4], uint32(total))
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(headers)))
	binary.BigEndian.PutUint32(buf[8:12], crc32.ChecksumIEEE(buf[:8]))
	copy(buf[eventPreludeLen:], headers)
	copy(buf[eventPreludeLen+len(headers):], payload)
	binary.BigEndian.PutUint32(buf[total-eventCRCLen:], crc32.ChecksumIEEE(buf[:total-eventCRCLen]))
	return buf
}

func encodePrelude(total, headersLen uint32) []byte {
	buf := make([]byte, eventPreludeLen)
	binary.BigEndian.PutUint32(buf[0:4], total)
	binary.BigEndian.PutUint32(buf[4:8], headersLen)
	binary.BigEndian.PutUint32(buf[8:12], crc32.ChecksumIEEE(buf[:8]))
	return buf
}

// chunkedReader hands out at most n bytes per Read.
type chunkedReader struct {
	data []byte
	n    int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	if len(p) > r.n {
		p = p[:r.n]
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// sampleFrames is a short Converse Stream transcript: a message start, a
// text delta, and a throttling exception.
func sampleFrames() ([][]byte, []eventFrame) {
	start := encodeEventFrame(bytes.Join([][]byte{
		hdrStr(eventMessageType, "event"), hdrStr(eventEventType, "messageStart"), hdrStr(eventContentType, "application/json"),
	}, nil), []byte(`{"role":"assistant"}`))
	delta := encodeEventFrame(bytes.Join([][]byte{
		hdrStr(eventMessageType, "event"), hdrStr(eventEventType, "contentBlockDelta"), hdrStr(eventContentType, "application/json"),
	}, nil), []byte(`{"contentBlockIndex":0,"delta":{"text":"Hi"}}`))
	throttle := encodeEventFrame(bytes.Join([][]byte{
		hdrStr(eventMessageType, "exception"), hdrStr(eventExceptionType, "ThrottlingException"), hdrStr(eventContentType, "application/json"),
	}, nil), []byte(`{"message":"Too many requests"}`))
	want := []eventFrame{
		{Headers: []eventHeader{
			{eventMessageType, 7, "event"}, {eventEventType, 7, "messageStart"}, {eventContentType, 7, "application/json"},
		}, Payload: []byte(`{"role":"assistant"}`)},
		{Headers: []eventHeader{
			{eventMessageType, 7, "event"}, {eventEventType, 7, "contentBlockDelta"}, {eventContentType, 7, "application/json"},
		}, Payload: []byte(`{"contentBlockIndex":0,"delta":{"text":"Hi"}}`)},
		{Headers: []eventHeader{
			{eventMessageType, 7, "exception"}, {eventExceptionType, 7, "ThrottlingException"}, {eventContentType, 7, "application/json"},
		}, Payload: []byte(`{"message":"Too many requests"}`)},
	}
	return [][]byte{start, delta, throttle}, want
}

func readAllFrames(t *testing.T, r io.Reader) ([]eventFrame, error) {
	t.Helper()
	var out []eventFrame
	for {
		f, err := readEventFrame(r)
		if err != nil {
			return out, err
		}
		out = append(out, f)
	}
}

func sameFrames(got, want []eventFrame) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if len(got[i].Headers) != len(want[i].Headers) || !bytes.Equal(got[i].Payload, want[i].Payload) {
			return false
		}
		for j := range got[i].Headers {
			if got[i].Headers[j] != want[i].Headers[j] {
				return false
			}
		}
	}
	return true
}

// The checksums are IEEE CRC-32, the polynomial of the standard check
// value; the wrong table would still be self-consistent and only ever
// disagree with the runtime.
func TestEventStreamCRC32IsIEEE(t *testing.T) {
	if got := crc32.ChecksumIEEE([]byte("123456789")); got != 0xcbf43926 {
		t.Errorf("CRC32(123456789) = %08x, want cbf43926", got)
	}
}

func TestReadEventFramesWholeAndChunked(t *testing.T) {
	frames, want := sampleFrames()
	stream := bytes.Join(frames, nil)
	got, err := readAllFrames(t, bytes.NewReader(stream))
	if err != io.EOF || !sameFrames(got, want) {
		t.Fatalf("whole: %v %v", err, got)
	}
	// Every chunking down to one byte at a time reassembles the same
	// frames, and the stream ends with a clean EOF between frames.
	for _, n := range []int{1, 2, 3, 5, 7, 13, 64, 1 << 20} {
		got, err = readAllFrames(t, &chunkedReader{data: stream, n: n})
		if err != io.EOF || !sameFrames(got, want) {
			t.Fatalf("chunk %d: %v %v", n, err, got)
		}
	}
	// Every split point of a two-frame stream, read as two reads.
	for cut := 0; cut <= len(frames[0])+len(frames[1]); cut++ {
		all := append(append([]byte{}, frames[0]...), frames[1]...)
		r := io.MultiReader(bytes.NewReader(all[:cut]), &chunkedReader{data: all[cut:], n: 1})
		if got, err := readAllFrames(t, r); err != io.EOF || len(got) != 2 {
			t.Fatalf("split %d: %v %d frames", cut, err, len(got))
		}
	}
	// A minimal frame: 16 bytes, no headers beyond the message type is
	// impossible, so the smallest legal frame carries one header.
	minimal := encodeEventFrame(hdrStr(eventMessageType, "event"), nil)
	if len(minimal) != 16+len(hdrStr(eventMessageType, "event")) {
		t.Fatalf("minimal frame %d bytes", len(minimal))
	}
	if f, err := readEventFrame(bytes.NewReader(minimal)); err != nil || len(f.Payload) != 0 {
		t.Fatalf("minimal: %v %v", f, err)
	}
}

func TestReadEventFrameTruncationAtEveryByte(t *testing.T) {
	frames, _ := sampleFrames()
	stream := bytes.Join(frames, nil)
	// The byte offsets at which a frame ends: a cut there is a clean end.
	boundaries := map[int]int{}
	pos := 0
	for i, fr := range frames {
		pos += len(fr)
		boundaries[pos] = i + 1
	}
	for cut := 1; cut < len(stream); cut++ {
		got, err := readAllFrames(t, bytes.NewReader(stream[:cut]))
		complete := 0
		for b, n := range boundaries {
			if cut >= b && n > complete {
				complete = n
			}
		}
		if n, clean := boundaries[cut]; clean {
			if len(got) != n || err != io.EOF {
				t.Fatalf("cut %d (boundary): %d frames, %v", cut, len(got), err)
			}
			continue
		}
		// Inside a frame: every whole frame before the cut decodes, and
		// the cut itself is reported as a truncated frame, never as a
		// clean end.
		if len(got) != complete || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut %d: %d frames, %v", cut, len(got), err)
		}
	}
	// An empty stream is a clean end, a single byte is not.
	if _, err := readEventFrame(bytes.NewReader(nil)); err != io.EOF {
		t.Errorf("empty stream: %v", err)
	}
	if _, err := readEventFrame(bytes.NewReader(stream[:1])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("one byte: %v", err)
	}
	if _, err := readEventFrame(bytes.NewReader(stream[:eventPreludeLen])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("prelude only: %v", err)
	}
	// A truncated frame never yields partial headers.
	if f, err := readEventFrame(bytes.NewReader(stream[:len(frames[0])-1])); err == nil || f.Headers != nil || f.Payload != nil {
		t.Errorf("partial frame leaked: %v %v", f, err)
	}
}

// Flipping any single bit of a frame must be caught: in the prelude by
// the length rules or the prelude checksum, everywhere else by the
// message checksum. A frame is never accepted with a changed byte.
func TestReadEventFrameRejectsEveryCorruption(t *testing.T) {
	frames, _ := sampleFrames()
	for _, frame := range frames {
		for i := 0; i < len(frame); i++ {
			for _, mask := range []byte{0x01, 0x80, 0xff} {
				bad := append([]byte{}, frame...)
				bad[i] ^= mask
				f, err := readEventFrame(bytes.NewReader(bad))
				if err == nil {
					t.Fatalf("byte %d ^ %02x accepted: %+v", i, mask, f)
				}
				var malformed *eventMalformedError
				if !errors.As(err, &malformed) {
					t.Fatalf("byte %d ^ %02x: %v", i, mask, err)
				}
				if strings.Contains(err.Error(), "Throttling") || strings.Contains(err.Error(), "Hi") {
					t.Errorf("error quotes the frame: %v", err)
				}
			}
		}
	}
	// The two checksums are checked independently: a frame whose prelude
	// is intact but whose payload changed fails on the message checksum,
	// and one whose payload is intact but whose prelude CRC was zeroed
	// fails on the prelude checksum.
	frame := frames[1]
	payloadChanged := append([]byte{}, frame...)
	payloadChanged[len(payloadChanged)-5] ^= 0x01
	_, err := readEventFrame(bytes.NewReader(payloadChanged))
	if err == nil || err.Error() != errEventMalformed.Error()+": message checksum mismatch" {
		t.Errorf("payload change: %v", err)
	}
	preludeCRCZeroed := append([]byte{}, frame...)
	preludeCRCZeroed[8], preludeCRCZeroed[9], preludeCRCZeroed[10], preludeCRCZeroed[11] = 0, 0, 0, 0
	_, err = readEventFrame(bytes.NewReader(preludeCRCZeroed))
	if err == nil || !strings.HasSuffix(err.Error(), "prelude checksum mismatch") {
		t.Errorf("prelude change: %v", err)
	}
	// A frame whose lengths were edited with a matching prelude checksum
	// but a stale message checksum fails on the message checksum.
	edited := append([]byte{}, frame...)
	binary.BigEndian.PutUint32(edited[4:8], uint32(len(edited))-eventMinFrameLen+1)
	binary.BigEndian.PutUint32(edited[8:12], crc32.ChecksumIEEE(edited[:8]))
	if _, err := readEventFrame(bytes.NewReader(edited)); err == nil {
		t.Error("edited lengths with a stale message checksum were accepted")
	}
}

func TestReadEventFrameLengthRules(t *testing.T) {
	for _, tc := range []struct {
		name           string
		total, headers uint32
		want           string
	}{
		{"underflow", eventMinFrameLen - 1, 0, "frame length out of range"},
		{"zero", 0, 0, "frame length out of range"},
		{"oversize", eventMaxFrameLen + 1, 0, "frame length out of range"},
		{"way oversize", ^uint32(0), 0, "frame length out of range"},
		{"headers over frame", eventMinFrameLen, 1, "headers length out of range"},
		{"headers over cap", eventMaxFrameLen, eventMaxHeadersLen + 1, "headers length out of range"},
		{"headers huge", eventMinFrameLen + 100, ^uint32(0), "headers length out of range"},
	} {
		prelude := encodePrelude(tc.total, tc.headers)
		// The length rules fire before any further byte is read, so a
		// reader that would block past the prelude is never consulted.
		r := io.MultiReader(bytes.NewReader(prelude), &chunkedReader{data: nil, n: 1})
		_, err := readEventFrame(r)
		var malformed *eventMalformedError
		if !errors.As(err, &malformed) || malformed.what != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// A frame of exactly the maximum size is accepted when its checksums
	// are right: the payload is large, the headers small.
	big := encodeEventFrame(hdrStr(eventMessageType, "event"), make([]byte, eventMaxFrameLen-eventMinFrameLen-len(hdrStr(eventMessageType, "event"))))
	if len(big) != eventMaxFrameLen {
		t.Fatalf("big frame %d", len(big))
	}
	f, err := readEventFrame(&chunkedReader{data: big, n: 1 << 20})
	if err != nil || len(f.Payload) != eventMaxFrameLen-eventMinFrameLen-len(hdrStr(eventMessageType, "event")) {
		t.Fatalf("max frame: %v %d", err, len(f.Payload))
	}
	// Exactly 128 KiB of headers is within the cap. A string header is
	// at most 65535 bytes long, so the padding is split over two headers.
	var hdrs [][]byte
	hdrs = append(hdrs, hdrStr(eventMessageType, "event"))
	remaining := eventMaxHeadersLen - len(hdrs[0])
	for i := 0; remaining > 0; i++ {
		name := "pad" + strconv.Itoa(i)
		overhead := 1 + len(name) + 1 + 2
		n := min(remaining-overhead, 65535)
		hdrs = append(hdrs, hdrStr(name, strings.Repeat("x", n)))
		remaining -= overhead + n
	}
	maxHeaders := encodeEventFrame(bytes.Join(hdrs, nil), nil)
	if f, err := readEventFrame(bytes.NewReader(maxHeaders)); err != nil || len(f.Headers) != 3 {
		t.Errorf("max headers: %v %d", err, len(f.Headers))
	}
	// One byte over the cap is refused, and so is a string header whose
	// length prefix would overflow a u16.
	over := encodeEventFrame(bytes.Join(append(hdrs, hdrStr("over", "x")), nil), nil)
	if _, err := readEventFrame(bytes.NewReader(over)); err == nil {
		t.Error("headers over the cap were accepted")
	}
}

func TestParseEventHeadersAllTypes(t *testing.T) {
	uuid := make([]byte, 16)
	for i := range uuid {
		uuid[i] = byte(i + 1)
	}
	raw := []byte{0xde, 0xad, 0xbe, 0xef}
	ts := []byte{0, 0, 1, 0x7f, 0x5e, 0x2d, 0x80, 0}
	headers := bytes.Join([][]byte{
		hdrRaw("true", 0, nil),
		hdrRaw("false", 1, nil),
		hdrRaw("byte", 2, []byte{0xfe}),
		hdrRaw("i16", 3, []byte{0xff, 0xfe}),
		hdrRaw("i32", 4, []byte{0xff, 0xff, 0xff, 0xfd}),
		hdrRaw("i64", 5, []byte{0x01, 0, 0, 0, 0, 0, 0, 0}),
		hdrRaw("raw", 6, []byte{0, 4, 0xde, 0xad, 0xbe, 0xef}),
		hdrStr("text", "héllo → 日本"),
		hdrRaw("ts", 8, ts),
		hdrRaw("uuid", 9, uuid),
		hdrStr(eventMessageType, "event"),
	}, nil)
	frame := encodeEventFrame(headers, []byte("payload"))
	f, err := readEventFrame(bytes.NewReader(frame))
	if err != nil {
		t.Fatal(err)
	}
	if string(f.Payload) != "payload" || len(f.Headers) != 11 {
		t.Fatalf("payload %q headers %d", f.Payload, len(f.Headers))
	}
	want := []eventHeader{
		{"true", 0, true}, {"false", 1, false}, {"byte", 2, int8(-2)}, {"i16", 3, int16(-2)},
		{"i32", 4, int32(-3)}, {"i64", 5, int64(1 << 56)}, {"raw", 6, raw}, {"text", 7, "héllo → 日本"},
		{"ts", 8, int64(binary.BigEndian.Uint64(ts))}, {"uuid", 9, [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}},
		{eventMessageType, 7, "event"},
	}
	for i, h := range f.Headers {
		if !reflect.DeepEqual(h, want[i]) {
			t.Errorf("header %d = %+v, want %+v", i, h, want[i])
		}
	}
	if s, ok := f.string("text"); !ok || s != "héllo → 日本" {
		t.Errorf("string lookup %q %v", s, ok)
	}
	if _, ok := f.string("raw"); ok {
		t.Error("a byte-array header is not a string header")
	}
	if _, ok := f.string("missing"); ok {
		t.Error("a missing header is not a string header")
	}
	// A byte array is a copy, not a view of the frame buffer.
	f.Headers[6].Value.([]byte)[0] = 0
	if f.Payload[0] != 'p' || f.Headers[6].Value.([]byte)[0] != 0 {
		t.Error("header bytes alias the frame")
	}
}

func TestParseEventHeadersRefusals(t *testing.T) {
	// Every malformed header sequence fails with fixed text.
	for _, tc := range []struct {
		name string
		hdr  []byte
	}{
		{"empty name", []byte{0, 7, 0, 0}},
		{"name without type", []byte{1, 'a'}},
		{"unknown type", hdrRaw("x", 10, nil)},
		{"truncated byte", hdrRaw("x", 2, nil)},
		{"truncated i16", hdrRaw("x", 3, []byte{1})},
		{"truncated i32", hdrRaw("x", 4, []byte{1, 2, 3})},
		{"truncated i64", hdrRaw("x", 5, []byte{1, 2, 3, 4, 5, 6, 7})},
		{"truncated ts", hdrRaw("x", 8, nil)},
		{"truncated len", hdrRaw("x", 7, []byte{0})},
		{"truncated value", hdrRaw("x", 7, []byte{0, 5, 'a'})},
		{"truncated bytes value", hdrRaw("x", 6, []byte{0, 2, 'a'})},
		{"truncated uuid", hdrRaw("x", 9, make([]byte, 15))},
		{"control in name", append([]byte{2, 'a', '\n'}, hdrRaw("t", 0, nil)...)},
		{"non-ascii name", append([]byte{2, 0xc3, 0xa9}, hdrRaw("t", 0, nil)...)},
		{"invalid utf8 string", hdrRaw("x", 7, []byte{0, 2, 0xff, 0xfe})},
	} {
		frame := encodeEventFrame(append(append([]byte{}, tc.hdr...), hdrStr(eventMessageType, "event")...), nil)
		_, err := readEventFrame(bytes.NewReader(frame))
		var malformed *eventMalformedError
		if !errors.As(err, &malformed) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// A name of 255 bytes is legal and one of 0 is not.
	long := strings.Repeat("n", 255)
	if _, err := parseEventHeaders(append(hdrRaw(long, 0, nil), hdrStr(eventMessageType, "event")...)); err != nil {
		t.Errorf("long name: %v", err)
	}
	if _, err := parseEventHeaders(append([]byte{0, 'a', 0}, hdrStr(eventMessageType, "event")...)); err == nil {
		t.Error("zero-length name accepted")
	}
}

func TestEventFrameValidate(t *testing.T) {
	ok := func(headers ...[]byte) eventFrame {
		f, err := readEventFrame(bytes.NewReader(encodeEventFrame(bytes.Join(headers, nil), nil)))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	bad := func(name string, headers ...[]byte) {
		t.Helper()
		_, err := readEventFrame(bytes.NewReader(encodeEventFrame(bytes.Join(headers, nil), nil)))
		var malformed *eventMalformedError
		if !errors.As(err, &malformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok(hdrStr(eventMessageType, "event"), hdrStr(eventEventType, "messageStop"))
	ok(hdrStr(eventMessageType, "exception"), hdrStr(eventExceptionType, "ThrottlingException"))
	// Duplicate application headers are allowed by the framing; only
	// pseudo headers must be unique.
	ok(hdrStr(eventMessageType, "event"), hdrStr("x-custom", "a"), hdrStr("x-custom", "b"))
	bad("no message type", hdrStr(eventEventType, "messageStop"))
	bad("empty headers")
	bad("duplicate message type", hdrStr(eventMessageType, "event"), hdrStr(eventMessageType, "event"))
	bad("duplicate event type", hdrStr(eventMessageType, "event"), hdrStr(eventEventType, "a"), hdrStr(eventEventType, "b"))
	bad("unknown message type", hdrStr(eventMessageType, "ping"))
	bad("blank message type", hdrStr(eventMessageType, ""))
	bad("message type not a string", hdrRaw(eventMessageType, 0, nil))
	bad("exception without type", hdrStr(eventMessageType, "exception"))
	bad("exception with empty type", hdrStr(eventMessageType, "exception"), hdrStr(eventExceptionType, ""))
	bad("exception type not a string", hdrStr(eventMessageType, "exception"), hdrRaw(eventExceptionType, 6, []byte{0, 1, 'x'}))
}

func TestAWSExceptionType(t *testing.T) {
	for in, want := range map[string]string{
		"ThrottlingException":                              "ThrottlingException",
		"com.amazon.coral.throttling#ThrottlingException":  "ThrottlingException",
		"aws.bedrock.runtime#ModelStreamErrorException":    "ModelStreamErrorException",
		"ValidationException: the model id is malformed":   "ValidationException",
		"ValidationException: detail with spaces and more": "ValidationException",
		"":           "",
		"#":          "",
		"has spaces": "",
		"way/toolong/" + strings.Repeat("a", 100): "",
	} {
		if got := awsExceptionType(in); got != want {
			t.Errorf("awsExceptionType(%q) = %q, want %q", in, got, want)
		}
	}
	for code, retryable := range map[string]bool{
		"ThrottlingException":                 true,
		"ServiceUnavailableException":         true,
		"ModelStreamErrorException":           true,
		"ModelNotReadyException":              true,
		"InternalServerException":             true,
		"OnDemandThroughputExceededException": true,
		"ValidationException":                 false,
		"AccessDeniedException":               false,
		"ResourceNotFoundException":           false,
		"ServiceQuotaExceededException":       false,
		"":                                    false,
	} {
		if got := awsRetryableException(awsExceptionType(code)); got != retryable {
			t.Errorf("%s retryable = %v", code, got)
		}
	}
	if !awsRetryableException(awsExceptionType("com.amazon.coral.throttling#ThrottlingException")) {
		t.Error("a namespaced throttling type must be retryable")
	}
}
