package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// slowDownload writes ten chunks 40 ms apart: 400 ms in all, past the
// 150 ms write timeout the test server has.
func slowDownload(wrap func(http.ResponseWriter) io.Writer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := wrap(w)
		for range 10 {
			if _, err := out.Write([]byte("chunk")); err != nil {
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
}

func download(t *testing.T, h http.Handler) (int, error) {
	t.Helper()
	ts := httptest.NewUnstartedServer(h)
	ts.Config.WriteTimeout = 150 * time.Millisecond
	ts.Start()
	defer ts.Close()
	resp, err := http.Get(ts.URL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return len(b), err
}

func TestStreamingOutlastsWriteTimeout(t *testing.T) {
	const want = 10 * len("chunk")
	n, err := download(t, slowDownload(func(w http.ResponseWriter) io.Writer { return w }))
	if err == nil && n == want {
		t.Fatalf("a plain writer finished %d bytes; the test server's write timeout should have cut it off", n)
	}
	n, err = download(t, slowDownload(func(w http.ResponseWriter) io.Writer { return streaming(w, time.Second) }))
	if err != nil || n != want {
		t.Errorf("rolling deadline: got %d bytes, err %v; want %d bytes", n, err, want)
	}
}
