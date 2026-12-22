package provider

import (
	"crypto/tls"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

// The clock starts after authentication, before request construction. HTTP
// callbacks can run concurrently with response processing, even after Do returns.
type codexLatency struct {
	start, httpStart time.Time
	firstDelta       time.Time
	fields           map[string]any

	mu                         sync.Mutex
	getConn, gotConn           time.Time
	tlsStart, tlsDone          time.Time
	wroteHeaders, wroteRequest time.Time
	firstByte                  time.Time
	reused                     bool
}

func newCodexLatency() *codexLatency {
	return &codexLatency{start: time.Now(), fields: make(map[string]any)}
}

func (l *codexLatency) duration(key string, start, end time.Time) {
	if !start.IsZero() && !end.IsZero() && !end.Before(start) {
		l.fields[key] = float64(end.Sub(start).Microseconds()) / 1000
	}
}

func (l *codexLatency) built(bytes int) {
	l.duration("serialize_ms", l.start, time.Now())
	l.fields["request_bytes"] = bytes
}

func (l *codexLatency) trace(req *http.Request) *http.Request {
	mark := func(dst *time.Time) {
		l.mu.Lock()
		defer l.mu.Unlock()
		*dst = time.Now()
	}
	hooks := &httptrace.ClientTrace{
		GetConn:           func(string) { mark(&l.getConn) },
		TLSHandshakeStart: func() { mark(&l.tlsStart) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				mark(&l.tlsDone)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.gotConn = time.Now()
			l.reused = info.Reused
			l.wroteHeaders, l.wroteRequest, l.firstByte = time.Time{}, time.Time{}, time.Time{}
		},
		WroteHeaders: func() { mark(&l.wroteHeaders) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				mark(&l.wroteRequest)
			}
		},
		GotFirstResponseByte: func() { mark(&l.firstByte) },
	}
	l.httpStart = time.Now()
	l.duration("http_start_ms", l.start, l.httpStart)
	return req.WithContext(httptrace.WithClientTrace(req.Context(), hooks))
}

func (l *codexLatency) observe(kind string, received time.Time) {
	switch kind {
	case "response.created":
		l.duration("created_ms", l.start, received)
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta",
		"response.reasoning.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if l.firstDelta.IsZero() {
			l.firstDelta = received
			l.duration("first_delta_ms", l.start, received)
			l.fields["first_delta_type"] = kind
		}
	case "response.completed":
		l.duration("completed_ms", l.start, received)
		l.duration("stream_ms", l.firstDelta, received)
	}
}

func (l *codexLatency) toolReady() {
	if _, ok := l.fields["first_tool_call_ms"]; !ok {
		l.duration("first_tool_call_ms", l.start, time.Now())
	}
}

func (l *codexLatency) finish(protocol string) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fields["protocol"] = protocol
	if !l.gotConn.IsZero() {
		l.fields["connection_reused"] = l.reused
	}
	l.duration("connection_ms", l.getConn, l.gotConn)
	if !l.reused {
		l.duration("tls_ms", l.tlsStart, l.tlsDone)
	}
	l.duration("upload_ms", l.wroteHeaders, l.wroteRequest)
	l.duration("request_written_ms", l.start, l.wroteRequest)
	l.duration("ttfb_ms", l.httpStart, l.firstByte)
	l.duration("after_write_ms", l.wroteRequest, l.firstByte)
	return l.fields
}
