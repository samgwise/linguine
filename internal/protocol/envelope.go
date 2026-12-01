package protocol

import (
	"errors"
	"fmt"
)

// MaxReqIDLen is the largest reqID an Envelope can carry. The wire format
// prefixes the reqID (and the dispatch-only header strings) with a single
// length byte, so they cannot exceed 255 bytes; generators must stay within
// this bound.
const MaxReqIDLen = 255

// Envelope wraps a payload with a request id so the central router can
// correlate multiplexed streaming replies from workers. This encoding sits
// inside the NNG message body; the NNG routing header (the worker's pipe id)
// is carried separately by mangos in msg.Header and is not part of this
// envelope.
//
// A worker reply is an Envelope whose payload is an encoded Frame; a router
// dispatch is an Envelope whose payload is the raw request body. Dispatches
// also carry the ingress path and the client request's content type so the
// worker can proxy to the matching upstream endpoint and parse the targeted
// model; replies leave both empty.
type Envelope struct {
	ReqID       string
	Path        string // dispatch only: ingress path
	ContentType string // dispatch only: the client request's content type
	Payload     []byte
}

// Encode converts an Envelope into its wire format:
//
//	[1-byte ReqIDLen][ReqID][1-byte PathLen][Path][1-byte CtypeLen][Ctype][Payload]
//
// Lengths longer than 255 bytes would be silently truncated by the length
// bytes; callers must keep the fields within the limit.
func (e *Envelope) Encode() []byte {
	reqID := []byte(e.ReqID)
	path := []byte(e.Path)
	ctype := []byte(e.ContentType)
	buf := make([]byte, 0, 1+len(reqID)+1+len(path)+1+len(ctype)+len(e.Payload))
	buf = append(buf, byte(len(reqID)))
	buf = append(buf, reqID...)
	buf = append(buf, byte(len(path)))
	buf = append(buf, path...)
	buf = append(buf, byte(len(ctype)))
	buf = append(buf, ctype...)
	buf = append(buf, e.Payload...)
	return buf
}

// ErrEnvTooShort is returned when input has no length byte.
var ErrEnvTooShort = errors.New("protocol: envelope too short")

// ErrReqIDTruncated is returned when the declared reqID length exceeds the
// remaining input.
var ErrReqIDTruncated = errors.New("protocol: truncated reqID")

// ErrHeaderTruncated is returned when the declared path or content-type
// length exceeds the remaining input.
var ErrHeaderTruncated = errors.New("protocol: truncated dispatch header")

// DecodeEnvelope unpacks wire data into an Envelope. The payload is copied so
// the caller may free or reuse the input buffer (mangos frees msg.Body after
// the receive loop returns).
func DecodeEnvelope(data []byte) (*Envelope, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("%w: have %d bytes", ErrEnvTooShort, len(data))
	}
	reqIDLen := int(data[0])
	if len(data) < 1+reqIDLen {
		return nil, fmt.Errorf("%w: expected %d, got %d", ErrReqIDTruncated, reqIDLen, len(data)-1)
	}
	reqID := string(data[1 : 1+reqIDLen])
	rest := data[1+reqIDLen:]
	if len(rest) < 1 {
		return nil, fmt.Errorf("%w: missing path length", ErrHeaderTruncated)
	}
	pathLen := int(rest[0])
	if len(rest) < 1+pathLen+1 {
		return nil, fmt.Errorf("%w: expected path %d bytes, got %d", ErrHeaderTruncated, pathLen, len(rest)-1)
	}
	path := string(rest[1 : 1+pathLen])
	rest = rest[1+pathLen:]
	ctypeLen := int(rest[0])
	if len(rest) < 1+ctypeLen {
		return nil, fmt.Errorf("%w: expected content type %d bytes, got %d", ErrHeaderTruncated, ctypeLen, len(rest)-1)
	}
	ctype := string(rest[1 : 1+ctypeLen])
	payload := make([]byte, len(rest)-1-ctypeLen)
	copy(payload, rest[1+ctypeLen:])
	return &Envelope{ReqID: reqID, Path: path, ContentType: ctype, Payload: payload}, nil
}
