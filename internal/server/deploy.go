package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// deployDelay batches a burst of saves into one rebuild.
var deployDelay = 5 * time.Second

// deployRetryDelays are the waits before each retry of a failed hook call:
// three more attempts over about eight minutes, then it gives up until the next
// change.
var deployRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// deployer POSTs the reader site's deploy hook (for example a Vercel deploy
// hook) after published content changes. The URL is a secret and is never
// returned by the API.
type deployer struct {
	url    string
	log    *slog.Logger
	client *http.Client

	mu         sync.Mutex
	timer      *time.Timer
	retryTimer *time.Timer
	gen        uint64 // bumped by every new rebuild request; stale retries see it and stop
	closed     bool
	pending    bool
	running    int // attempts in flight
	retrying   bool
	lastAt     *time.Time
	lastStatus string
	lastError  string
	wg         sync.WaitGroup
}

func newDeployer(url string, log *slog.Logger) *deployer {
	return &deployer{url: url, log: log, client: &http.Client{
		Timeout: 15 * time.Second,
		// A redirect would send the request somewhere the operator did not
		// configure; report it instead.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (d *deployer) configured() bool {
	return d.url != ""
}

// stopTimers cancels the batching delay and any waiting retry. The caller
// holds d.mu. A timer that was stopped before it ran never calls Done itself.
func (d *deployer) stopTimers() {
	if d.timer != nil && d.timer.Stop() {
		d.wg.Done()
	}
	if d.retryTimer != nil && d.retryTimer.Stop() {
		d.wg.Done()
	}
	d.timer, d.retryTimer, d.retrying = nil, nil, false
}

// schedule asks for a rebuild soon, restarting the delay on every call. It
// replaces a retry that is waiting.
func (d *deployer) schedule() {
	if !d.configured() {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.stopTimers()
	d.gen++
	d.pending = true
	d.wg.Add(1)
	d.timer = time.AfterFunc(deployDelay, func() {
		defer d.wg.Done()
		d.fire()
	})
}

// now asks for a rebuild immediately.
func (d *deployer) now() {
	d.mu.Lock()
	d.stopTimers()
	d.gen++
	d.pending = true
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		d.fire()
	}()
}

// fire makes the first attempt at a requested rebuild.
func (d *deployer) fire() {
	d.attempt(0)
}

// attempt calls the hook once. When it fails it waits deployRetryDelays[n] and
// tries again, unless a newer request or close comes first.
func (d *deployer) attempt(n int) {
	d.mu.Lock()
	if !d.pending {
		d.mu.Unlock()
		return
	}
	d.pending = false
	d.running++
	gen := d.gen
	d.mu.Unlock()

	status, errText := "ok", ""
	resp, err := d.client.Post(d.url, "application/json", nil)
	if err != nil {
		// The error text can contain the hook URL; keep it out of the API.
		status, errText = "failed", "The deploy hook could not be reached."
		// *url.Error prints the URL, which is a secret; log only the cause.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		d.log.Warn("deploy hook failed", "err", err)
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			status, errText = "failed", fmt.Sprintf("The deploy hook answered HTTP %d.", resp.StatusCode)
			d.log.Warn("deploy hook refused", "status", resp.StatusCode)
		}
	}
	now := time.Now().UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.running--
	d.lastAt, d.lastStatus, d.lastError = &now, status, errText
	if status == "ok" || n >= len(deployRetryDelays) || d.closed || d.gen != gen {
		return
	}
	// The caller's own Done is still owed, so the count is above zero here and
	// this Add cannot race Wait.
	d.retrying = true
	d.wg.Add(1)
	d.retryTimer = time.AfterFunc(deployRetryDelays[n], func() {
		defer d.wg.Done()
		d.mu.Lock()
		if d.closed || d.gen != gen {
			d.mu.Unlock()
			return
		}
		d.retrying, d.retryTimer, d.pending = false, nil, true
		d.mu.Unlock()
		d.attempt(n + 1)
	})
}

type deployStatus struct {
	Configured bool       `json:"configured"`
	Pending    bool       `json:"pending"`
	Running    bool       `json:"running"`
	Retrying   bool       `json:"retrying"`
	LastAt     *time.Time `json:"lastAt"`
	LastStatus string     `json:"lastStatus"`
	LastError  string     `json:"lastError"`
}

func (d *deployer) status() deployStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return deployStatus{Configured: d.configured(), Pending: d.pending, Running: d.running > 0, Retrying: d.retrying, LastAt: d.lastAt, LastStatus: d.lastStatus, LastError: d.lastError}
}

// close sends a pending rebuild before shutdown and waits for it.
func (d *deployer) close(ctx context.Context) {
	d.mu.Lock()
	pending := d.pending
	d.closed = true
	d.stopTimers()
	d.mu.Unlock()
	if pending {
		d.fire()
	}
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
