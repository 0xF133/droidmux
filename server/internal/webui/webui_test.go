package webui

import (
	"io"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestHandlerServesEmbeddedUI(t *testing.T) {
	srv := httptest.NewServer(Handler())
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET / error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), `id="app"`) {
		t.Errorf("index body missing #app mount: %s", body)
	}

	asset := regexp.MustCompile(`/assets/[^"']+\.js`).FindString(string(body))
	if asset == "" {
		t.Fatalf("no JS asset referenced in index: %s", body)
	}
	assetResp, err := srv.Client().Get(srv.URL + asset)
	if err != nil {
		t.Fatalf("GET %s error = %v", asset, err)
	}
	assetResp.Body.Close()
	if assetResp.StatusCode != 200 {
		t.Errorf("GET %s status = %d", asset, assetResp.StatusCode)
	}

	missing, err := srv.Client().Get(srv.URL + "/does-not-exist")
	if err != nil {
		t.Fatalf("GET missing error = %v", err)
	}
	missing.Body.Close()
	if missing.StatusCode != 404 {
		t.Errorf("GET missing status = %d, want 404", missing.StatusCode)
	}
}
