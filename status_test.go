package spn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// rewriteTransport redirects every request to the given test server,
// so code that hardcodes https://web.archive.org URLs can be tested locally.
type rewriteTransport struct {
	target *url.URL
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = t.target.Scheme
	req.URL.Host = t.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func newTestConnector(t *testing.T, handler http.HandlerFunc) Connector {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %s", err)
	}

	return Connector{
		AccessKey:  "AK",
		SecretKey:  "SK",
		HTTPClient: &http.Client{Transport: &rewriteTransport{target: target}},
	}
}

func TestUserStatusUpdate(t *testing.T) {
	to := UserStatus{}
	from := UserStatus{DailyCaptures: 1, DailyCapturesLimit: 2, Available: 3, Processing: 4}
	to.Update(from)
	if to != from {
		t.Errorf("Expected %+v, got %+v", from, to)
	}
}

func TestGetCaptureStatusSuccess(t *testing.T) {
	c := newTestConnector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/save/status/JOB123" {
			t.Errorf("Expected path /save/status/JOB123, got %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "LOW AK:SK" {
			t.Errorf("Unexpected Authorization header: %s", r.Header.Get("Authorization"))
		}
		if r.Header.Get("User-Agent") != userAgent {
			t.Errorf("Unexpected User-Agent header: %s", r.Header.Get("User-Agent"))
		}
		json.NewEncoder(w).Encode(CaptureStatus{
			JobID:     "JOB123",
			Status:    "success",
			Outlinks:  []string{"https://example.com"},
			Resources: []string{"https://example.com/style.css"},
		})
	})

	status, err := c.GetCaptureStatus("JOB123")
	if err != nil {
		t.Fatalf("Unexpected error: %s", err)
	}
	if status.JobID != "JOB123" || status.Status != "success" {
		t.Errorf("Unexpected status: %+v", status)
	}
	if len(status.Outlinks) != 1 || status.Outlinks[0] != "https://example.com" {
		t.Errorf("Unexpected outlinks: %+v", status.Outlinks)
	}
}

func TestGetCaptureStatusNilSlices(t *testing.T) {
	c := newTestConnector(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(CaptureStatus{JobID: "JOB123", Status: "pending"})
	})

	status, err := c.GetCaptureStatus("JOB123")
	if err != nil {
		t.Fatalf("Unexpected error: %s", err)
	}
	if status.Outlinks == nil {
		t.Errorf("Expected Outlinks to be defaulted, got nil")
	}
	if status.Resources == nil {
		t.Errorf("Expected Resources to be defaulted, got nil")
	}
}

func TestGetCaptureStatusNonOK(t *testing.T) {
	c := newTestConnector(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	_, err := c.GetCaptureStatus("JOB123")
	if err == nil {
		t.Fatal("Expected an error for non-200 response, got nil")
	}
}

func TestGetUserStatusSuccess(t *testing.T) {
	c := newTestConnector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/save/status/user" {
			t.Errorf("Expected path /save/status/user, got %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(UserStatus{
			DailyCaptures:      10,
			DailyCapturesLimit: 100,
			Available:          5,
			Processing:         2,
		})
	})

	status, err := c.GetUserStatus()
	if err != nil {
		t.Fatalf("Unexpected error: %s", err)
	}
	want := UserStatus{DailyCaptures: 10, DailyCapturesLimit: 100, Available: 5, Processing: 2}
	if status != want {
		t.Errorf("Expected %+v, got %+v", want, status)
	}
}

func TestGetUserStatusNonOK(t *testing.T) {
	c := newTestConnector(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})

	_, err := c.GetUserStatus()
	if err == nil {
		t.Fatal("Expected an error for non-200 response, got nil")
	}
}

func TestGetAvailableCaptureSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := Connector{state: &sharedState{
		status: UserStatus{Available: 1},
		ctx:    ctx,
		cancel: cancel,
	}}

	if err := c.GetAvailableCaptureSlot(); err != nil {
		t.Fatalf("Unexpected error: %s", err)
	}
	if c.state.status.Available != 0 {
		t.Errorf("Expected Available to be 0, got %d", c.state.status.Available)
	}
	if c.state.status.Processing != 1 {
		t.Errorf("Expected Processing to be 1, got %d", c.state.status.Processing)
	}
}

func TestGetAvailableCaptureSlotNotInitialized(t *testing.T) {
	if err := (Connector{}).GetAvailableCaptureSlot(); err == nil {
		t.Fatal("Expected an error for a Connector not created with Init, got nil")
	}
}

// newFetchingConnector returns a Connector with a running status fetcher
// whose requests all go to handler.
func newFetchingConnector(t *testing.T, handler http.HandlerFunc) Connector {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %s", err)
	}

	c := newConnector("AK", "SK", &http.Client{Transport: &rewriteTransport{target: target}})
	t.Cleanup(c.Close)
	return c
}

// withTimeout fails the test if f does not return within d.
func withTimeout(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("timed out after %s", d)
	}
}

func TestGetAvailableCaptureSlotFromFetcher(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(UserStatus{DailyCapturesLimit: 100, Available: 5})
	})

	withTimeout(t, 5*time.Second, func() {
		if err := c.GetAvailableCaptureSlot(); err != nil {
			t.Errorf("Unexpected error: %s", err)
		}
	})
}

func TestGetAvailableCaptureSlotFetchError(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})

	withTimeout(t, 5*time.Second, func() {
		if err := c.GetAvailableCaptureSlot(); err == nil {
			t.Error("Expected an error when the status fetch fails, got nil")
		}
	})
}

func TestGetAvailableCaptureSlotDailyLimit(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(UserStatus{DailyCaptures: 100, DailyCapturesLimit: 100})
	})

	withTimeout(t, 5*time.Second, func() {
		if err := c.GetAvailableCaptureSlot(); !errors.Is(err, ErrDailyLimitReached) {
			t.Errorf("Expected ErrDailyLimitReached, got %v", err)
		}
	})
}

func TestGetAvailableCaptureSlotBlocked(t *testing.T) {
	for _, statusExt := range []string{"error:blocked-user", "error:blocked-client-ip"} {
		t.Run(statusExt, func(t *testing.T) {
			c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"status": "error", "status_ext": "` + statusExt + `", "message": "blocked"}`))
			})

			withTimeout(t, 5*time.Second, func() {
				err := c.GetAvailableCaptureSlot()
				if !errors.Is(err, ErrUserBlocked) {
					t.Errorf("Expected ErrUserBlocked, got %v", err)
				}
				if err != nil && !strings.Contains(err.Error(), statusExt) {
					t.Errorf("Expected error to mention %q, got %q", statusExt, err)
				}
			})
		})
	}
}

func TestUserStatusBlockedErr(t *testing.T) {
	tests := []struct {
		status  UserStatus
		blocked bool
	}{
		{UserStatus{Available: 5}, false},
		{UserStatus{Status: "error", StatusExt: "error:blocked-user"}, true},
		{UserStatus{Status: "error", StatusExt: "error:blocked-client-ip"}, true},
		{UserStatus{Status: "error", StatusExt: "error:job-failed"}, false},
		{UserStatus{StatusExt: "error:blocked-user"}, false},
	}
	for _, tt := range tests {
		if got := tt.status.blockedErr() != nil; got != tt.blocked {
			t.Errorf("%+v: expected blocked=%v, got %v", tt.status, tt.blocked, got)
		}
	}
}

func TestCloseUnblocksWaiters(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(UserStatus{DailyCapturesLimit: 100, Processing: 5})
	})

	errs := make(chan error, 1)
	go func() { errs <- c.GetAvailableCaptureSlot() }()
	time.Sleep(100 * time.Millisecond)

	withTimeout(t, 5*time.Second, func() {
		c.Close()
		if err := <-errs; !errors.Is(err, ErrClosed) {
			t.Errorf("Expected ErrClosed, got %v", err)
		}
	})
}

func TestCloseTwice(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(UserStatus{Available: 5})
	})

	withTimeout(t, 5*time.Second, func() {
		c.Close()
		c.Close()
		copied := c
		copied.Close()
	})
}

func TestCloseInterruptsInFlightFetch(t *testing.T) {
	release := make(chan struct{})
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	time.Sleep(100 * time.Millisecond) // let the fetcher start its request

	withTimeout(t, 5*time.Second, c.Close)
}

func TestCapture(t *testing.T) {
	c := newFetchingConnector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/save/status/user" {
			json.NewEncoder(w).Encode(UserStatus{DailyCapturesLimit: 100, Available: 5})
			return
		}
		if r.Method != "POST" || r.URL.Path != "/save" {
			t.Errorf("Unexpected request %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("Unexpected Content-Type: %s", ct)
		}
		if r.FormValue("url") != "https://example.com" || r.FormValue("capture_all") != "1" {
			t.Errorf("Unexpected form: %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(CaptureResponse{URL: "https://example.com", JobID: "JOB123"})
	})

	withTimeout(t, 5*time.Second, func() {
		resp, err := c.Capture("https://example.com", CaptureOptions{CaptureAll: true})
		if err != nil {
			t.Fatalf("Unexpected error: %s", err)
		}
		if resp.JobID != "JOB123" {
			t.Errorf("Unexpected response: %+v", resp)
		}
	})
}
