package slowlink

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// limiter paces all uploads of one mirror run to a shared byte rate.
type limiter struct {
	mu   sync.Mutex
	rate int // bytes per second, 0 means unlimited
	next time.Time
}

func (l *limiter) wait(n int) {
	if l.rate <= 0 {
		return
	}
	l.mu.Lock()
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	delay := l.next.Sub(now)
	l.next = l.next.Add(time.Duration(n) * time.Second / time.Duration(l.rate))
	l.mu.Unlock()
	time.Sleep(delay)
}

// startProxy runs a loopback HTTP CONNECT proxy that rate limits what the
// client uploads and optionally marks the connection as low priority.
func startProxy(rate int, lowPriority bool) (url string, stop func(), err error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	lim := &limiter{rate: rate}
	dialer := &net.Dialer{Timeout: time.Minute}
	if lowPriority {
		dialer.Control = markLowPriority
	}

	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := dialer.DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			return
		}
		client, buf, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			client.Close()
			upstream.Close()
			return
		}
		go func() {
			defer upstream.Close()
			defer client.Close()
			_ = throttledCopy(upstream, buf.Reader, lim)
		}()
		go func() {
			defer upstream.Close()
			defer client.Close()
			_, _ = io.Copy(client, upstream)
		}()
	})}
	go func() { _ = srv.Serve(ln) }()

	return "http://" + ln.Addr().String(), func() { _ = srv.Close() }, nil
}

func throttledCopy(dst io.Writer, src *bufio.Reader, lim *limiter) error {
	chunk := make([]byte, 1024)
	for {
		n, err := src.Read(chunk)
		if n > 0 {
			lim.wait(n)
			if _, werr := dst.Write(chunk[:n]); werr != nil {
				return werr
			}
		}
		if err != nil {
			return err
		}
	}
}
