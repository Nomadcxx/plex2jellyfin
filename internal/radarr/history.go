package radarr

import (
	"fmt"
	"net/url"
	"time"
)

// GetGrabsSince returns the releases Radarr grabbed since the given time.
func (c *Client) GetGrabsSince(since time.Time) ([]HistoryRecord, error) {
	// eventType 1 is "grabbed" in every v3 API.
	endpoint := "/api/v3/history/since?eventType=1&date=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	var records []HistoryRecord
	if err := c.get(endpoint, &records); err != nil {
		return nil, fmt.Errorf("getting grabs since %s: %w", since.Format(time.RFC3339), err)
	}
	return records, nil
}
