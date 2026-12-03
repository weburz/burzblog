package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// slowServer answers /api/session only after stall, and streams the archives
// in ten chunks 30 ms apart: 300 ms in all, longer than the client's API timeout.
func slowServer(t *testing.T, stall time.Duration) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session" {
			time.Sleep(stall)
			w.Write([]byte(`{"authenticated":true,"username":"ada"}`))
			return
		}
		for range 10 {
			w.Write([]byte("chunk"))
			http.NewResponseController(w).Flush()
			time.Sleep(30 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "tok", "test")
	c.APITimeout = 100 * time.Millisecond
	return c
}

func TestDownloadsOutlastAPITimeout(t *testing.T) {
	c := slowServer(t, 0)
	for name, get := range map[string]func(context.Context) (io.ReadCloser, error){"backup": c.Backup, "export": c.Export} {
		t.Run(name, func(t *testing.T) {
			body, err := get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			b, err := io.ReadAll(body)
			if err != nil || len(b) != 50 {
				t.Errorf("read %d bytes, err %v; want 50 bytes", len(b), err)
			}
		})
	}
}

func TestDownloadCancelledByContext(t *testing.T) {
	c := slowServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	body, err := c.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); err == nil {
		t.Error("read finished although the caller's context expired")
	}
}

func TestAPICallsStillTimeOut(t *testing.T) {
	c := slowServer(t, 400*time.Millisecond)
	if _, err := c.Whoami(context.Background()); err == nil {
		t.Error("an API call that never answers must time out")
	}
}
