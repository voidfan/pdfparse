package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"mineru/server/internal/pipeline"
	"mineru/server/internal/result"
)

type fakeParser struct {
	delay  time.Duration
	fail   bool
	images []result.Image
}

func (f *fakeParser) Parse(ctx context.Context, filename string, data []byte, opts pipeline.ParseOptions) (*result.Document, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.fail {
		return nil, &pipeline.ParseError{Code: "internal", Message: "boom"}
	}
	md := "# heading\n\n" + filename
	return &result.Document{
		Meta:         result.Meta{Filename: filename, Pages: 1, DurationMS: 1},
		FullMarkdown: md,
		Images:       f.images,
		Pages: []result.Page{{
			Index: 0, Width: 100, Height: 100, Markdown: md,
			Blocks: []result.Block{{Type: "text", Markdown: md, BBox: json.RawMessage(`[0,0,1,1]`)}},
		}},
	}, nil
}

func newTestServer(t *testing.T, parser Parser) *Server {
	t.Helper()
	srv, err := New(Options{
		Pipeline:          parser,
		StoreRoot:         t.TempDir(),
		MaxConcurrentJobs: 2,
		Retention:         time.Hour,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthModelsTiers(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})

	rec := doJSON(t, srv, http.MethodGet, "/v1/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	var health healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health.Status != "ok" || health.Version != Version {
		t.Fatalf("unexpected health: %+v", health)
	}
	if !containsString(health.Features.Sources, "file_id") {
		t.Fatalf("sources = %v", health.Features.Sources)
	}
	if !containsString(health.Features.OutputFormats, "zip") {
		t.Fatalf("output formats = %v", health.Features.OutputFormats)
	}

	rec = doJSON(t, srv, http.MethodGet, "/v1/models", nil)
	var models modelListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatal(err)
	}
	if len(models.Data) != 1 || models.Data[0].ID != "mineru-"+Version {
		t.Fatalf("models = %+v", models)
	}

	rec = doJSON(t, srv, http.MethodGet, "/v1/models/"+models.Data[0].ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get model status = %d", rec.Code)
	}
	rec = doJSON(t, srv, http.MethodGet, "/v1/models/nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model status = %d", rec.Code)
	}
	var env errorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code == nil || *env.Error.Code != "model_not_found" {
		t.Fatalf("error = %+v", env.Error)
	}

	rec = doJSON(t, srv, http.MethodGet, "/v1/tiers", nil)
	var tiersResp tierListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &tiersResp); err != nil {
		t.Fatal(err)
	}
	if len(tiersResp.Data) != 1 || tiersResp.Data[0].ID != "standard" {
		t.Fatalf("tiers = %+v", tiersResp)
	}
}

func TestJSONJobFlow(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	body := map[string]any{
		"files": []any{map[string]any{
			"source":     map[string]any{"type": "inline", "name": "a.png", "data": "aGVsbG8="},
			"page_range": "1",
		}},
		"output_formats": []string{"markdown", "middle_json", "structured_content"},
	}
	rec := doJSON(t, srv, http.MethodPost, "/v1/parse/jobs", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create job status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created jobAsyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.JobID == "" || created.Status != jobQueued {
		t.Fatalf("created = %+v", created)
	}
	if created.Links.Self != "/parse/jobs/"+created.JobID {
		t.Fatalf("links = %+v", created.Links)
	}

	var job jobAsyncResponse
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec = doJSON(t, srv, http.MethodGet, "/v1/parse/jobs/"+created.JobID, nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if isTerminal(job.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish: %+v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Status != jobCompleted {
		t.Fatalf("job status = %s files=%+v", job.Status, job.Files)
	}
	f := job.Files[0]
	if f.Status != fileCompleted || f.OutputFiles == nil || f.OutputFiles.Markdown == nil {
		t.Fatalf("file = %+v", f)
	}
	if f.PageRange != "1" {
		t.Fatalf("page_range = %q", f.PageRange)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/files/"+f.OutputFiles.Markdown.FileID+"/content", nil)
	content := httptest.NewRecorder()
	srv.ServeHTTP(content, req)
	if content.Code != http.StatusOK || !strings.Contains(content.Body.String(), "a.png") {
		t.Fatalf("content status=%d body=%q", content.Code, content.Body.String())
	}
}

func TestTasksMultipartJSONResult(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	body, contentType := multipartBody(t, testFile{"a.pdf", []byte("%PDF-fake")})
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks?output_formats=markdown&output_formats=middle_json&page_range=1", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("task create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var task taskStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if task.TaskID == "" || task.StatusURL != "/tasks/"+task.TaskID {
		t.Fatalf("task = %+v", task)
	}
	if task.Files[0].FileID == nil {
		t.Fatalf("uploaded file should have file_id: %+v", task.Files[0])
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		rec = doJSON(t, srv, http.MethodGet, "/v1/tasks/"+task.TaskID+"/result", nil)
		if rec.Code == http.StatusOK {
			break
		}
		if rec.Code != http.StatusAccepted {
			t.Fatalf("result status = %d body=%s", rec.Code, rec.Body.String())
		}
		if time.Now().After(deadline) {
			t.Fatal("task did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var result taskResultResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.TaskID != task.TaskID || len(result.Files) != 1 {
		t.Fatalf("result = %+v", result)
	}
	md, _ := result.Files[0].Content["markdown"].(string)
	if !strings.Contains(md, "a.pdf") {
		t.Fatalf("markdown = %q", md)
	}
	if _, ok := result.Files[0].Content["middle_json"].(map[string]any); !ok {
		t.Fatalf("middle_json = %#v", result.Files[0].Content["middle_json"])
	}
}

func TestSyncFileParseZip(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	body, contentType := multipartBody(t,
		testFile{"one.pdf", []byte("%PDF-one")},
		testFile{"two.pdf", []byte("%PDF-two")})
	req := httptest.NewRequest(http.MethodPost, "/v1/file_parse?response_format=zip&output_formats=markdown", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("file_parse status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("content-type = %q", ct)
	}
	if rec.Header().Get("X-MinerU-Task-Id") == "" {
		t.Fatal("missing task id header")
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"manifest.json", "0001/middle_json.json", "0002/middle_json.json"} {
		if !names[want] {
			t.Fatalf("zip missing %q: %v", want, names)
		}
	}
}

func TestUploadLifecycle(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	payload := []byte("%PDF-upload")
	rec := doJSON(t, srv, http.MethodPost, "/v1/uploads", map[string]any{
		"filename": "u.pdf", "bytes": len(payload), "mime_type": "application/pdf",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create upload = %d %s", rec.Code, rec.Body.String())
	}
	var up uploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	if up.Status != uploadPending || up.UploadURL == nil || up.UploadMethod == nil {
		t.Fatalf("upload = %+v", up)
	}

	req := httptest.NewRequest(http.MethodPut, "/v1/uploads/"+up.ID+"/content", bytes.NewReader(payload))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put content = %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(t, srv, http.MethodPost, "/v1/uploads/"+up.ID+"/complete", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	var done uploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil {
		t.Fatal(err)
	}
	if done.Status != uploadCompleted || done.File == nil {
		t.Fatalf("completed upload = %+v", done)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/files/"+done.File.ID+"/content", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("source download status = %d", rec.Code)
	}
}

func TestRequestValidation(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})

	rec := doJSON(t, srv, http.MethodPost, "/v1/parse/jobs?tier=flash", map[string]any{
		"files": []any{map[string]any{"source": map[string]any{"type": "inline", "name": "a.png", "data": "aGk="}}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("query on JSON status = %d", rec.Code)
	}

	rec = doJSON(t, srv, http.MethodPost, "/v1/parse/jobs", map[string]any{
		"files": []any{map[string]any{
			"source":     map[string]any{"type": "inline", "name": "a.png", "data": "aGk="},
			"page_range": "0-2",
		}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid page range status = %d body=%s", rec.Code, rec.Body.String())
	}
	var env errorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Param == nil || *env.Error.Param != "files.0.page_range" {
		t.Fatalf("param = %v", env.Error.Param)
	}

	rec = doJSON(t, srv, http.MethodPost, "/v1/parse/jobs", map[string]any{
		"files":          []any{map[string]any{"source": map[string]any{"type": "inline", "name": "a.png", "data": "aGk="}}},
		"output_formats": []string{"html"},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("html format status = %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/parse/jobs", strings.NewReader("data"))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw without filename status = %d", rec.Code)
	}

	rec = doJSON(t, srv, http.MethodGet, "/v1/parse/jobs/job_missing", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown job status = %d", rec.Code)
	}
}

func TestCancelTask(t *testing.T) {
	srv := newTestServer(t, &fakeParser{delay: 500 * time.Millisecond})
	body, contentType := multipartBody(t, testFile{"slow.pdf", []byte("%PDF-slow")})
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var task taskStatusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &task)

	rec = doJSON(t, srv, http.MethodDelete, "/v1/tasks/"+task.TaskID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
	}
	var snap taskStatusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &snap)
	if snap.Status != jobCanceled {
		t.Fatalf("status = %q", snap.Status)
	}
	rec = doJSON(t, srv, http.MethodDelete, "/v1/tasks/"+task.TaskID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second cancel = %d", rec.Code)
	}
	rec = doJSON(t, srv, http.MethodGet, "/v1/tasks/"+task.TaskID+"/result", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("canceled result = %d", rec.Code)
	}
}

type testFile struct {
	name string
	data []byte
}

func multipartBody(t *testing.T, files ...testFile) (io.Reader, string) {
	t.Helper()
	return multipartFormBody(t, nil, files...)
}

// multipartFormBody builds a multipart request with scalar form fields (fields first, files last).
func multipartFormBody(t *testing.T, fields map[string]string, files ...testFile) (io.Reader, string) {
	t.Helper()
	buf := new(bytes.Buffer)
	mw := multipart.NewWriter(buf)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := mw.WriteField(k, fields[k]); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		w, err := mw.CreateFormFile("files", f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf, mw.FormDataContentType()
}

func TestBuildDocumentZipIncludesImages(t *testing.T) {
	images := []result.Image{
		{Name: "a.jpg", Data: []byte("img-a")},
		{Name: "a.jpg", Data: []byte("img-a")}, // duplicate names are written only once
	}
	data, err := buildDocumentZip("![](images/a.jpg)", nil, nil, images)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"full.md", "images/a.jpg"} {
		if !names[want] {
			t.Fatalf("zip missing %q: %v", want, names)
		}
	}
	if len(zr.File) != 4 {
		t.Fatalf("zip entries = %d, want 4: %v", len(zr.File), names)
	}
}

func TestTaskFailureSurfacesTopLevelError(t *testing.T) {
	srv := newTestServer(t, &fakeParser{fail: true})
	body, contentType := multipartBody(t, testFile{"bad.pdf", []byte("%PDF-bad")})
	req := httptest.NewRequest(http.MethodPost, "/tasks", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created taskStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var snap taskStatusResponse
	for time.Now().Before(deadline) {
		rec = doJSON(t, srv, http.MethodGet, "/tasks/"+created.TaskID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
		}
		snap = taskStatusResponse{}
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		if isTerminal(snap.Status) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snap.Status != jobFailed {
		t.Fatalf("status = %q, want failed", snap.Status)
	}
	if snap.Error == nil {
		t.Fatalf("top-level error is nil: %+v", snap)
	}
	if snap.Error.Code == nil || *snap.Error.Code != "parse_failed" ||
		!strings.Contains(snap.Error.Message, "bad.pdf") ||
		!strings.Contains(snap.Error.Message, "boom") {
		t.Fatalf("error = %+v", snap.Error)
	}
}

func TestLegacyFileParse(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	body, contentType := multipartFormBody(t, map[string]string{
		"return_md":          "true",
		"return_middle_json": "true",
		"lang_list":          "ch",
		"backend":            "vlm-llama-cpp",
	},
		testFile{"a.pdf", []byte("%PDF-a")},
		testFile{"dir/b.pdf", []byte("%PDF-b")})
	req := httptest.NewRequest(http.MethodPost, "/file_parse", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("file_parse status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp legacyParseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != jobCompleted || resp.Backend != "vlm-llama-cpp" {
		t.Fatalf("envelope = %+v", resp)
	}
	if len(resp.FileNames) != 2 || resp.FileNames[0] != "a" || resp.FileNames[1] != "b" {
		t.Fatalf("file_names = %v", resp.FileNames)
	}
	if resp.Error != nil {
		t.Fatalf("error = %+v", resp.Error)
	}
	for _, stem := range []string{"a", "b"} {
		entry, ok := resp.Results[stem]
		if !ok || entry.MDContent == nil || !strings.Contains(*entry.MDContent, "# heading") {
			t.Fatalf("results[%q] = %+v", stem, entry)
		}
		if entry.MiddleJSON == nil {
			t.Fatalf("results[%q].middle_json missing", stem)
		}
	}
	if !strings.HasPrefix(resp.StatusURL, "http://example.com/tasks/") ||
		!strings.HasSuffix(resp.ResultURL, "/result") {
		t.Fatalf("urls = %q %q", resp.StatusURL, resp.ResultURL)
	}
	timeRe := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{6}\+00:00$`)
	if !timeRe.MatchString(resp.CreatedAt) {
		t.Fatalf("created_at = %q", resp.CreatedAt)
	}
	if resp.StartedAt == nil || resp.CompletedAt == nil {
		t.Fatalf("timestamps = %+v", resp)
	}
}

func TestLegacyFileParseFailureSurfacesError(t *testing.T) {
	srv := newTestServer(t, &fakeParser{fail: true})
	body, contentType := multipartFormBody(t, map[string]string{"return_md": "true"},
		testFile{"bad.pdf", []byte("%PDF-bad")})
	req := httptest.NewRequest(http.MethodPost, "/file_parse", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp legacyParseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != jobFailed || resp.Error == nil {
		t.Fatalf("envelope = %+v", resp)
	}
	if !strings.Contains(resp.Error.Message, "bad.pdf") || !strings.Contains(resp.Error.Message, "boom") {
		t.Fatalf("error = %+v", resp.Error)
	}
}

func TestLegacyFileParseReturnsImages(t *testing.T) {
	img := []byte{0xff, 0xd8, 0xff, 0xd9}
	srv := newTestServer(t, &fakeParser{images: []result.Image{{Name: "img1.jpg", Data: img}}})
	body, contentType := multipartFormBody(t, map[string]string{
		"return_md":           "true",
		"return_images":       "true",
		"return_content_list": "true",
		"return_model_output": "true",
	}, testFile{"a.pdf", []byte("%PDF")})
	req := httptest.NewRequest(http.MethodPost, "/file_parse", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp legacyParseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	entry, ok := resp.Results["a"]
	if !ok {
		t.Fatalf("results = %+v", resp.Results)
	}
	if got, want := entry.Images["img1.jpg"], base64.StdEncoding.EncodeToString(img); got != want {
		t.Fatalf("images[img1.jpg] = %q, want %q", got, want)
	}
	if entry.MDContent == nil || *entry.MDContent == "" {
		t.Fatalf("md_content missing: %+v", entry)
	}
	if entry.MiddleJSON != nil {
		t.Fatalf("middle_json should stay omitted when not requested: %+v", entry)
	}
}

func TestLegacyFileParseValidation(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	cases := []map[string]string{
		{"return_images": "maybe"},
		{"start_page_id": "3", "end_page_id": "1"},
		{"start_page_id": "-1"},
		{"return_md": "maybe"},
	}
	for _, fields := range cases {
		body, contentType := multipartFormBody(t, fields, testFile{"a.pdf", []byte("%PDF")})
		req := httptest.NewRequest(http.MethodPost, "/file_parse", body)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("fields %v: status = %d body=%s", fields, rec.Code, rec.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/file_parse", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("json status = %d", rec.Code)
	}
}

func TestLegacyPageRange(t *testing.T) {
	cases := []struct {
		start, end, max int
		want            string
	}{
		{0, 99999, 99999, ""},
		{2, 99999, 99999, "3-"},
		{0, 0, 99999, "1-1"},
		{1, 3, 99999, "2-4"},
	}
	for _, c := range cases {
		got, err := legacyPageRange(c.start, c.end, c.max)
		if err != nil {
			t.Fatalf("%d-%d: %v", c.start, c.end, err)
		}
		if got != c.want {
			t.Errorf("%d-%d = %q, want %q", c.start, c.end, got, c.want)
		}
	}
}

func TestUnversionedRoutes(t *testing.T) {
	srv := newTestServer(t, &fakeParser{})
	rec := doJSON(t, srv, http.MethodGet, "/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	rec = doJSON(t, srv, http.MethodGet, "/v1/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("v1 health status = %d", rec.Code)
	}
}
