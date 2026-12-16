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

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
)

type stubDrive struct{}

func (stubDrive) Detect(_ context.Context, _ string) (model.DriveProps, error) {
	return model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", FSLabel: "INTERSTELLAR", IsBluRay: true, HasMedia: true}, nil
}
func (stubDrive) DriveStatus(_ string) (int, error) { return 4, nil }
func (stubDrive) DiskSeq(_ string) (string, error)  { return "1", nil }
func (stubDrive) CheckBusy(_ string) error          { return nil }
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
	svc := service.New(service.Config{OutputDir: t.TempDir()}, stubDrive{}, stubMKV{}, stubCat{}, stubVerifier{})
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	srv := NewServer(svc)

	// 0. Healthcheck endpoint returns 200 OK.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("unexpected GET /healthz: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 1. HTML index page serves embedded UI.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "AutoRipper") {
		t.Fatalf("unexpected GET /: code=%d", rec.Code)
	}

	// 2. GET /api/state returns Interstellar suggestion.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state code=%d", rec.Code)
	}
	var st model.AppState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if st.Scan == nil || len(st.Scan.Suggestions) != 1 || st.Scan.Suggestions[0].PlexPath != "Interstellar/Interstellar.mkv" {
		t.Fatalf("unexpected state suggestions: %+v", st.Scan)
	}

	// 3. POST /api/preview-path validates Plex path formatting.
	body := bytes.NewBufferString(`{"kind":"Episode","media":"The Office","season":"5","episode":"6","episodeTitle":"Customer Survey"}`)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/preview-path", body))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The Office - S05e06 - Customer Survey.mkv") {
		t.Fatalf("unexpected preview-path response: %d %s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/extract rejects empty selection cleanly.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/extract", bytes.NewBufferString(`{"items":[]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty extract, got %d", rec.Code)
	}
}
