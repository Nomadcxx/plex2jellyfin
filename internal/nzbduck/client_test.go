package nzbduck

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportSendsOutcomeToNZBduck(t *testing.T) {
	var got map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/importer-report", r.URL.Path)
		assert.Equal(t, "secret", r.Header.Get("X-Api-Key"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"job":1,"recorded":true}`))
	}))
	defer server.Close()

	err := NewClient(server.URL+"/", "secret").Report(context.Background(), "/downloads/tv/Show.S01E01", Discarded, "identical copy already in library")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"path": "/downloads/tv/Show.S01E01", "outcome": "discarded",
		"message": "identical copy already in library", "source": "Plex2Jellyfin",
	}, got)
}

func TestReportIgnoresPathsNZBduckDidNotPublish(t *testing.T) {
	for status, wantErr := range map[int]bool{http.StatusNotFound: false, http.StatusUnauthorized: true, http.StatusInternalServerError: true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		err := NewClient(server.URL, "secret").Report(context.Background(), "/torrents/x.mkv", Imported, "")
		server.Close()
		assert.Equal(t, wantErr, err != nil, "status %d: %v", status, err)
	}
}
