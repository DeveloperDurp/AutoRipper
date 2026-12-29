package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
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
func (stubMKV) ExtractMKV(context.Context, string, int, string, makemkv.ProgressFunc) (string, error) {
	panic("unexpected extraction")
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

func testService(t *testing.T, version string, mk makemkv.Runner) *service.Service {
	t.Helper()
	svc := service.New(service.Config{Version: version, OutputDir: t.TempDir()}, stubDrive{}, mk, stubCat{}, nil)
	t.Cleanup(func() {
		if err := svc.ShutdownContext(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return svc
}

func postRequest(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, strings.NewReader(body))
	req.Header.Set("X-AutoRipper-Request", "1")
	return req
}

func checkJSON(t *testing.T, rec *httptest.ResponseRecorder, status int, want map[string]string) {
	t.Helper()
	var got map[string]string
	if rec.Code != status || rec.Result().Header.Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !maps.Equal(got, want) {
		t.Fatalf("got %d %v %s, want %d JSON %v", rec.Code, rec.Header(), rec.Body, status, want)
	}
}

func indexWithVersion(t *testing.T, srv *Server, want string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil))
	body := rec.Body.String()
	_, badge, _ := strings.Cut(body, `id="appVersion"`)
	_, badge, _ = strings.Cut(badge, ">")
	version, _, ok := strings.Cut(badge, "</span>")
	if rec.Code != http.StatusOK || !ok || html.UnescapeString(version) != want {
		t.Fatalf("GET / code=%d version badge=%q, want %q", rec.Code, version, want)
	}
	return body
}

func TestWebUIAndAPI(t *testing.T) {
	svc := testService(t, "v0.1.5", stubMKV{})
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	srv := NewServer(svc)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://evil.example/healthz", nil))
	checkJSON(t, rec, http.StatusOK, map[string]string{"status": "ok", "version": "v0.1.5"})

	htmlBody := indexWithVersion(t, srv, "v0.1.5")
	if !strings.Contains(htmlBody, "AutoRipper") || !strings.Contains(htmlBody, `id="seqBar"`) || !strings.Contains(htmlBody, " ch`") {
		t.Fatal("missing brand, sequence picker or chapter formatting in index source")
	}
	if strings.Count(htmlBody, `"X-AutoRipper-Request": "1"`) != 2 {
		t.Fatal("expected request header in index source for POST with and without a body")
	}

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
	if st.Scan == nil || st.Scan.ScanID == "" || len(st.Scan.Suggestions) != 1 || st.Scan.Suggestions[0].PlexPath != "Interstellar/Interstellar.mkv" {
		t.Fatalf("unexpected state suggestions: %+v", st.Scan)
	}

	req := postRequest("/api/preview-path", `{"kind":"Episode","media":"The Office","season":"5","episode":"6","episodeTitle":"Customer Survey"}`)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	checkJSON(t, rec, http.StatusOK, map[string]string{"path": "The Office/Season 05/The Office - S05e06 - Customer Survey.mkv"})

	req = postRequest("/api/extract", fmt.Sprintf(`{"scanId":%q,"items":[]}`, st.Scan.ScanID))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	checkJSON(t, rec, http.StatusBadRequest, map[string]string{"error": "no titles selected for extraction"})
}

func TestJSONBody(t *testing.T) {
	svc := testService(t, "", stubMKV{})
	srv := NewServer(svc)
	for _, tc := range []struct{ path, body string }{
		{"/api/scan", "{} garbage"},
		{"/api/scan", "{}{}"},
		{"/api/scan", "{}" + strings.Repeat(" ", maxJSONBodyBytes)},
		{"/api/lookup", "{} null"},
		{"/api/extract", "{} ["},
		{"/api/preview-path", ""},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, postRequest(tc.path, tc.body))
		checkJSON(t, rec, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
	}
	if st := svc.State(); st.Phase != "idle" {
		t.Fatalf("rejected JSON started a scan: %s", st.Phase)
	}
	rec := httptest.NewRecorder()
	req := postRequest("/api/preview-path", "{} \r\n\t")
	req.Body = io.NopCloser(iotest.OneByteReader(req.Body))
	srv.ServeHTTP(rec, req)
	checkJSON(t, rec, http.StatusOK, map[string]string{"error": "empty or invalid media name"})
}

func TestCSRFProtectionRejectsCrossOriginAndDNSRebinding(t *testing.T) {
	svc := testService(t, "", stubMKV{})
	srv := NewServer(svc, "ripper.durp.info")

	for _, path := range []string{"/api/scan", "/api/preview-path", "/api/eject", "/api/cancel", "/api/extract", "/api/lookup"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+path, bytes.NewBufferString(`{}`)))
		checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "missing required " + requestHeader + " header"})

		req := postRequest(path, "{}")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "cross-site request rejected"})

		req = httptest.NewRequest(http.MethodPost, "http://ripper.durp.info:8080"+path, bytes.NewBufferString(`{}`))
		req.Header.Set(requestHeader, "1")
		req.Header.Set("Origin", "https://evil.example")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})

		// DNS rebinding: Origin matches untrusted Host + same-origin Sec-Fetch-Site + custom header -> still 403!
		req = httptest.NewRequest(http.MethodPost, "http://evil.example:8080"+path, bytes.NewBufferString(`{}`))
		req.Header.Set(requestHeader, "1")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", "http://evil.example:8080")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "untrusted Host header"})
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://evil.example/api/cancel", nil))
	checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "untrusted Host header"})

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://evil.example:8080/api/state", nil))
	checkJSON(t, rec, http.StatusForbidden, map[string]string{"error": "untrusted Host header"})

	req := httptest.NewRequest(http.MethodPost, "http://ripper.durp.info:8080/api/cancel", nil)
	req.Header.Set(requestHeader, "1")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "http://ripper.durp.info:8080")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/cancel with allowlisted Host: got %d, want 200", rec.Code)
	}
}

type blockingMKV struct {
	stubMKV
	started chan struct{}
	release chan struct{}
}

func (b *blockingMKV) Info(ctx context.Context, device string) (makemkv.InfoResult, error) {
	close(b.started)
	select {
	case <-b.release:
		return b.stubMKV.Info(ctx, device)
	case <-ctx.Done():
		return makemkv.InfoResult{}, ctx.Err()
	}
}

func TestHandleScanSurvivesRequestCancelAndRejectsConcurrent(t *testing.T) {
	mk := &blockingMKV{started: make(chan struct{}), release: make(chan struct{})}
	svc := testService(t, "", mk)
	srv := NewServer(svc)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req := postRequest("/api/scan", "").WithContext(reqCtx)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", rec.Code)
	}
	// Simulate net/http canceling the request context immediately after ServeHTTP returns.
	cancelReq()

	select {
	case <-mk.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scan to start")
	}

	req2 := postRequest("/api/scan", "{}")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict during active scan, got %d", rec2.Code)
	}

	close(mk.release)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.WaitWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	if st := svc.State(); st.Phase != "ready" {
		t.Fatalf("scan after request cancellation: phase=%s message=%s", st.Phase, st.Message)
	}
}

func TestWebUIVersionEscapingAndDefault(t *testing.T) {
	t.Run("escapes HTML in version string", func(t *testing.T) {
		svc := testService(t, `v1.0"><script>alert(1)</script>`, stubMKV{})
		body := indexWithVersion(t, NewServer(svc), svc.Version())
		if strings.Contains(body, "<script>alert(1)</script>") {
			t.Fatalf("version string was not HTML-escaped in index page")
		}
		if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("expected escaped version string in index page")
		}
	})

	t.Run("defaults to non-empty version when unset", func(t *testing.T) {
		svc := testService(t, "", stubMKV{})
		if svc.Version() == "" || svc.State().Version != svc.Version() {
			t.Fatalf("expected non-empty default version, got Version()=%q State().Version=%q", svc.Version(), svc.State().Version)
		}
		indexWithVersion(t, NewServer(svc), svc.Version())
	})
}

func TestStateEncodingFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	st := model.AppState{Progress: model.ProgressState{TotalPercent: math.NaN()}}
	want := map[string]string{"error": "failed to encode response"}
	writeJSON(rec, http.StatusOK, st)
	checkJSON(t, rec, http.StatusInternalServerError, want)

	srv := NewServer(testService(t, "", stubMKV{}))
	initial := srv.svc.State()
	encoded, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	for _, started := range []bool{false, true} {
		ch := make(chan model.AppState, 2)
		if started {
			ch <- initial
		}
		ch <- st
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		rec := httptest.NewRecorder()
		srv.streamEvents(rec, httptest.NewRequestWithContext(ctx, "GET", "/api/events", nil), ch)
		if ctx.Err() != nil || len(ch) != 0 {
			t.Errorf("stream did not stop on invalid state: %v", ctx.Err())
		}
		cancel()
		if !started {
			checkJSON(t, rec, http.StatusInternalServerError, want)
		} else if !rec.Flushed || rec.Body.String() != "event: state\ndata: "+string(encoded)+"\n\n" {
			t.Fatalf("unexpected stream after encoding failure: %s", rec.Body)
		}
	}
}

type brokenStream struct {
	http.ResponseWriter
	failWrite bool
	writes    int
	flushes   int
}

func (w *brokenStream) Write(b []byte) (int, error) {
	w.writes++
	if w.failWrite {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(b)
}

func (w *brokenStream) FlushError() error {
	w.flushes++
	return io.ErrClosedPipe
}

func TestEventsStopOnDeliveryFailure(t *testing.T) {
	srv := NewServer(testService(t, "", stubMKV{}))
	for _, tc := range []struct {
		failWrite bool
		flushes   int
	}{{true, 0}, {false, 1}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		w := &brokenStream{ResponseWriter: httptest.NewRecorder(), failWrite: tc.failWrite}
		srv.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "http://localhost/api/events", nil))
		if ctx.Err() != nil || w.writes != 1 || w.flushes != tc.flushes {
			t.Errorf("failWrite=%v: writes=%d flushes=%d context=%v", tc.failWrite, w.writes, w.flushes, ctx.Err())
		}
		cancel()
	}
}

type wrappedWriter struct{ http.ResponseWriter }

func (w wrappedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestEventsRejectUnsupportedWriter(t *testing.T) {
	srv := NewServer(testService(t, "", stubMKV{}))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(wrappedWriter{struct{ http.ResponseWriter }{rec}}, httptest.NewRequest("GET", "http://localhost/api/events", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("unsupported stream: %d", rec.Code)
	}
}

func TestEventStream(t *testing.T) {
	svc := testService(t, "", stubMKV{})
	srv := NewServer(svc)
	done := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		srv.ServeHTTP(wrappedWriter{wrappedWriter{w}}, r)
	}))
	defer ts.Close()
	defer svc.BeginShutdown()
	client := ts.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Get(ts.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET /api/events: %d %v", res.StatusCode, res.Header)
	}
	reader := bufio.NewScanner(res.Body)
	readState := func() model.AppState {
		t.Helper()
		if !reader.Scan() || reader.Text() != "event: state" || !reader.Scan() {
			t.Fatalf("missing state event: %v", reader.Err())
		}
		data, ok := bytes.CutPrefix(reader.Bytes(), []byte("data: "))
		var st model.AppState
		if !ok || json.Unmarshal(data, &st) != nil || !reader.Scan() || reader.Text() != "" {
			t.Fatalf("invalid state event: %q, %v", reader.Text(), reader.Err())
		}
		return st
	}
	initial := readState()
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if next := readState(); initial.Phase != "idle" || next.Phase != "scanning" || next.Revision <= initial.Revision {
		t.Fatalf("events: %+v -> %+v", initial, next)
	}
	res.Body.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not exit on disconnect")
	}
}

func TestBonusPreviewChecksEditedDestination(t *testing.T) {
	svc := testService(t, "", stubMKV{})
	srv := NewServer(svc)
	dir := filepath.Join(svc.State().OutputDir, "New Name", "Deleted Scenes")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Opening.mkv"), []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Original", "New Name"} {
		body, _ := json.Marshal(model.ExtractItem{Kind: "DeletedScene", Media: name, EpisodeTitle: "Opening"})
		req := postRequest("/api/preview-path", string(body))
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

func TestBonusPreviewRejectsUnsafeDestinations(t *testing.T) {
	svc := testService(t, "", stubMKV{})
	srv := NewServer(svc)
	root := svc.State().OutputDir
	if err := os.MkdirAll(filepath.Join(root, "Movie", "Deleted Scenes", "Opening.mkv"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Movie/Deleted Scenes", filepath.Join(root, "Alias")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Movie", "Alias"} {
		body, _ := json.Marshal(model.ExtractItem{Kind: "DeletedScene", Media: name, EpisodeTitle: "Opening"})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, postRequest("/api/preview-path", string(body)))
		checkJSON(t, rec, http.StatusInternalServerError, map[string]string{"error": "cannot check bonus destination"})
	}
}
