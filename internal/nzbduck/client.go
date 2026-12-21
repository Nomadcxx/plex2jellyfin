// Package nzbduck tells the NZBduck download client what Plex2Jellyfin did
// with a download, so the reason shows up in that job's history.
package nzbduck

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Outcome is what Plex2Jellyfin did with a download.
type Outcome string

const (
	Imported  Outcome = "imported"
	Discarded Outcome = "discarded"
	Kept      Outcome = "kept"
)

type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

func NewClient(url, apiKey string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(url, "/"),
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Report records the outcome for the download at path. NZBduck answers 404
// for a path it did not publish, such as a torrent, which is not an error.
func (c *Client) Report(ctx context.Context, path string, outcome Outcome, message string) error {
	body, err := json.Marshal(map[string]string{
		"path": path, "outcome": string(outcome), "message": message, "source": "Plex2Jellyfin",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/importer-report", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", c.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode/100 == 2 {
		return nil
	}
	return fmt.Errorf("nzbduck importer report: HTTP %d", resp.StatusCode)
}
