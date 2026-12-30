package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Resource bounds for the local proxy: inbound bodies, non-streaming upstream
// responses/timeouts and the in-memory inspector capture ring.
const (
	// proxyMaxRequestBody bounds an inbound agent request body.
	proxyMaxRequestBody = 64 << 20
	// proxyMaxResponseBytes bounds a non-streaming upstream response read.
	proxyMaxResponseBytes = 64 << 20
	// proxyMaxSSELineBytes bounds one relayed SSE line.
	proxyMaxSSELineBytes = 4 << 20
	// proxyMaxUpstreamErrorBytes bounds an upstream error body read.
	proxyMaxUpstreamErrorBytes = 1 << 20
	// proxyNonStreamUpstreamTimeout caps a non-streaming upstream call.
	proxyNonStreamUpstreamTimeout = 5 * time.Minute
	// captureMaxBodyBytes bounds one captured request/response body.
	captureMaxBodyBytes = 128 << 10
	// captureMaxEventsBytes bounds a captured SSE event stream.
	captureMaxEventsBytes = 256 << 10
	// captureMaxStreamEvents bounds the number of retained unified stream events.
	captureMaxStreamEvents = 4096
	// captureMaxTotalBytes bounds total in-memory capture storage.
	captureMaxTotalBytes = 64 << 20
)

// cappedBuffer buffers up to limit bytes and discards the rest while still
// reporting a full write, so streaming relays keep working with a bounded
// capture copy.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		c.limit = captureMaxBodyBytes
	}
	rem := c.limit - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:rem])
			c.truncated += len(p) - rem
		}
	} else {
		c.truncated += len(p)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	s := c.buf.String()
	if c.truncated > 0 {
		s += fmt.Sprintf("\n…[truncated %d bytes]", c.truncated)
	}
	return s
}

var errLineTooLong = errors.New("line exceeds limit")

// readBoundedLine reads one '\n'-terminated line (including the newline) from
// br with a hard byte cap. An overlong line returns errLineTooLong (partial
// data discarded) instead of allocating without bound.
func readBoundedLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > max {
			return nil, errLineTooLong
		}
		line = append(line, frag...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

// truncateCapture bounds a captured string, appending a truncation marker.
func truncateCapture(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit] + fmt.Sprintf("…[truncated %d bytes]", len(s)-limit)
}

func captureEntryBytes(e captureEntry) int {
	n := len(e.ReqBody) + len(e.ReqUnified) + len(e.RespBody) + len(e.RespEvents)
	for k, v := range e.ReqHeaders {
		n += len(k) + len(v)
	}
	for k, v := range e.RespHeaders {
		n += len(k) + len(v)
	}
	return n
}

// isLoopbackRequestHost reports whether a Host header / URL host is loopback.
func isLoopbackRequestHost(hostport string) bool {
	host := hostOnly(hostport)
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// allowLocalModelRequest blocks browser-originated requests that do not come
// from the proxy's own origin (CSRF / DNS-rebinding defense). Browser requests
// must be loopback same-origin; CLI and agent requests send no
// Origin/Referer/Sec-Fetch-Site headers and are unaffected. Tightening to
// same-origin keeps other local dev pages (e.g. localhost:8720) from borrowing
// the proxy's provider/server-gateway credentials via the browser.
func allowLocalModelRequest(r *http.Request) bool {
	browser := false
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		browser = true
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return false
		}
		if !isLoopbackRequestHost(u.Host) || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		browser = true
		u, err := url.Parse(ref)
		if err != nil || !isLoopbackRequestHost(u.Host) || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		browser = true
		switch sfs {
		case "same-origin", "none":
		default:
			return false
		}
	}
	if browser && !isLoopbackRequestHost(r.Host) {
		return false
	}
	return true
}
