// Package analytics sends the bot's activity to PostHog.
//
// Every event is captured on the server: from the Discord gateway handlers or
// from an HTTP request the bot itself served. Nothing is loaded into a
// visitor's browser.
//
// The events only count interactions. They never say who: no Discord ID,
// username, email address, message text or IP address leaves the bot, and
// every event is recorded against one shared anonymous ID with no person
// profile. Capture enforces this by dropping any property that is not a
// number, a flag or one of the known short labels in labelKeys, so a caller
// cannot leak by passing the wrong thing.
package analytics

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// anonymous is the distinct ID of every event. It identifies nobody.
const anonymous = "steki-bot"

// labelKeys are the only properties whose string values are sent: short fixed
// labels (a route, a command, a step) and Discord's guild and channel IDs,
// which name places rather than members. Numbers and flags are always sent.
var labelKeys = map[string]bool{
	"guild_id": true, "channel_id": true, "kind": true, "command": true,
	"custom_id": true, "action": true, "step": true, "outcome": true,
	"page": true, "state": true, "university": true, "tool": true,
	"mcp_method": true, "method": true, "route": true, "captcha": true,
	"emoji": true,
}

const maxLabel = 64

// The most events, and batches of them, held in memory while PostHog cannot be
// reached. Further events are dropped.
const (
	maxQueuedEvents  = 1000
	maxQueuedBatches = 20
	batchSize        = maxQueuedEvents / maxQueuedBatches
	flushInterval    = 5 * time.Second
	requestTimeout   = 10 * time.Second
)

type captureEvent struct {
	Event      string         `json:"event"`
	DistinctID string         `json:"distinct_id"`
	Timestamp  time.Time      `json:"timestamp"`
	Properties map[string]any `json:"properties"`
}

type batchPayload struct {
	APIKey string         `json:"api_key"`
	Batch  []captureEvent `json:"batch"`
}

// Client forwards events to PostHog. The zero value and nil are valid and
// drop everything, so callers never check whether analytics is configured.
type Client struct {
	apiKey   string
	endpoint string
	http     *http.Client
	log      *slog.Logger

	events    chan captureEvent
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New returns a client for the PostHog project with the given key, or nil
// when key is empty. host is the ingestion endpoint, for example
// https://eu.i.posthog.com.
func New(key, host string, logger *slog.Logger) (*Client, error) {
	if key == "" {
		return nil, nil
	}
	return newClient(key, host, logger, &http.Client{Timeout: requestTimeout}), nil
}

func newClient(key, host string, logger *slog.Logger, httpClient *http.Client) *Client {
	if host == "" {
		host = "https://us.i.posthog.com"
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	c := &Client{
		apiKey:   key,
		endpoint: strings.TrimRight(host, "/") + "/batch/",
		http:     httpClient,
		log:      logger,
		events:   make(chan captureEvent, maxQueuedEvents),
		quit:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go c.loop()
	return c
}

// Capture records one event. props are filtered: see the package comment.
func (c *Client) Capture(event string, props map[string]any) {
	if c == nil || c.events == nil {
		return
	}
	p := make(map[string]any, len(props)+2)
	for k, v := range props {
		if v, ok := clean(k, v); ok {
			p[k] = v
		}
	}
	// Every request reaches PostHog from this server, so its location says
	// nothing about the member.
	p["$geoip_disable"] = true
	// No person profile: the event counts, but PostHog creates no person.
	p["$process_person_profile"] = false

	select {
	case c.events <- captureEvent{
		Event:      event,
		DistinctID: anonymous,
		Timestamp:  time.Now().UTC(),
		Properties: p,
	}:
	default:
	}
}

// clean returns v if it may be sent as property k.
func clean(k string, v any) (any, bool) {
	switch v := v.(type) {
	case bool, int, int32, int64, uint, uint32, uint64, float32, float64:
		return v, true
	case string:
		if labelKeys[k] {
			return clip(v, maxLabel), true
		}
	case []string:
		// The content types of a message's attachments.
		if k == "attachment_types" {
			out := make([]string, len(v))
			for i, t := range v {
				out[i] = clip(t, maxLabel)
			}
			return out, true
		}
	}
	return nil, false
}

// Close flushes the queued events. It blocks until they are sent or the
// client gives up.
func (c *Client) Close() {
	if c == nil || c.quit == nil {
		return
	}
	c.closeOnce.Do(func() { close(c.quit) })
	<-c.done
}

func (c *Client) loop() {
	defer close(c.done)

	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	var pending []captureEvent
	var failed [][]captureEvent

	flush := func(final bool) {
		if len(pending) > 0 {
			for len(pending) > 0 {
				n := min(len(pending), batchSize)
				chunk := pending[:n]
				pending = pending[n:]
				if len(failed) >= maxQueuedBatches {
					failed = failed[1:]
				}
				failed = append(failed, chunk)
			}
		}
		for len(failed) > 0 {
			if err := c.sendBatch(failed[0]); err != nil {
				c.log.Warn("posthog: batch send failed", "error", err, "events", len(failed[0]))
				if final {
					return
				}
				return
			}
			failed = failed[1:]
		}
	}

	for {
		select {
		case ev := <-c.events:
			pending = append(pending, ev)
			if len(pending) >= batchSize {
				flush(false)
			}
		case <-ticker.C:
			flush(false)
		case <-c.quit:
			for {
				select {
				case ev := <-c.events:
					pending = append(pending, ev)
				default:
					flush(true)
					return
				}
			}
		}
	}
}

func (c *Client) sendBatch(batch []captureEvent) error {
	raw, err := json.Marshal(batchPayload{
		APIKey: c.apiKey,
		Batch:  batch,
	})
	if err != nil {
		return fmt.Errorf("marshal batch: %w", err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		return fmt.Errorf("gzip batch: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.endpoint, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
