package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditMiddlewareWritesJSONL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "operations.log")
	closeLog := setupAuditLog(path)
	defer func() {
		closeLog()
		opsLogMu.Lock()
		opsLog = nil
		opsLogMu.Unlock()
	}()

	h := auditMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auditDescribe(r, "test.action", "target-1")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	}))
	req := httptest.NewRequest(http.MethodPost, "/app/fun-baozai-oc/api/test", nil)
	req.Header.Set("X-Trim-Userid", "42")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := bytes.TrimSpace(data)
	if len(line) == 0 {
		t.Fatal("audit log is empty")
	}
	var e auditEntry
	if err := json.Unmarshal(line, &e); err != nil {
		t.Fatalf("invalid JSONL: %v\n%s", err, line)
	}
	if e.Action != "test.action" || e.Target != "target-1" {
		t.Fatalf("unexpected action/target: %+v", e)
	}
	if e.Status != http.StatusBadRequest || e.Result != "fail" {
		t.Fatalf("unexpected status/result: %+v", e)
	}
	if e.Actor != "42" || e.Path != "/api/test" || e.Method != http.MethodPost {
		t.Fatalf("unexpected actor/path/method: %+v", e)
	}
	if !strings.Contains(e.Detail, "bad request") {
		t.Fatalf("unexpected detail: %q", e.Detail)
	}
}
