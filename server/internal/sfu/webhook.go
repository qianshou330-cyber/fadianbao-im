package sfu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultWebhookTimeout     = 3 * time.Second
	defaultWebhookConcurrency = 8
)

// EventWebhookPayload is the Contract W1-1 JSON payload posted from fadianbao-sfu
// to fadianbao-server's internal SFU event webhook (/api/v1/internal/sfu/events).
type EventWebhookPayload struct {
	Event  string `json:"event"`
	RoomID string `json:"room_id"`
	PeerID string `json:"peer_id"`
	UserID string `json:"user_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// EventWebhookConfig configures the bounded asynchronous SFU event webhook dispatcher.
type EventWebhookConfig struct {
	URL            string
	SharedSecret   string
	Timeout        time.Duration
	MaxConcurrency int
	Client         *http.Client
	Logger         *log.Logger
}

// EventWebhookDispatcher posts selected SFU PeerEvents asynchronously without ever blocking
// the SFU engine's eventLoop or media forwarding paths.
type EventWebhookDispatcher struct {
	url          string
	sharedSecret string
	timeout      time.Duration
	client       *http.Client
	logger       *log.Logger
	sem          chan struct{}

	mu     sync.RWMutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewEventWebhookDispatcher constructs a bounded asynchronous webhook dispatcher.
// Returns nil when cfg.URL is empty.
func NewEventWebhookDispatcher(parent context.Context, cfg EventWebhookConfig) *EventWebhookDispatcher {
	targetURL := strings.TrimSpace(cfg.URL)
	if targetURL == "" {
		return nil
	}
	if parent == nil {
		parent = context.Background()
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = defaultWebhookConcurrency
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}
	ctx, cancel := context.WithCancel(parent)
	return &EventWebhookDispatcher{
		url:          targetURL,
		sharedSecret: strings.TrimSpace(cfg.SharedSecret),
		timeout:      timeout,
		client:       client,
		logger:       logger,
		sem:          make(chan struct{}, maxConc),
		ctx:          ctx,
		cancel:       cancel,
	}
}

// ShouldForwardEvent reports whether ev should be delivered to the API internal SFU webhook.
func ShouldForwardEvent(ev PeerEvent) bool {
	return ev.Type == "renegotiation_needed" || ev.Type == "disconnected"
}

// Dispatch enqueues a non-blocking webhook POST for renegotiation_needed and disconnected events.
func (d *EventWebhookDispatcher) Dispatch(ev PeerEvent) bool {
	if d == nil || d.url == "" || !ShouldForwardEvent(ev) {
		return false
	}
	body, err := json.Marshal(EventWebhookPayload{
		Event:  ev.Type,
		RoomID: ev.RoomID,
		PeerID: ev.PeerID,
		UserID: ev.UserID,
		Reason: ev.Reason,
	})
	if err != nil {
		return false
	}

	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return false
	}
	select {
	case d.sem <- struct{}{}:
		d.wg.Add(1)
	default:
		d.mu.RUnlock()
		d.logger.Printf("sfu webhook: dropping event=%s room=%s peer=%s (dispatcher saturated)", ev.Type, ev.RoomID, ev.PeerID)
		return false
	}
	parentCtx := d.ctx
	d.mu.RUnlock()

	go func() {
		defer func() {
			<-d.sem
			d.wg.Done()
		}()
		reqCtx, cancel := context.WithTimeout(parentCtx, d.timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, d.url, bytes.NewReader(body))
		if err != nil {
			d.logger.Printf("sfu webhook: build request failed event=%s room=%s peer=%s err=%v", ev.Type, ev.RoomID, ev.PeerID, err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if d.sharedSecret != "" {
			req.Header.Set(HeaderSFUSecret, d.sharedSecret)
		}
		resp, err := d.client.Do(req)
		if err != nil {
			d.logger.Printf("sfu webhook: post failed event=%s room=%s peer=%s err=%v", ev.Type, ev.RoomID, ev.PeerID, err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 {
			d.logger.Printf("sfu webhook: non-2xx status=%d event=%s room=%s peer=%s", resp.StatusCode, ev.Type, ev.RoomID, ev.PeerID)
		}
	}()
	return true
}

// Close stops accepting new webhook events and waits up to waitTimeout for in-flight POSTs to finish
// before cancelling remaining requests and ensuring zero leaked goroutines.
func (d *EventWebhookDispatcher) Close(waitTimeout time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	if waitTimeout > 0 {
		select {
		case <-done:
			d.cancel()
			return
		case <-time.After(waitTimeout):
		}
	}
	d.cancel()
	<-done
}
