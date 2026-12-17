package muselink

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	wireChunkBytes    = 65489
	wireMaxMessage    = 1 << 20
	wireMaxFragments  = 256
	wireMaxPendingIDs = 16

	wireTypeVarint = 0
	wireTypeBytes  = 2
)

// Protobuf wire encoding helpers (varint + length-delimited).

func appendVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func appendTag(dst []byte, field uint64, typ uint64) []byte {
	return appendVarint(dst, (field<<3)|typ)
}

func appendUint64Field(dst []byte, field uint64, v uint64) []byte {
	dst = appendTag(dst, field, wireTypeVarint)
	return appendVarint(dst, v)
}

func appendBoolField(dst []byte, field uint64, v bool) []byte {
	if v {
		return appendUint64Field(dst, field, 1)
	}
	return appendUint64Field(dst, field, 0)
}

func appendBytesField(dst []byte, field uint64, b []byte) []byte {
	dst = appendTag(dst, field, wireTypeBytes)
	dst = appendVarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func appendStringField(dst []byte, field uint64, s string) []byte {
	dst = appendTag(dst, field, wireTypeBytes)
	dst = appendVarint(dst, uint64(len(s)))
	return append(dst, s...)
}

type protoField struct {
	isBytes bool
	b       []byte
	u       uint64
}

func parseProtoFields(data []byte) (map[uint64]protoField, error) {
	out := map[uint64]protoField{}
	pos := 0
	for pos < len(data) {
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return nil, errors.New("muselink: malformed protobuf tag")
		}
		pos += n
		field := tag >> 3
		typ := tag & 7
		switch typ {
		case wireTypeVarint:
			v, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return nil, errors.New("muselink: malformed protobuf varint")
			}
			pos += m
			if field <= 5 {
				out[field] = protoField{u: v}
			}
		case wireTypeBytes:
			l, m := binary.Uvarint(data[pos:])
			if m <= 0 || l > uint64(len(data)-pos-m) {
				return nil, errors.New("muselink: malformed protobuf bytes length")
			}
			pos += m
			b := data[pos : pos+int(l)]
			pos += int(l)
			if field <= 5 {
				out[field] = protoField{isBytes: true, b: b}
			}
		case 1: // 64-bit
			if len(data)-pos < 8 {
				return nil, errors.New("muselink: truncated protobuf 64-bit field")
			}
			pos += 8
		case 5: // 32-bit
			if len(data)-pos < 4 {
				return nil, errors.New("muselink: truncated protobuf 32-bit field")
			}
			pos += 4
		default:
			return nil, fmt.Errorf("muselink: unsupported protobuf wire type %d", typ)
		}
	}
	return out, nil
}

func fieldBytes(m map[uint64]protoField, field uint64) ([]byte, error) {
	f, ok := m[field]
	if !ok {
		return nil, nil
	}
	if !f.isBytes {
		return nil, fmt.Errorf("muselink: field %d is not bytes", field)
	}
	return f.b, nil
}

func fieldUint64(m map[uint64]protoField, field uint64, fallback uint64) (uint64, error) {
	f, ok := m[field]
	if !ok {
		return fallback, nil
	}
	if f.isBytes {
		return 0, fmt.Errorf("muselink: field %d is not varint", field)
	}
	return f.u, nil
}

// Muse Link envelope constructors.

func wrapEnvelope(stream uint64, kind uint64, payload []byte) []byte {
	var frame []byte
	frame = appendUint64Field(frame, 1, stream)
	frame = appendBytesField(frame, kind, payload)
	return appendBytesField(nil, 2, frame)
}

// RequestEnvelope builds a POST request envelope on stream.
// When body != nil, it sets body (field 4) and end_stream=true (field 5).
func RequestEnvelope(stream uint64, path string, headers [][2]string, body []byte) []byte {
	var req []byte
	req = appendStringField(req, 1, "POST")
	req = appendStringField(req, 2, path)
	for _, h := range headers {
		var kv []byte
		kv = appendStringField(kv, 1, h[0])
		kv = appendStringField(kv, 2, h[1])
		req = appendBytesField(req, 3, kv)
	}
	if body != nil {
		req = appendBytesField(req, 4, body)
		req = appendBoolField(req, 5, true)
	}
	return wrapEnvelope(stream, 2, req)
}

// BodyEnvelope builds a streaming body chunk envelope on stream.
func BodyEnvelope(stream uint64, data []byte, ended bool) []byte {
	var body []byte
	body = appendBytesField(body, 1, data)
	if ended {
		body = appendBoolField(body, 2, true)
	}
	return wrapEnvelope(stream, 4, body)
}

// CancelEnvelope builds a stream reset/cancel envelope (code=1).
func CancelEnvelope(stream uint64) []byte {
	return wrapEnvelope(stream, 5, appendUint64Field(nil, 1, 1))
}

// Fragments splits payload into Noise-transportable Link fragments.
func Fragments(payload []byte) [][]byte {
	var idBuf [4]byte
	_, _ = rand.Read(idBuf[:])
	id := uint64(binary.LittleEndian.Uint32(idBuf[:]))

	count := (len(payload) + wireChunkBytes - 1) / wireChunkBytes
	if count == 0 {
		count = 1
	}
	out := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		start := i * wireChunkBytes
		end := start + wireChunkBytes
		if end > len(payload) {
			end = len(payload)
		}
		var f []byte
		f = appendUint64Field(f, 1, id)
		if i > 0 {
			f = appendUint64Field(f, 2, uint64(i))
		}
		f = appendUint64Field(f, 3, uint64(count))
		f = appendBytesField(f, 4, payload[start:end])
		out = append(out, f)
	}
	return out
}

// ResponseFrame represents one decoded Muse Link server frame.
type ResponseFrame struct {
	Stream    uint64
	HasStatus bool
	Status    int
	Body      []byte
	Ended     bool
	Reset     bool
}

type pendingAssembly struct {
	parts    [][]byte
	received int
}

// ResponseAssembler reassembles fragmented Noise transport payloads and decodes
// Muse Link response frames.
type ResponseAssembler struct {
	pending  map[uint64]*pendingAssembly
	buffered int
}

func NewResponseAssembler() *ResponseAssembler {
	return &ResponseAssembler{pending: map[uint64]*pendingAssembly{}}
}

func (a *ResponseAssembler) Push(plaintext []byte) (*ResponseFrame, error) {
	frag, err := parseProtoFields(plaintext)
	if err != nil {
		return nil, err
	}
	id, err := fieldUint64(frag, 1, 0)
	if err != nil {
		return nil, err
	}
	idxU, err := fieldUint64(frag, 2, 0)
	if err != nil {
		return nil, err
	}
	cntU, err := fieldUint64(frag, 3, 1)
	if err != nil {
		return nil, err
	}
	part, err := fieldBytes(frag, 4)
	if err != nil {
		return nil, err
	}
	if cntU < 1 || cntU > wireMaxFragments || idxU >= cntU || len(part) > wireChunkBytes {
		return nil, errors.New("muselink: invalid link fragment")
	}
	idx := int(idxU)
	cnt := int(cntU)

	payload := part
	if cnt > 1 || a.pending[id] != nil {
		asm := a.pending[id]
		if asm == nil {
			if len(a.pending) >= wireMaxPendingIDs {
				return nil, errors.New("muselink: too many partial link frames")
			}
			asm = &pendingAssembly{parts: make([][]byte, cnt)}
			a.pending[id] = asm
		}
		if len(asm.parts) != cnt || asm.parts[idx] != nil {
			return nil, errors.New("muselink: inconsistent link fragments")
		}
		a.buffered += len(part)
		if a.buffered > wireMaxMessage {
			return nil, errors.New("muselink: link message too large")
		}
		cp := make([]byte, len(part))
		copy(cp, part)
		asm.parts[idx] = cp
		asm.received++
		if asm.received < cnt {
			return nil, nil
		}
		total := 0
		for _, p := range asm.parts {
			total += len(p)
		}
		joined := make([]byte, 0, total)
		for _, p := range asm.parts {
			joined = append(joined, p...)
		}
		delete(a.pending, id)
		a.buffered -= len(joined)
		payload = joined
	}

	outer, err := parseProtoFields(payload)
	if err != nil {
		return nil, err
	}
	frameBytes, err := fieldBytes(outer, 1)
	if err != nil {
		return nil, err
	}
	frame, err := parseProtoFields(frameBytes)
	if err != nil {
		return nil, err
	}
	stream, err := fieldUint64(frame, 1, 0)
	if err != nil {
		return nil, err
	}
	if _, hasReset := frame[5]; hasReset {
		return &ResponseFrame{Stream: stream, Reset: true}, nil
	}
	if _, hasResp := frame[3]; hasResp {
		respBytes, err := fieldBytes(frame, 3)
		if err != nil {
			return nil, err
		}
		resp, err := parseProtoFields(respBytes)
		if err != nil {
			return nil, err
		}
		status, err := fieldUint64(resp, 1, 0)
		if err != nil {
			return nil, err
		}
		body, err := fieldBytes(resp, 3)
		if err != nil {
			return nil, err
		}
		ended, err := fieldUint64(resp, 4, 0)
		if err != nil {
			return nil, err
		}
		return &ResponseFrame{
			Stream:    stream,
			HasStatus: true,
			Status:    int(status),
			Body:      body,
			Ended:     ended != 0,
		}, nil
	}
	if _, hasChunk := frame[4]; hasChunk {
		chunkBytes, err := fieldBytes(frame, 4)
		if err != nil {
			return nil, err
		}
		chunk, err := parseProtoFields(chunkBytes)
		if err != nil {
			return nil, err
		}
		body, err := fieldBytes(chunk, 1)
		if err != nil {
			return nil, err
		}
		ended, err := fieldUint64(chunk, 2, 0)
		if err != nil {
			return nil, err
		}
		return &ResponseFrame{
			Stream: stream,
			Body:   body,
			Ended:  ended != 0,
		}, nil
	}
	return nil, errors.New("muselink: unexpected link service frame")
}

// ControlMessage encodes a JSON object with a 4-byte little-endian length prefix.
func ControlMessage(obj any) ([]byte, error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(b))
	binary.LittleEndian.PutUint32(out[:4], uint32(len(b)))
	copy(out[4:], b)
	return out, nil
}

// ControlParser extracts length-prefixed JSON control messages from stream bytes.
type ControlParser struct {
	rem []byte
}

func (c *ControlParser) Push(data []byte) ([]map[string]any, error) {
	buf := make([]byte, len(c.rem)+len(data))
	copy(buf, c.rem)
	copy(buf[len(c.rem):], data)
	var msgs []map[string]any
	for len(buf) >= 4 {
		n := binary.LittleEndian.Uint32(buf[:4])
		if n > wireMaxMessage {
			return nil, errors.New("muselink: control message too large")
		}
		if len(buf) < int(n)+4 {
			break
		}
		raw := buf[4 : 4+int(n)]
		buf = buf[4+int(n):]
		if n == 0 {
			continue
		}
		if !utf8.Valid(raw) {
			return nil, errors.New("muselink: invalid utf-8 control message")
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil || msg == nil {
			return nil, errors.New("muselink: invalid json control message")
		}
		msgs = append(msgs, msg)
	}
	c.rem = buf
	return msgs, nil
}
