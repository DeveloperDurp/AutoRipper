package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
)

type stubDrive struct{}

func (stubDrive) Detect(_ context.Context, _ string) (model.DriveProps, error) {
	return model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", FSLabel: "INTERSTELLAR", IsBluRay: true, HasMedia: true}, nil
}
func (stubDrive) CheckBusy(_ string) error { return nil }
func (stubDrive) RefreshAfterEvent(_ context.Context, _, _, _ string) (*model.DriveProps, error) {
	return nil, nil
}
func (stubDrive) Eject(_ context.Context, _ string) error { return nil }

type stubMKV struct{}

func (stubMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{
		Label:  "Interstellar",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 3, Seconds: 10143, Source: "00100.mpls", Size: 40000000000}},
	}, nil
}
func (stubMKV) ExtractMKV(_ context.Context, _ string, _ int, staging string, _ makemkv.ProgressFunc) (string, error) {
	_ = os.WriteFile(filepath.Join(staging, "t.mkv"), []byte("ok"), 0o644)
	return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
}

type stubCat struct{}

func (stubCat) Lookup(_ context.Context, _ string, _ bool) ([]catalog.MediaNode, string, error) {
	return []catalog.MediaNode{{
		Title: "Interstellar",
		Year:  2014,
		Releases: []catalog.ReleaseNode{{
			Discs: []catalog.DiscNode{{
				Titles: []catalog.EntryNode{{
					SourceFile: "00100.mpls", Duration: "2:49:03", Size: 40000000000,
					Item: &catalog.ItemNode{Type: "MainMovie", Title: "Interstellar"},
				}},
			}},
		}},
	}}, "live", nil
}

type stubVerifier struct{}

func (stubVerifier) Verify(_ context.Context, _ string, _ model.Title) error { return nil }

func TestWebUIAndAPI(t *testing.T) {
	svc := service.New(service.Config{Version: "v0.1.5", OutputDir: t.TempDir()}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	srv := NewServer(svc)

	// 0. Healthcheck endpoint returns 200 OK with version.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) || !strings.Contains(rec.Body.String(), `"v0.1.5"`) {
		t.Fatalf("unexpected GET /healthz: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 1. HTML index page serves embedded UI with version badge, chapter display, and episode sequence picker.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil))
	htmlBody := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(htmlBody, "AutoRipper") || !strings.Contains(htmlBody, `id="appVersion"`) || !strings.Contains(htmlBody, ">v0.1.5<") || !strings.Contains(htmlBody, `id="seqBar"`) || !strings.Contains(htmlBody, " ch`") {
		t.Fatalf("unexpected GET /: code=%d missing expected UI controls or version", rec.Code)
	}

	// 2. GET /api/state returns Interstellar suggestion and version.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state code=%d", rec.Code)
	}
	var st model.AppState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if st.Version != "v0.1.5" {
		t.Fatalf("expected state version v0.1.5, got %q", st.Version)
	}
	if st.Scan == nil || len(st.Scan.Suggestions) != 1 || st.Scan.Suggestions[0].PlexPath != "Interstellar/Interstellar.mkv" {
		t.Fatalf("unexpected state suggestions: %+v", st.Scan)
	}

	// 3. POST /api/preview-path validates Plex path formatting.
	body := bytes.NewBufferString(`{"kind":"Episode","media":"The Office","season":"5","episode":"6","episodeTitle":"Customer Survey"}`)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/preview-path", body)
	req.Header.Set(RequestHeader, "1")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The Office - S05e06 - Customer Survey.mkv") {
		t.Fatalf("unexpected preview-path response: %d %s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/extract rejects empty selection cleanly.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/extract", bytes.NewBufferString(`{"items":[]}`))
	req.Header.Set(RequestHeader, "1")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty extract, got %d", rec.Code)
	}
}

func TestCSRFProtectionRejectsCrossOriginAndDNSRebinding(t *testing.T) {
	svc := service.New(service.Config{OutputDir: t.TempDir()}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
	defer svc.Shutdown()
	srv := NewServer(svc, "ripper.durp.info")

	for _, path := range []string{"/api/scan", "/api/eject", "/api/cancel", "/api/extract", "/api/lookup"} {
		// Missing custom header must be rejected with 403.
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, bytes.NewBufferString(`{}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s without %s: got %d, want 403", path, RequestHeader, rec.Code)
		}

		// Cross-site Sec-Fetch-Site must be rejected with 403 even with header.
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, bytes.NewBufferString(`{}`))
		req.Header.Set(RequestHeader, "1")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s cross-site: got %d, want 403", path, rec.Code)
		}

		// Mismatched Origin must be rejected with 403.
		req = httptest.NewRequest(http.MethodPost, "http://ripper.durp.info:8080"+path, bytes.NewBufferString(`{}`))
		req.Header.Set(RequestHeader, "1")
		req.Header.Set("Origin", "https://evil.example")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s cross-origin: got %d, want 403", path, rec.Code)
		}

		// DNS rebinding: Origin matches untrusted Host + same-origin Sec-Fetch-Site + custom header -> still 403!
		req = httptest.NewRequest(http.MethodPost, "http://evil.example:8080"+path, bytes.NewBufferString(`{}`))
		req.Header.Set(RequestHeader, "1")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "http://evil.example:8080")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s DNS rebinding: got %d, want 403", path, rec.Code)
		}
	}

	// DNS rebinding against GET /api/state is also rejected with 403.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://evil.example:8080/api/state", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/state with untrusted Host: got %d, want 403", rec.Code)
	}

	// Configured allowed Host with matching Origin succeeds.
	req := httptest.NewRequest(http.MethodPost, "http://ripper.durp.info:8080/api/cancel", nil)
	req.Header.Set(RequestHeader, "1")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "http://ripper.durp.info:8080")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/cancel with allowlisted Host: got %d, want 200", rec.Code)
	}
}

type blockingMKV struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingMKV) Info(ctx context.Context, _ string) (makemkv.InfoResult, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
		return makemkv.InfoResult{}, ctx.Err()
	}
	return makemkv.InfoResult{
		Label:  "Interstellar",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 3, Seconds: 10143, Source: "00100.mpls", Size: 40000000000}},
	}, nil
}

func (b *blockingMKV) ExtractMKV(_ context.Context, _ string, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
	return "", nil
}

func TestHandleScanSurvivesRequestCancelAndRejectsConcurrent(t *testing.T) {
	mk := &blockingMKV{started: make(chan struct{}), release: make(chan struct{})}
	svc := service.New(service.Config{OutputDir: t.TempDir()}, stubDrive{}, mk, stubCat{}, stubVerifier{})
	defer svc.Shutdown()
	srv := NewServer(svc)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/scan", bytes.NewBufferString(`{}`)).WithContext(reqCtx)
	req.Header.Set(RequestHeader, "1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", rec.Code)
	}
	// Simulate net/http canceling the request context immediately after ServeHTTP returns.
	cancelReq()

	<-mk.started
	// A second scan while scanning must be rejected with 409 Conflict.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/scan", bytes.NewBufferString(`{}`))
	req2.Header.Set(RequestHeader, "1")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict during active scan, got %d", rec2.Code)
	}

	close(mk.release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.State()
		if st.Phase == "ready" {
			return
		}
		if st.Phase == "error" {
			t.Fatalf("scan failed after request context canceled: %s", st.Message)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for scan to reach ready, phase=%s", svc.State().Phase)
}

func TestWebUIVersionEscapingAndDefault(t *testing.T) {
	t.Run("escapes HTML in version string", func(t *testing.T) {
		svc := service.New(service.Config{Version: `v1.0"><script>alert(1)</script>`, OutputDir: t.TempDir()}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
		defer svc.Shutdown()
		srv := NewServer(svc)

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / code=%d", rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "<script>alert(1)</script>") {
			t.Fatalf("version string was not HTML-escaped in index page")
		}
		if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("expected escaped version string in index page")
		}
	})

	t.Run("defaults to non-empty version when unset", func(t *testing.T) {
		svc := service.New(service.Config{OutputDir: t.TempDir()}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
		defer svc.Shutdown()
		if svc.Version() == "" || svc.State().Version == "" {
			t.Fatalf("expected non-empty default version, got Version()=%q State().Version=%q", svc.Version(), svc.State().Version)
		}
	})
}

func TestBonusPreviewChecksEditedDestination(t *testing.T) {
	out := t.TempDir()
	svc := service.New(service.Config{OutputDir: out}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
	defer svc.Shutdown()
	srv := NewServer(svc)
	dir := filepath.Join(out, "New Name", "Deleted Scenes")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Opening.mkv"), []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Original", "New Name"} {
		body, _ := json.Marshal(model.ExtractItem{Kind: "DeletedScene", Media: name, EpisodeTitle: "Opening"})
		req := httptest.NewRequest(http.MethodPost, "http://localhost/api/preview-path", bytes.NewReader(body))
		req.Header.Set(RequestHeader, "1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var preview struct {
			Path   string
			Exists bool
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &preview) != nil ||
			preview.Path != name+"/Deleted Scenes/Opening.mkv" || preview.Exists != (name == "New Name") {
			t.Fatalf("preview for %q: %d %s", name, rec.Code, rec.Body)
		}
	}
}
