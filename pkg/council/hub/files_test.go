package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func newTestFileClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("tbk1.demo.scout.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(srv.URL, keyFile, "0.7.0", srv.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, srv
}

func TestDownloadFileAndUploadArtifact(t *testing.T) {
	wantPayload := []byte("col1,col2\n1,2\n")
	c, _ := newTestFileClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/council/turns/trn_1/files/fil_1":
			if got := r.Header.Get(HeaderClaim); got != "clm_1" {
				t.Errorf("claim header = %q, want clm_1", got)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(wantPayload)
		case r.Method == http.MethodPost && r.URL.Path == "/council/turns/trn_1/files":
			if got := r.Header.Get(HeaderClaim); got != "clm_1" {
				t.Errorf("claim header = %q, want clm_1", got)
			}
			if got := r.Header.Get(HeaderFileName); got != "result.csv" {
				t.Errorf("file name header = %q, want result.csv", got)
			}
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, wantPayload) {
				t.Errorf("upload body = %q, want %q", body, wantPayload)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file": UploadedFile{ID: "fil_out", Name: "result.csv", Size: int64(len(body)), SHA256: "deadbeef"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	got, err := c.DownloadFile(context.Background(), "trn_1", "clm_1", "fil_1")
	if err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if !bytes.Equal(got, wantPayload) {
		t.Fatalf("DownloadFile = %q, want %q", got, wantPayload)
	}

	uploaded, err := c.UploadArtifact(context.Background(), "trn_1", "clm_1", "result.csv", wantPayload)
	if err != nil {
		t.Fatalf("UploadArtifact: %v", err)
	}
	if uploaded.ID != "fil_out" || uploaded.Name != "result.csv" {
		t.Fatalf("UploadArtifact = %+v", uploaded)
	}
}

func TestDownloadFileRejectsOversizedResponse(t *testing.T) {
	c, _ := newTestFileClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte{'x'}, MaxFileBytes+2))
	})
	if _, err := c.DownloadFile(context.Background(), "trn_1", "clm_1", "fil_1"); err == nil {
		t.Fatal("expected error for oversized download")
	}
}

func TestWorkTurnDecodesFiles(t *testing.T) {
	raw := []byte(`{"id":"trn_1","claimId":"clm_1","threadId":"thr_1","index":1,"kind":"ask","prompt":"hi","files":[{"id":"fil_1","name":"a.txt","size":5,"sha256":"0000"}]}`)
	var w WorkTurn
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(w.Files) != 1 || w.Files[0].ID != "fil_1" || w.Files[0].Name != "a.txt" || w.Files[0].Size != 5 {
		t.Fatalf("Files = %+v", w.Files)
	}
}
