package spn

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// UserStatus represent the data returned by the /save/status/user endpoint
type UserStatus struct {
	DailyCaptures      int `json:"daily_captures"`
	DailyCapturesLimit int `json:"daily_captures_limit"`
	Available          int `json:"available"`
	Processing         int `json:"processing"`

	// Status and StatusExt are only set on error, e.g. Status "error" and
	// StatusExt "error:blocked-user" when the account is blocked.
	Status    string `json:"status,omitempty"`
	StatusExt string `json:"status_ext,omitempty"`
}

// blockedStatusExts are the status_ext values of a user status that mean
// the account or its IP is blocked from using SPN.
var blockedStatusExts = []string{"error:blocked-user", "error:blocked-client-ip"}

// blockedErr returns an error wrapping ErrUserBlocked if the user status says
// the account or its IP is blocked, and nil otherwise.
func (us UserStatus) blockedErr() error {
	if us.Status == "error" && slices.Contains(blockedStatusExts, us.StatusExt) {
		return fmt.Errorf("%w (%s)", ErrUserBlocked, us.StatusExt)
	}
	return nil
}

// Update overwrites to with from.
func (to *UserStatus) Update(from UserStatus) {
	*to = from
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
func (c Connector) GetCaptureStatus(jobID string) (CaptureStatus, error) {
	var captureStatus CaptureStatus
	if err := c.getJSON(context.Background(), "/status/"+jobID, &captureStatus); err != nil {
		return captureStatus, err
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
func (c Connector) GetUserStatus() (UserStatus, error) {
	return c.getUserStatus(context.Background())
}

func (c Connector) getUserStatus(ctx context.Context) (UserStatus, error) {
	var userStatus UserStatus
	err := c.getJSON(ctx, "/status/user", &userStatus)
	return userStatus, err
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

		// Make sure we don't fetch the status too often (< 6s)
		wait := time.Second*6 - time.Since(lastFetch)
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
		s.status = userStatus
		s.lastErr = nil
		s.blocked = userStatus.blockedErr()
		s.mu.Unlock()
	}
}

// GetAvailableCaptureSlot waits until a capture slot is available and reserves it.
// It returns an error instead of waiting when the Connector is closed, when the
// account or its IP is blocked (ErrUserBlocked), when the most recent user
// status fetch failed, or when the daily capture limit is reached.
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
		if blocked := s.blocked; blocked != nil {
			s.mu.Unlock()
			return blocked
		}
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
