package spn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	userAgent = "gospn (+https://github.com/internetarchive/gospn)"
	baseURL   = "https://web.archive.org/save"
)

// ErrClosed is returned when waiting for a capture slot on a closed Connector.
var ErrClosed = errors.New("spn: connector closed")

// ErrDailyLimitReached is returned when the account has used all of its daily captures.
var ErrDailyLimitReached = errors.New("spn: daily capture limit reached")

// ErrUserBlocked is returned when SPN reports that the account or its IP is
// blocked (status_ext "error:blocked-user" or "error:blocked-client-ip").
// Retrying will not help.
var ErrUserBlocked = errors.New("spn: user is blocked")

// errNotInitialized is returned when a Connector that was not created with Init
// is used for something that needs the background status fetcher.
var errNotInitialized = errors.New("spn: connector not created with Init")

// Connector represent the necessary data to execute SPN requests
type Connector struct {
	AccessKey  string
	SecretKey  string
	HTTPClient *http.Client
	state      *sharedState // shared across copies of Connector
}

// sharedState holds the cached user status and the lifecycle of the
// background fetcher. It is shared by all copies of a Connector.
type sharedState struct {
	mu      sync.Mutex // protects status, lastErr and blocked
	status  UserStatus
	lastErr error // error from the most recent status fetch, nil if it succeeded
	blocked error // wraps ErrUserBlocked if the most recent status says so, else nil

	ctx       context.Context // cancelled by Close
	cancel    context.CancelFunc
	closeOnce sync.Once
	stopped   chan struct{} // closed when the fetcher has exited
}

// Close stops the background user status fetcher and waits for it to exit.
// It is safe to call Close more than once and from several goroutines.
func (c *Connector) Close() {
	if c.state == nil {
		return
	}
	logger.Debug("Stopping cachedUserStatusFetcher")
	c.state.closeOnce.Do(c.state.cancel)
	<-c.state.stopped
	logger.Debug("[OK] cachedUserStatusFetcher stopped")
}

// CaptureResponse represent the JSON response from SPN
// returned when a capture is executed
type CaptureResponse struct {
	URL       string `json:"url"`
	JobID     string `json:"job_id"`
	Status    string `json:"status"`
	StatusExt string `json:"status_ext"`
	Message   string `json:"message"`
}

// Init initialize the SPN connector that can be used
// to trigger archiving for an URL
func Init(accessKey, secretKey string) (Connector, error) {
	client := &http.Client{
		Timeout: time.Second * 40,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// TODO: test keys validity?

	return newConnector(accessKey, secretKey, client), nil
}

func newConnector(accessKey, secretKey string, client *http.Client) Connector {
	ctx, cancel := context.WithCancel(context.Background())
	connector := Connector{
		AccessKey:  accessKey,
		SecretKey:  secretKey,
		HTTPClient: client,
		state: &sharedState{
			ctx:     ctx,
			cancel:  cancel,
			stopped: make(chan struct{}),
		},
	}
	go connector.cachedUserStatusFetcher()
	return connector
}

// do sends an authenticated request to baseURL+path and returns the response
// and its body. A response with a status other than 200 is an error.
func (c Connector) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "LOW "+c.AccessKey+":"+c.SecretKey)
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("SPN %s %s failed with status code %d, response: %s", method, baseURL+path, resp.StatusCode, data)
	}
	return resp, data, nil
}

// getJSON sends a GET request to baseURL+path and decodes the JSON response into out.
func (c Connector) getJSON(ctx context.Context, path string, out any) error {
	_, data, err := c.do(ctx, "GET", path, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("Failed to unmarshal JSON: %w", err)
	}
	return nil
}
