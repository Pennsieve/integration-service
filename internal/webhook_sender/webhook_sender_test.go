package webhook_sender

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pennsieve/integration-service/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	retryBackoff = 10 * time.Millisecond
	os.Exit(m.Run())
}

func TestSendWebhookWithRetry_SuccessNoRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := sendWebhookWithRetry(context.Background(), srv.URL, []byte(`{}`))
	require.NoError(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "a 2xx should not retry")
}

func TestSendWebhookWithRetry_Non2xxReportsStatus(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	err := sendWebhookWithRetry(context.Background(), srv.URL, []byte(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-2xx status 500")
	assert.NotContains(t, err.Error(), "%!w", "error must not wrap a nil")
	assert.Equal(t, int32(maxRetries), atomic.LoadInt32(&calls), "non-2xx should exhaust retries")
}

func TestSendWebhookWithRetry_TransportErrorReported(t *testing.T) {
	err := sendWebhookWithRetry(context.Background(), "http://127.0.0.1:0", []byte(`{}`))
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "after 3 attempts"))
	assert.NotContains(t, err.Error(), "%!w", "error must not wrap a nil")
}

func TestSendWebhookWithRetry_ClientErrorNotRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err := sendWebhookWithRetry(context.Background(), srv.URL, []byte(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-2xx status 404")
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "a 404 fails the same way every time")
}

func TestSendWebhookWithRetry_RateLimitRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	require.NoError(t, sendWebhookWithRetry(context.Background(), srv.URL, []byte(`{}`)))
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls))
}

func TestSendWebhookWithRetry_StopsAtContextDeadline(t *testing.T) {
	saved := retryBackoff
	retryBackoff = time.Minute
	defer func() { retryBackoff = saved }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := sendWebhookWithRetry(ctx, srv.URL, []byte(`{}`))
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "the backoff must not outlive the context")
}

func TestSendWebhookWithRetry_HangingReceiverIsCutOffByContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.Error(t, sendWebhookWithRetry(ctx, srv.URL, []byte(`{}`)))
	assert.Less(t, time.Since(start), 5*time.Second)
}

// eventsNamed returns n CREATE_PACKAGE events, each with a distinct
// organizationId so a receiver can tell them apart.
func eventsNamed(n int) []models.EventMessage {
	ds := 2325
	msgs := make([]models.EventMessage, n)
	for i := range msgs {
		msgs[i] = models.EventMessage{OrgID: strconv.Itoa(i + 1), DatasetID: &ds, Category: "FILES", Type: "CREATE_PACKAGE"}
	}
	return msgs
}

// recorder is a webhook receiver that records the organizationId of every
// message it's sent, in arrival order.
type recorder struct {
	mu   sync.Mutex
	orgs []string
}

func (rec *recorder) handler(delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		rec.mu.Lock()
		rec.orgs = append(rec.orgs, m["organizationId"].(string))
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}
}

func TestBroadcastMessages_SendsEachURLsMessagesInOrderAndURLsConcurrently(t *testing.T) {
	var a, b recorder
	srvA := httptest.NewServer(a.handler(20 * time.Millisecond))
	defer srvA.Close()
	srvB := httptest.NewServer(b.handler(20 * time.Millisecond))
	defer srvB.Close()

	msgs := eventsNamed(10)
	start := time.Now()
	BroadcastMessages(context.Background(), map[string]models.WebhookMessage{
		"2325:FILES": {Messages: msgs, URLs: []string{srvA.URL, srvB.URL, srvA.URL}},
	})
	elapsed := time.Since(start)

	var want []string
	for _, m := range msgs {
		want = append(want, m.OrgID)
	}
	assert.Equal(t, want, a.orgs, "a duplicate URL is sent each message once, in order")
	assert.Equal(t, want, b.orgs)
	assert.Less(t, elapsed, 380*time.Millisecond, "the two URLs should be sent to concurrently")
}

func TestBroadcastMessages_StopsAtContextDeadline(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	BroadcastMessages(ctx, map[string]models.WebhookMessage{
		"2325:FILES": {Messages: eventsNamed(50), URLs: []string{srv.URL}},
	})
	assert.Less(t, time.Since(start), time.Second, "a 50-message batch must not run past the deadline")
	assert.Less(t, atomic.LoadInt32(&calls), int32(50))
}
