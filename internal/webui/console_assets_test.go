package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConsoleMuxServesPWAAssetsWithoutHTMLFallback(t *testing.T) {
	vaultDir := t.TempDir()
	h := NewHandler(vaultDir)

	reqM := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4242/manifest.webmanifest", nil)
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, reqM)
	if recM.Code != http.StatusOK || !strings.Contains(recM.Header().Get("Content-Type"), "application/manifest+json") {
		t.Fatalf("expected JSON manifest on :4242, got code=%d ct=%q body=%.80s", recM.Code, recM.Header().Get("Content-Type"), recM.Body.String())
	}
	var man map[string]interface{}
	if err := json.Unmarshal(recM.Body.Bytes(), &man); err != nil || man["short_name"] != "HQ Console" {
		t.Fatalf("unexpected manifest JSON: %v (%s)", err, recM.Body.String())
	}

	for _, p := range []string{"/apple-touch-icon.png", "/icon-256.png", "/icon-512.png"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4242"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.Len() == 0 {
			t.Fatalf("expected PNG for %s, got code=%d ct=%q len=%d", p, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}
}

func TestLoadTodayJournalsStripsFilesModified(t *testing.T) {
	vaultDir := t.TempDir()
	dateDir := filepath.Join(vaultDir, "memory", "journal", time.Now().Format("2006-01-02"))
	if err := os.MkdirAll(dateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := map[string]interface{}{
		"timestamp":       time.Now().UTC().Format(time.RFC3339),
		"conversationId":  "conv-1",
		"userPrompt":      "test prompt",
		"responseSummary": "test summary",
		"transcriptPath":  "/tmp/secret.jsonl",
		"toolsUsed":       []string{"read_file"},
		"filesModified":   []string{"/tmp/a.go", "/tmp/b.go"},
	}
	raw, _ := json.Marshal(entry)
	if err := os.WriteFile(filepath.Join(dateDir, "turn-1.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	turns := loadTodayJournals(vaultDir)
	if len(turns) != 1 {
		t.Fatalf("expected 1 journal turn, got %d", len(turns))
	}
	if len(turns[0].FilesModified) != 0 || len(turns[0].ToolsUsed) != 0 || turns[0].TranscriptPath != "" {
		t.Fatalf("expected heavy journal fields stripped, got %+v", turns[0])
	}
}
