package spn

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Capture execute a capture via https://web.archive.org/save
// and return the response. Options for the capture can be specified
// when calling the method
func (c Connector) Capture(URL string, options CaptureOptions) (CaptureResponse, error) {
	var captureResponse CaptureResponse
	if err := c.GetAvailableCaptureSlot(); err != nil {
		return captureResponse, err
	}

	values := options.Encode()
	values.Set("url", URL)
	payload := values.Encode()
	logger.Debug("Executing capture request", "payload", payload)

	resp, body, err := c.do(context.Background(), "POST", "", strings.NewReader(payload))
	if err != nil {
		return captureResponse, err
	}
	logger.Debug("Capture response", "status", resp.StatusCode, "body", string(body))

	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		return captureResponse, fmt.Errorf("SPN response is not JSON, Content-Type: %s, response: %s", ct, body)
	}
	if err := json.Unmarshal(body, &captureResponse); err != nil {
		return captureResponse, fmt.Errorf("Failed to unmarshal JSON: %w", err)
	}
	return captureResponse, nil
}
