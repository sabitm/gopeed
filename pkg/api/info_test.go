package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GopeedLab/gopeed/pkg/download"
)

func TestInfoAdvertisesBrowserMediaCredentials(t *testing.T) {
	downloader := download.NewDownloader(&download.DownloaderConfig{
		StorageDir: t.TempDir(),
		TempDir:    t.TempDir(),
	})
	if err := downloader.Setup(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := downloader.Close(); err != nil {
			t.Error(err)
		}
	})
	service, err := NewService(downloader)
	if err != nil {
		t.Fatal(err)
	}
	status, body := service.JSON(http.MethodGet, "/api/v1/info", nil, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/info status = %d, body = %s", status, body)
	}
	var result struct {
		Code int `json:"code"`
		Data struct {
			BrowserMediaCredentials json.RawMessage `json:"browserMediaCredentials"`
			HLSProtocolHint         json.RawMessage `json:"hlsProtocolHint"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if result.Code != 0 || string(result.Data.BrowserMediaCredentials) != "1" || string(result.Data.HLSProtocolHint) != "1" {
		t.Fatalf("GET /api/v1/info = %s", body)
	}
}
