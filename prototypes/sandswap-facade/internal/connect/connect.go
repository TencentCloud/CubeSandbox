// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package connect implements the small slice of the Connect RPC protocol that
// envd clients speak on the sandbox data plane: length-prefixed JSON
// envelopes for streaming calls and plain JSON bodies for unary calls.
//
// This is a prototype. It exists to prove that the unchanged E2B / CubeSandbox
// SDK can drive a Sandswap-backed sandbox through an envd-compatible facade;
// it is not a general Connect implementation.
package connect

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Envelope flags defined by the Connect protocol.
const (
	FlagCompressed byte = 0x01
	FlagEndStream  byte = 0x02
)

// MaxEnvelopeSize bounds a single streamed message so a misrouted request that
// returns an HTML page cannot be mistaken for a giant envelope (the SDKs apply
// the same bound).
const MaxEnvelopeSize = 64 << 20

// Content types the SDKs send and expect.
const (
	ContentTypeStream = "application/connect+json"
	ContentTypeJSON   = "application/json"
	ContentTypeOctets = "application/octet-stream"
)

// Envelope is one framed message on a Connect stream.
type Envelope struct {
	Flags byte
	Data  []byte
}

// EndOfStream reports whether the envelope closes the stream.
func (e Envelope) EndOfStream() bool { return e.Flags&FlagEndStream != 0 }

// Encode frames one message.
func Encode(flags byte, data []byte) []byte {
	out := make([]byte, 5+len(data))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:5], uint32(len(data)))
	copy(out[5:], data)
	return out
}

// EncodeJSON frames one message as JSON.
func EncodeJSON(flags byte, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return Encode(flags, data), nil
}

// Decoder reads envelopes from an arbitrary byte stream.
type Decoder struct {
	r   io.Reader
	buf []byte
	eof bool
}

func NewDecoder(r io.Reader) *Decoder { return &Decoder{r: r} }

// Next returns the next envelope, io.EOF at a clean end of input, or an error
// for a malformed frame (unknown flag bits, oversized length, truncated tail).
//
// It honours the io.Reader contract: a Read may return data together with
// io.EOF, and that data is still parsed before the end of input is reported.
func (d *Decoder) Next() (Envelope, error) {
	for {
		if len(d.buf) >= 5 {
			if d.buf[0]&(FlagCompressed|FlagEndStream) != d.buf[0] {
				return Envelope{}, fmt.Errorf("response is not a Connect envelope (flags 0x%02x)", d.buf[0])
			}
			size := binary.BigEndian.Uint32(d.buf[1:5])
			if size > MaxEnvelopeSize {
				return Envelope{}, fmt.Errorf("Connect message too large: %d bytes", size)
			}
			if len(d.buf) >= 5+int(size) {
				env := Envelope{Flags: d.buf[0], Data: append([]byte(nil), d.buf[5:5+int(size)]...)}
				d.buf = d.buf[5+int(size):]
				return env, nil
			}
		}
		if d.eof {
			if len(d.buf) == 0 {
				return Envelope{}, io.EOF
			}
			return Envelope{}, io.ErrUnexpectedEOF
		}
		chunk := make([]byte, 32*1024)
		n, err := d.r.Read(chunk)
		d.buf = append(d.buf, chunk[:n]...)
		if err != nil {
			if err == io.EOF {
				d.eof = true
				continue
			}
			return Envelope{}, err
		}
	}
}

// Error is a Connect error rendered as a unary JSON body (code/message).
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Canonical Connect error codes used by envd clients.
const (
	CodeUnauthenticated   = "unauthenticated"
	CodePermissionDenied  = "permission_denied"
	CodeNotFound          = "not_found"
	CodeInvalidArgument   = "invalid_argument"
	CodeUnavailable       = "unavailable"
	CodeUnimplemented     = "unimplemented"
	CodeInternal          = "internal"
	CodeDeadlineExceeded  = "deadline_exceeded"
	CodeResourceExhausted = "resource_exhausted"
)

// WriteError renders a Connect unary error: an HTTP status plus a JSON body
// the SDKs read as {"code": ..., "message": ...}.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}

// StatusForCode maps a Connect code to the HTTP status the protocol prescribes.
func StatusForCode(code string) int {
	switch code {
	case CodeUnauthenticated:
		return http.StatusUnauthorized
	case CodePermissionDenied:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeInvalidArgument:
		return http.StatusBadRequest
	case CodeUnavailable:
		return http.StatusServiceUnavailable
	case CodeUnimplemented:
		return http.StatusNotImplemented
	case CodeDeadlineExceeded:
		return http.StatusGatewayTimeout
	case CodeResourceExhausted:
		return http.StatusTooManyRequests
	default:
		return http.StatusInternalServerError
	}
}

// StreamError is the JSON shape of an end-of-stream error frame.
type StreamError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// EndStreamError frames a terminating error message.
func EndStreamError(code, message string) ([]byte, error) {
	var se StreamError
	se.Error.Code = code
	se.Error.Message = message
	return EncodeJSON(FlagEndStream, &se)
}

// SanitizeMessage strips control characters from server-provided text so an
// error cannot smuggle terminal escapes into a client log.
func SanitizeMessage(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}
