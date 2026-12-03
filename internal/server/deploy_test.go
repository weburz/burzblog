package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fastDeploy shortens the delays so a retry takes milliseconds.
func fastDeploy(t *testing.T, retries ...time.Duration) {
	t.Helper()
	oldDelay, oldRetries := deployDelay, deployRetryDelays
	deployDelay, deployRetryDelays = time.Millisecond, retries
	t.Cleanup(func() { deployDelay, deployRetryDelays = oldDelay, oldRetries })
}

func quietDeployer(url string) *deployer {
	return newDeployer(url, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestDeployRetriesAFailedHook(t *testing.T) {
	fastDeploy(t, time.Millisecond, time.Millisecond, time.Millisecond)
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer hook.Close()
	d := quietDeployer(hook.URL)
	defer d.close(context.Background())

	d.now()
	waitFor(t, "the third attempt to succeed", func() bool {
		st := d.status()
		return st.LastStatus == "ok" && !st.Running && !st.Retrying
	})
	if hits.Load() != 3 {
		t.Errorf("hook hits = %d, want 3 (two failures, then success)", hits.Load())
	}
}

func TestDeployRetriesAreBounded(t *testing.T) {
	fastDeploy(t, time.Millisecond, time.Millisecond)
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hook.Close()
	d := quietDeployer(hook.URL)
	defer d.close(context.Background())

	d.now()
	waitFor(t, "the retries to run out", func() bool { return hits.Load() == 3 && !d.status().Retrying && !d.status().Running })
	time.Sleep(50 * time.Millisecond)
	st := d.status()
	if hits.Load() != 3 || st.LastStatus != "failed" || st.Retrying || st.Pending {
		t.Errorf("hits = %d, status = %+v; want 3 hits (1 + 2 retries) and a settled failure", hits.Load(), st)
	}
}

func TestDeployRetryShowsAsRetryingAndNeverLeaksTheURL(t *testing.T) {
	fastDeploy(t, time.Hour)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hook.Close()
	d := quietDeployer(hook.URL + "/secret-hook-key")
	defer d.close(context.Background())

	d.now()
	waitFor(t, "a retry to be waiting", func() bool { return d.status().Retrying })
	st := d.status()
	if st.Pending || st.Running || st.LastStatus != "failed" || strings.Contains(st.LastError, "secret-hook-key") {
		t.Errorf("status = %+v", st)
	}
}

func TestDeployNewRequestSupersedesARetry(t *testing.T) {
	fastDeploy(t, time.Hour)
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 1 {
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hook.Close()
	d := quietDeployer(hook.URL)
	defer d.close(context.Background())

	d.now()
	waitFor(t, "a retry to be waiting", func() bool { return d.status().Retrying })
	d.now()
	waitFor(t, "the new request to succeed", func() bool {
		st := d.status()
		return st.LastStatus == "ok" && !st.Retrying && !st.Running
	})
	if hits.Load() != 2 {
		t.Errorf("hook hits = %d, want 2 (the retry was replaced by the new request)", hits.Load())
	}
}

func TestDeployCloseStopsRetries(t *testing.T) {
	fastDeploy(t, 20*time.Millisecond)
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hook.Close()
	d := quietDeployer(hook.URL)

	d.now()
	waitFor(t, "a retry to be waiting", func() bool { return d.status().Retrying })
	d.close(context.Background())
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 1 || d.status().Retrying {
		t.Errorf("hits = %d, retrying = %v; want the retry cancelled by close", hits.Load(), d.status().Retrying)
	}
}

func TestDeployStatusShowsRunningWhileTheHookIsSlow(t *testing.T) {
	fastDeploy(t)
	release := make(chan struct{})
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer hook.Close()
	d := quietDeployer(hook.URL)
	defer d.close(context.Background())

	d.now()
	waitFor(t, "the attempt to be in flight", func() bool { return d.status().Running })
	if st := d.status(); st.Pending {
		t.Errorf("pending = true while running: %+v", st)
	}
	close(release)
	waitFor(t, "the attempt to finish", func() bool { return !d.status().Running })
}

// Add must happen before the goroutine starts; otherwise close can return
// while a fire is about to begin. The race detector may flag the misuse, but
// the timing is not deterministic, so this is a smoke test.
func TestDeployCloseRacesNothing(t *testing.T) {
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer hook.Close()
	fastDeploy(t)
	deployDelay = 0
	for range 500 {
		d := quietDeployer(hook.URL)
		d.schedule()
		d.close(context.Background())
	}
}
