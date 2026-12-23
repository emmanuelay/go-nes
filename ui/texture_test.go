package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFetchThumbnail(t *testing.T) {
	stall := make(chan bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("half"))
		if r.URL.Path == "/stall" {
			w.(http.Flusher).Flush()
			<-stall
		}
		w.Write([]byte(" and half"))
	}))
	defer server.Close()
	defer close(stall)
	defer func(d time.Duration) { thumbnailClient.Timeout = d }(thumbnailClient.Timeout)
	thumbnailClient.Timeout = 200 * time.Millisecond

	dir := t.TempDir()
	filename := filepath.Join(dir, "thumbnail", "game.png")
	if err := fetchThumbnail(server.URL+"/ok", filename); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filename); string(data) != "half and half" {
		t.Errorf("downloaded %q", data)
	}

	// a download that stalls half way ends, and leaves nothing behind
	stalled := filepath.Join(dir, "thumbnail", "stalled.png")
	if err := fetchThumbnail(server.URL+"/stall", stalled); err == nil {
		t.Error("no error from a stalled download")
	}
	if files, _ := os.ReadDir(filepath.Dir(stalled)); len(files) != 1 {
		t.Errorf("%d files left, want only game.png", len(files))
	}
}
