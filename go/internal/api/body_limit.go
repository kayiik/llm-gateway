package api

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultMaxRequestBodyBytes bounds a request body when
// LLMGW_MAX_REQUEST_BODY_BYTES is unset. Handlers hold a body in memory to
// decode or re-encode it, so without a bound one request can exhaust the
// process, and a multipart upload can fill the disk it spills to. 64 MiB
// leaves room for long contexts, inline images and transcription audio.
const defaultMaxRequestBodyBytes = 64 << 20

// lowestMaxRequestBodyBytes is the smallest limit the variable can set. A
// lower one would refuse ordinary prompts and console saves, which reads as a
// mistake rather than a policy.
const lowestMaxRequestBodyBytes = 1 << 20

const requestBodyTooLarge = "request body too large"

// requestBodyReadTimeout bounds how long a client may take to deliver a
// request body once its headers are in. The size cap alone never trips on
// a body that trickles or stalls, so without a deadline such a client
// holds its handler goroutine and connection indefinitely. Five minutes
// delivers even a full-size 64 MiB body over a link slower than 2 Mbit/s,
// while still ending a stalled upload in bounded time. It is a per-request
// read deadline, not http.Server.ReadTimeout: it is cleared the moment the
// body has arrived, so a streamed answer that outlives it is not cut, and
// it never applies to a request with no body.
const requestBodyReadTimeout = 5 * time.Minute

// maxRequestBodyBytes is the largest request body the gateway reads.
func maxRequestBodyBytes() int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("LLMGW_MAX_REQUEST_BODY_BYTES")), 10, 64)
	switch {
	case err != nil || value <= 0:
		return defaultMaxRequestBodyBytes
	case value < lowestMaxRequestBodyBytes:
		return lowestMaxRequestBodyBytes
	}
	return value
}

// limitRequestBodies bounds every request body by maxRequestBodyBytes and
// by requestBodyReadTimeout. A declared length over the limit is refused
// before the handler runs; a body without one is cut off by
// http.MaxBytesReader where it crosses the limit, and the handler answers
// that through writeBodyError. Handlers with a tighter limit of their own
// keep it.
func limitRequestBodies(next http.Handler) http.Handler {
	return limitRequestBodiesWithin(next, requestBodyReadTimeout)
}

func limitRequestBodiesWithin(next http.Handler, readTimeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			limit := maxRequestBodyBytes()
			if r.ContentLength > limit {
				writeError(w, http.StatusRequestEntityTooLarge, requestBodyTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			// A websocket upgrade hijacks the connection and relays on
			// the raw socket, whose reads a leftover body deadline would
			// end mid-session; the relay has its own lifetime bound.
			// Every other body gets a deadline for its arrival. Where
			// the transport cannot set one (a test recorder, an HTTP/2
			// stream without deadline support) the request proceeds
			// unbounded in time, as before, rather than failing.
			if !headerToken(r.Header, "Upgrade", "websocket") {
				controller := http.NewResponseController(w)
				if err := controller.SetReadDeadline(time.Now().Add(readTimeout)); err == nil {
					clear := sync.OnceFunc(func() {
						_ = controller.SetReadDeadline(time.Time{})
					})
					// The deadline governs the body's arrival only:
					// deadlineBody clears it once the body is fully
					// read, before any streamed answer begins, and
					// the defer clears it for a handler that decoded
					// part of the body or none of it, so the next
					// request on a kept-alive connection starts clean.
					defer clear()
					r.Body = &deadlineBody{ReadCloser: r.Body, clear: clear}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// deadlineBody clears the request's read deadline when the body is
// exhausted or closed: from then on the handler is answering, not reading,
// and a stream must not be cut by a deadline set for the upload.
type deadlineBody struct {
	io.ReadCloser
	clear func()
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.clear()
	}
	return n, err
}

func (b *deadlineBody) Close() error {
	b.clear()
	return b.ReadCloser.Close()
}

// writeBodyError answers a request whose body could not be read or decoded:
// 413 when the body crossed its size limit, otherwise status and message. It
// returns the status it wrote, for the caller's usage record.
func writeBodyError(w http.ResponseWriter, err error, status int, message string) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		status, message = http.StatusRequestEntityTooLarge, requestBodyTooLarge
	}
	writeError(w, status, message)
	return status
}
