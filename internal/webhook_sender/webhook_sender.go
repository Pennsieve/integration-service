package webhook_sender

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Pennsieve/integration-service/internal/models"
	"github.com/Pennsieve/integration-service/internal/utils"
)

// Every send is bounded. The connect budget (250ms) matches the Python
// original; requestTimeout bounds the whole request, response included. An
// unbounded read let one slow or hanging webhook hold the batch until the
// Lambda timed out, after which SQS redelivered the whole batch (re-sending
// every webhook in it) until it landed in the DLQ.
var (
	httpClient = &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 250 * time.Millisecond}).DialContext,
			MaxIdleConnsPerHost: maxConcurrentURLs,
		},
	}
)

const (
	maxRetries     = 3
	requestTimeout = 10 * time.Second

	// maxConcurrentURLs bounds how many webhook URLs are sent to at once.
	// Messages to one URL still go one at a time, in order, so a receiver
	// (Slack's incoming webhooks allow about one a second) isn't flooded.
	maxConcurrentURLs = 10
)

// retryBackoff is the base delay between attempts; a var so tests can
// shorten it.
var retryBackoff = 2 * time.Second

// retryable reports whether a response status is worth another attempt:
// server errors, timeouts and rate limiting. Any other 4xx (a wrong URL, a
// rejected payload) fails the same way every time.
func retryable(status int) bool {
	return status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

func sendWebhookWithRetry(ctx context.Context, url string, body []byte) error {
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(body))
		if err != nil {
			// A URL that can't make a request never will.
			return fmt.Errorf("failed to create request for %s: %w", url, err)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if resp != nil {
			if cerr := resp.Body.Close(); cerr != nil {
				log.Printf("Error closing response body: %v", cerr)
			}
		}
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}

		// Record why this attempt failed: the transport errored, or the
		// response was non-2xx.
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("non-2xx status %d", resp.StatusCode)
			if !retryable(resp.StatusCode) {
				return fmt.Errorf("failed to deliver message to %s: %w", url, lastErr)
			}
		}
		if ctx.Err() != nil {
			break
		}

		if attempt < maxRetries {
			jitter := time.Duration(rand.Int63n(1000)) * time.Millisecond
			backoffDuration := (retryBackoff * time.Duration(attempt)) + jitter
			log.Printf("Attempt %d failed for %s: %v. Retrying in %v", attempt, url, lastErr, backoffDuration)
			if !sleep(ctx, backoffDuration) {
				break
			}
		}
	}

	return fmt.Errorf("failed to deliver message to %s after %d attempts: %w", url, maxRetries, lastErr)
}

// sleep waits for d, or until ctx is done, and reports whether it waited the
// whole time.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// BroadcastMessages delivers every message to each of its webhook URLs. URLs
// are sent to concurrently (up to maxConcurrentURLs), each URL's messages in
// order. Failures are logged, never returned: a returned error would retry
// the whole SQS batch and re-send every webhook in it.
//
// It stops when ctx is done. The handler gives it a deadline short of the
// Lambda timeout, so a slow or failing receiver loses its remaining messages
// (logged) instead of timing the invocation out and sending the whole batch
// to the DLQ.
func BroadcastMessages(ctx context.Context, messages map[string]models.WebhookMessage) {
	byURL := make(map[string][]models.EventMessage)
	var urls []string
	for _, record := range messages {
		seen := make(map[string]bool)
		for _, url := range record.URLs {
			if seen[url] {
				continue
			}
			seen[url] = true
			if _, ok := byURL[url]; !ok {
				urls = append(urls, url)
			}
			byURL[url] = append(byURL[url], record.Messages...)
		}
	}

	sem := make(chan struct{}, maxConcurrentURLs)
	var wg sync.WaitGroup
	for _, url := range urls {
		wg.Add(1)
		go func(url string, msgs []models.EventMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				log.Printf("ERROR webhook deadline reached; %d message(s) to %s not sent: %v", len(msgs), url, ctx.Err())
				return
			}
			defer func() { <-sem }()
			sendAll(ctx, url, msgs)
		}(url, byURL[url])
	}
	wg.Wait()
}

// sendAll sends msgs to url in order, stopping when ctx is done.
func sendAll(ctx context.Context, url string, msgs []models.EventMessage) {
	for i, msg := range msgs {
		if err := ctx.Err(); err != nil {
			log.Printf("ERROR webhook deadline reached; %d message(s) to %s not sent: %v", len(msgs)-i, url, err)
			return
		}
		body, err := utils.WebhookBodyParser(url, msg)
		if err != nil {
			log.Printf("Failed to parse webhook body for %s: %v", url, err)
			continue
		}
		if err := sendWebhookWithRetry(ctx, url, body); err != nil {
			log.Printf("Failed to send webhook: %v", err)
		}
	}
}
