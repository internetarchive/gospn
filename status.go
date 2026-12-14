package spn

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// UserStatus represent the data returned by the /save/status/user endpoint
type UserStatus struct {
	DailyCaptures      int `json:"daily_captures"`
	DailyCapturesLimit int `json:"daily_captures_limit"`
	Available          int `json:"available"`
	Processing         int `json:"processing"`
}

func (to *UserStatus) Update(from UserStatus) {
	to.DailyCaptures = from.DailyCaptures
	to.DailyCapturesLimit = from.DailyCapturesLimit
	to.Available = from.Available
	to.Processing = from.Processing
}

// CaptureStatus represent the date returned by the /save/status/{job_id} endpoint
type CaptureStatus struct {
	Timestamp   string   `json:"timestamp"`
	DurationSec float64  `json:"duration_sec"`
	OriginalURL string   `json:"original_url"`
	Status      string   `json:"status"`
	StatusExt   string   `json:"status_ext"`
	JobID       string   `json:"job_id"`
	Outlinks    []string `json:"outlinks"`
	Resources   []string `json:"resources"`
	Exception   string   `json:"exception"`
	Message     string   `json:"message"`
}

// GetCaptureStatus retrieve the informations about a SPN job
func (c Connector) GetCaptureStatus(jobID string) (captureStatus CaptureStatus, err error) {
	// Build request
	req, err := http.NewRequest("GET", "https://web.archive.org/save/status/"+jobID, nil)
	if err != nil {
		return captureStatus, err
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "LOW "+c.AccessKey+":"+c.SecretKey)
	req.Header.Set("User-Agent", userAgent)

	// Execute request
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return captureStatus, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return captureStatus, fmt.Errorf("SPN GetCaptureStatus failed with status code %d", resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(&captureStatus); err != nil {
		return captureStatus, fmt.Errorf("Failed to unmarshal JSON: %s", err)
	}

	if captureStatus.Outlinks == nil {
		captureStatus.Outlinks = []string{""}
	}

	if captureStatus.Resources == nil {
		captureStatus.Resources = []string{""}
	}

	return captureStatus, nil
}

// GetUserStatus retrieve the user status for a given SPN account
func (c Connector) GetUserStatus() (userStatus UserStatus, err error) {
	return c.getUserStatus(context.Background())
}

func (c Connector) getUserStatus(ctx context.Context) (userStatus UserStatus, err error) {
	// Build request
	req, err := http.NewRequestWithContext(ctx, "GET", "https://web.archive.org/save/status/user", nil)
	if err != nil {
		return userStatus, err
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "LOW "+c.AccessKey+":"+c.SecretKey)
	req.Header.Set("User-Agent", userAgent)

	// Execute request
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return userStatus, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return userStatus, fmt.Errorf("SPN GetUserStatus failed with status code %d", resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(&userStatus); err != nil {
		return userStatus, fmt.Errorf("Failed to unmarshal JSON: %s", err)
	}

	return userStatus, nil
}

// sleepCtx sleeps for d, or until ctx is done. It returns false if ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Refresh the cached user status in the background, until Close is called
func (c *Connector) cachedUserStatusFetcher() {
	s := c.state
	defer close(s.stopped)
	logger.Debug("Starting cachedUserStatusFetcher")
	defer logger.Debug("cachedUserStatusFetcher exited")
	lastFetch := time.Unix(0, 0)
	for {
		if s.ctx.Err() != nil {
			return
		}

		s.mu.Lock()
		skip := time.Since(lastFetch) < time.Second*10 && s.status.Available > 2
		s.mu.Unlock()
		if skip {
			if !sleepCtx(s.ctx, time.Second) {
				return
			}
			continue
		}

		// Make sure we don't fetch the status too often (< 2s)
		wait := time.Second*2 - time.Since(lastFetch)
		if wait > 0 {
			logger.Debug("Waiting before fetching user status", "wait", wait)
			if !sleepCtx(s.ctx, wait) {
				return
			}
		}

		logger.Debug("Fetching user status")

		lastFetch = time.Now()
		userStatus, err := c.getUserStatus(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			logger.Error("Failed to fetch user status", "error", err)
			s.mu.Lock()
			s.lastErr = err
			s.mu.Unlock()
			continue
		}

		logger.Debug("User status fetched", "status", userStatus)
		s.mu.Lock()
		s.status.Update(userStatus)
		s.lastErr = nil
		snapshot := s.status
		s.mu.Unlock()
		logger.Debug("cachedStatus updated", "cachedStatus", snapshot)
	}
}

// GetAvailableCaptureSlot waits until a capture slot is available and reserves it.
// It returns an error instead of waiting when the Connector is closed, when the
// most recent user status fetch failed, or when the daily capture limit is reached.
func (c Connector) GetAvailableCaptureSlot() (err error) {
	s := c.state
	if s == nil {
		return errNotInitialized
	}
	for {
		if s.ctx.Err() != nil {
			return ErrClosed
		}

		s.mu.Lock()
		if s.status.Available > 0 {
			s.status.Available--
			s.status.Processing++
			snapshot := s.status
			s.mu.Unlock()
			logger.Debug("AwaitAvailableSlot return", "cachedStatus", snapshot)
			return nil
		}
		lastErr := s.lastErr
		limitReached := s.status.DailyCapturesLimit > 0 && s.status.DailyCaptures >= s.status.DailyCapturesLimit
		s.mu.Unlock()

		if lastErr != nil {
			return fmt.Errorf("spn: no capture slot available, user status fetch failed: %w", lastErr)
		}
		if limitReached {
			return ErrDailyLimitReached
		}

		logger.Debug("AwaitAvailableSlot waiting")
		if !sleepCtx(s.ctx, time.Second) {
			return ErrClosed
		}
	}
}
