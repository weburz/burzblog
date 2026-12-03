package server

import (
	"net/http"
	"time"
)

// streamWindow is how long a download may go without the client taking a
// byte before the connection is dropped. It replaces the server's fixed
// write timeout for archives, which a large blog on a slow link outlasts.
const streamWindow = 2 * time.Minute

// rollingWriter pushes the write deadline out by window before every write,
// so a download that keeps moving never hits the server's WriteTimeout and a
// stalled client is still dropped.
type rollingWriter struct {
	http.ResponseWriter
	rc     *http.ResponseController
	window time.Duration
}

// streaming returns w with a rolling write deadline of window.
func streaming(w http.ResponseWriter, window time.Duration) *rollingWriter {
	return &rollingWriter{ResponseWriter: w, rc: http.NewResponseController(w), window: window}
}

func (r *rollingWriter) Write(b []byte) (int, error) {
	// Not every writer has a deadline to move (tests, some wrappers); the
	// server's own timeout then simply stays in force.
	_ = r.rc.SetWriteDeadline(time.Now().Add(r.window))
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *rollingWriter) Unwrap() http.ResponseWriter { return r.ResponseWriter }
