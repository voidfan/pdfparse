package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 默认值：仅作为 api.Options 未显式配置时的兜底；生产运行时应由
// config.yaml（server/api 段）提供全部取值。
const (
	defaultRetention       = 24 * time.Hour
	defaultUploadTTL       = time.Hour
	maxUploadTTL           = 720 * time.Hour
	maxFileBytes           = 200 * 1024 * 1024
	maxInlineBytes         = 1024 * 1024
	defaultFileLimit       = 100
	maxFileLimit           = 1000
	defaultJobLimit        = 20
	maxJobLimit            = 100
	maxFilesPerJob         = 100
	defaultSyncWaitTimeout = 300 * time.Second
	defaultMaxWaitTimeout  = 3600 * time.Second
	defaultURLFetchTimeout = 60 * time.Second
)

// ErrTooLarge 表示输入超过大小上限。
var ErrTooLarge = errors.New("file exceeds maximum size")

var sha256Re = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Store 是内容寻址的 blob 存储 + 内存文件/上传元数据。
type Store struct {
	mu        sync.RWMutex
	root      string
	owned     bool
	blobs     string
	uploads   string
	retention time.Duration
	files     map[string]*fileRecord
	uploadsBy map[string]*uploadRecord

	uploadTTL        time.Duration
	maxUploadTTL     time.Duration
	maxFileBytes     int64
	defaultFileLimit int
	maxFileLimit     int
}

// storeOptions 是存储层的运行时参数（全部来自配置）。
type storeOptions struct {
	Retention        time.Duration
	UploadTTL        time.Duration
	MaxUploadTTL     time.Duration
	MaxFileBytes     int64
	DefaultFileLimit int
	MaxFileLimit     int
}

type fileRecord struct {
	ID        string
	Filename  string
	Bytes     int64
	CreatedAt int64
	Purpose   string
	SHA256    string
	ExpiresAt *int64
	JobID     string
}

type uploadRecord struct {
	ID        string
	Filename  string
	Bytes     int64
	CreatedAt int64
	ExpiresAt int64
	MimeType  string
	Purpose   string
	SHA256Sum *string
	Status    string
	FileID    string
}

// NewStore 创建存储；root 为空时使用进程级临时目录（Close 时删除）。
func NewStore(root string, opts storeOptions) (*Store, error) {
	owned := false
	if root == "" {
		dir, err := os.MkdirTemp("", "mineru-api-*")
		if err != nil {
			return nil, err
		}
		root, owned = dir, true
	}
	if opts.Retention <= 0 {
		opts.Retention = defaultRetention
	}
	if opts.UploadTTL <= 0 {
		opts.UploadTTL = defaultUploadTTL
	}
	if opts.MaxUploadTTL <= 0 {
		opts.MaxUploadTTL = maxUploadTTL
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = maxFileBytes
	}
	if opts.DefaultFileLimit <= 0 {
		opts.DefaultFileLimit = defaultFileLimit
	}
	if opts.MaxFileLimit <= 0 {
		opts.MaxFileLimit = maxFileLimit
	}
	s := &Store{
		root:             root,
		owned:            owned,
		blobs:            filepath.Join(root, "blobs"),
		uploads:          filepath.Join(root, "uploads"),
		retention:        opts.Retention,
		files:            make(map[string]*fileRecord),
		uploadsBy:        make(map[string]*uploadRecord),
		uploadTTL:        opts.UploadTTL,
		maxUploadTTL:     opts.MaxUploadTTL,
		maxFileBytes:     opts.MaxFileBytes,
		defaultFileLimit: opts.DefaultFileLimit,
		maxFileLimit:     opts.MaxFileLimit,
	}
	if err := os.MkdirAll(s.blobs, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.uploads, 0o755); err != nil {
		return nil, err
	}
	return s, nil
}

// Close 删除由 NewStore 创建的临时目录。
func (s *Store) Close() error {
	if !s.owned {
		return nil
	}
	return os.RemoveAll(s.root)
}

func randomID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return prefix + hex.EncodeToString(b[:])
}

func (s *Store) blobPath(sha string) string {
	return filepath.Join(s.blobs, sha[:2], sha[2:])
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Store) writeBlob(sha string, data []byte) error {
	p := s.blobPath(sha)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + "." + randomID("tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// moveBlob 把临时文件原子移动到内容寻址路径。
func (s *Store) moveBlob(sha, tmpPath string) error {
	p := s.blobPath(sha)
	if _, err := os.Stat(p); err == nil {
		_ = os.Remove(tmpPath)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.Rename(tmpPath, p)
}

func (s *Store) readBlob(sha string) ([]byte, error) {
	return os.ReadFile(s.blobPath(sha))
}

// ReadBlob 读取内部 blob（不经过文件视图）。
func (s *Store) ReadBlob(sha string) ([]byte, error) { return s.readBlob(sha) }

func int64Ptr(v int64) *int64 { return &v }

func (s *Store) fileObject(rec *fileRecord) fileObject {
	obj := fileObject{
		ID:        rec.ID,
		Object:    "file",
		Bytes:     rec.Bytes,
		CreatedAt: rec.CreatedAt,
		ExpiresAt: rec.ExpiresAt,
		Filename:  rec.Filename,
		Purpose:   rec.Purpose,
	}
	if rec.SHA256 != "" {
		obj.SHA256Sum = strPtr(rec.SHA256)
	}
	return obj
}

// PutSourceBytes 写入内部源 blob 并返回 sha（不创建文件视图）。
func (s *Store) PutSourceBytes(data []byte) (string, error) {
	sha := sha256Hex(data)
	return sha, s.writeBlob(sha, data)
}

// HasBlob 报告内容是否已在缓存中并返回大小。
func (s *Store) HasBlob(sha string) (int64, bool) {
	st, err := os.Stat(s.blobPath(sha))
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	return st.Size(), true
}

// AddSourceFile 为已写入的 blob 创建源文件视图。
func (s *Store) AddSourceFile(filename, sha string, size int64) fileObject {
	id := s.registerBlobFile(filename, sha, size)
	rec, _ := s.fileLookup(id)
	return s.fileObject(&rec)
}

// PutSourceStream 流式写入内部源 blob；超过 max 返回 ErrTooLarge。
func (s *Store) PutSourceStream(r io.Reader, max int64) (string, int64, error) {
	tmp, err := os.CreateTemp(s.root, "src-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, max+1))
	if err != nil {
		return "", n, err
	}
	if n > max {
		return "", n, ErrTooLarge
	}
	if err := tmp.Close(); err != nil {
		return "", n, err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if err := s.moveBlob(sha, tmpPath); err != nil {
		return "", n, err
	}
	return sha, n, nil
}

// registerSource 写入 blob 并注册为源文件（purpose=parse）。
func (s *Store) registerSource(filename string, data []byte) (string, error) {
	sha := sha256Hex(data)
	if err := s.writeBlob(sha, data); err != nil {
		return "", err
	}
	return s.registerBlobFile(filename, sha, int64(len(data))), nil
}

func (s *Store) registerBlobFile(filename, sha string, size int64) string {
	now := time.Now().Unix()
	rec := &fileRecord{
		ID:        randomID("file-"),
		Filename:  filename,
		Bytes:     size,
		CreatedAt: now,
		Purpose:   "parse",
		SHA256:    sha,
		ExpiresAt: int64Ptr(now + int64(s.retention/time.Second)),
	}
	s.mu.Lock()
	s.files[rec.ID] = rec
	s.mu.Unlock()
	return rec.ID
}

// CreateOutputFile 保存解析产物并返回 file_id 与字节数。
func (s *Store) CreateOutputFile(filename string, data []byte, jobID string) (string, int64, error) {
	sha := sha256Hex(data)
	if err := s.writeBlob(sha, data); err != nil {
		return "", 0, err
	}
	now := time.Now().Unix()
	rec := &fileRecord{
		ID:        randomID("file-"),
		Filename:  filename,
		Bytes:     int64(len(data)),
		CreatedAt: now,
		Purpose:   "parse_output",
		SHA256:    sha,
		ExpiresAt: int64Ptr(now + int64(s.retention/time.Second)),
		JobID:     jobID,
	}
	s.mu.Lock()
	s.files[rec.ID] = rec
	s.mu.Unlock()
	return rec.ID, rec.Bytes, nil
}

func (s *Store) getFileLocked(id string) (*fileRecord, bool) {
	rec, ok := s.files[id]
	if !ok {
		return nil, false
	}
	if rec.ExpiresAt != nil && *rec.ExpiresAt <= time.Now().Unix() {
		delete(s.files, id)
		return nil, false
	}
	return rec, true
}

// GetFile 返回文件对象，不存在/过期返回 404。
func (s *Store) GetFile(id string) (fileObject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.getFileLocked(id)
	if !ok {
		return fileObject{}, notFound("file_not_found", "File "+id+" not found")
	}
	return s.fileObject(rec), nil
}

// fileLookup 返回文件元数据副本（内部解析用）。
func (s *Store) fileLookup(id string) (fileRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.getFileLocked(id)
	if !ok {
		return fileRecord{}, false
	}
	return *rec, true
}

// FileBytes 返回源/产物文件的字节（内部使用，不做下载权限检查）。
func (s *Store) FileBytes(id string) ([]byte, string, error) {
	rec, ok := s.fileLookup(id)
	if !ok {
		return nil, "", notFound("file_not_found", "File "+id+" not found")
	}
	if rec.SHA256 == "" {
		return nil, "", newAPIError(http.StatusInternalServerError, "api_error", "internal_error", "File has no content", "")
	}
	data, err := s.readBlob(rec.SHA256)
	if err != nil {
		return nil, "", newAPIError(http.StatusInternalServerError, "api_error", "internal_error", "File content is missing", "")
	}
	return data, rec.Filename, nil
}

// ReadFileContent 是 GET /v1/files/{id}/content 的语义：只允许下载解析产物。
func (s *Store) ReadFileContent(id string) ([]byte, error) {
	rec, ok := s.fileLookup(id)
	if !ok {
		return nil, notFound("file_not_found", "File "+id+" not found")
	}
	if rec.Purpose != "parse_output" {
		return nil, newAPIError(http.StatusForbidden, "permission_error",
			"feature_requires_api_key", "Source files cannot be downloaded", "")
	}
	data, err := s.readBlob(rec.SHA256)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, "api_error", "internal_error", "File content is missing", "")
	}
	return data, nil
}

func (s *Store) DeleteFile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[id]; !ok {
		return notFound("file_not_found", "File "+id+" not found")
	}
	delete(s.files, id)
	return nil
}

// ListFiles 按创建时间排序并支持游标分页。
func (s *Store) ListFiles(after string, limit int, order, purpose string) fileListResponse {
	if limit <= 0 {
		limit = s.defaultFileLimit
	}
	if limit > s.maxFileLimit {
		limit = s.maxFileLimit
	}
	now := time.Now().Unix()
	s.mu.Lock()
	snapshot := make([]fileRecord, 0, len(s.files))
	for _, rec := range s.files {
		if rec.ExpiresAt != nil && *rec.ExpiresAt <= now {
			continue
		}
		if purpose != "" && rec.Purpose != purpose {
			continue
		}
		snapshot = append(snapshot, *rec)
	}
	s.mu.Unlock()

	reverse := order != "asc"
	sort.SliceStable(snapshot, func(i, j int) bool {
		if snapshot[i].CreatedAt == snapshot[j].CreatedAt {
			if reverse {
				return snapshot[i].ID > snapshot[j].ID
			}
			return snapshot[i].ID < snapshot[j].ID
		}
		if reverse {
			return snapshot[i].CreatedAt > snapshot[j].CreatedAt
		}
		return snapshot[i].CreatedAt < snapshot[j].CreatedAt
	})
	start := 0
	if after != "" {
		for i := range snapshot {
			if snapshot[i].ID == after {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(snapshot) {
		end = len(snapshot)
	}
	page := snapshot[start:end]
	resp := fileListResponse{Object: "list", Data: make([]fileObject, 0, len(page)),
		HasMore: end < len(snapshot)}
	for i := range page {
		resp.Data = append(resp.Data, s.fileObject(&page[i]))
	}
	if len(page) > 0 {
		resp.FirstID = strPtr(page[0].ID)
		resp.LastID = strPtr(page[len(page)-1].ID)
	}
	return resp
}

// ---- uploads ----

func validPurpose(p string) bool {
	switch p {
	case "parse", "parse_output", "input_image":
		return true
	}
	return false
}

// uploadResponseLocked 调用方必须持有 s.mu。
func (s *Store) uploadResponseLocked(rec *uploadRecord, baseURL string, exposeURL bool) uploadResponse {
	resp := uploadResponse{
		ID:        rec.ID,
		Object:    "upload",
		Bytes:     rec.Bytes,
		CreatedAt: rec.CreatedAt,
		ExpiresAt: rec.ExpiresAt,
		Filename:  rec.Filename,
		Purpose:   rec.Purpose,
		MimeType:  rec.MimeType,
		SHA256Sum: rec.SHA256Sum,
		Status:    rec.Status,
	}
	if exposeURL && rec.Status == uploadPending {
		url := strings.TrimRight(baseURL, "/") + "/uploads/" + rec.ID + "/content"
		resp.UploadURL = strPtr(url)
		resp.UploadMethod = strPtr("PUT")
		resp.UploadHeaders = map[string]string{"Content-Type": rec.MimeType}
	} else if rec.Status == uploadCompleted && rec.FileID != "" {
		if f, ok := s.files[rec.FileID]; ok {
			obj := s.fileObject(f)
			resp.File = &obj
		}
	}
	return resp
}

// CreateUpload 创建上传会话；命中已有 sha 时直接完成并返回 file。
func (s *Store) CreateUpload(req createUploadRequest, baseURL string) (uploadResponse, error) {
	if req.Filename == "" {
		return uploadResponse{}, invalidRequest("filename is required", "filename")
	}
	if req.Bytes <= 0 || req.Bytes > s.maxFileBytes {
		return uploadResponse{}, invalidRequestCode("invalid_request",
			fmt.Sprintf("bytes must be between 1 and %d", s.maxFileBytes), "bytes")
	}
	if req.MimeType == "" {
		return uploadResponse{}, invalidRequest("mime_type is required", "mime_type")
	}
	if req.Purpose == "" {
		req.Purpose = "parse"
	}
	if req.Purpose != "parse" && req.Purpose != "input_image" {
		return uploadResponse{}, invalidRequest("purpose must be parse or input_image", "purpose")
	}
	if req.SHA256Sum != nil && !sha256Re.MatchString(*req.SHA256Sum) {
		return uploadResponse{}, invalidRequest("sha256sum must be 64 lowercase hex characters", "sha256sum")
	}
	if req.ExpiresAfter != nil {
		if req.ExpiresAfter.Anchor != "" && req.ExpiresAfter.Anchor != "created_at" {
			return uploadResponse{}, invalidRequest("expires_after.anchor must be created_at", "expires_after.anchor")
		}
		minTTL := int64(s.uploadTTL / time.Second)
		maxTTL := int64(s.maxUploadTTL / time.Second)
		if req.ExpiresAfter.Seconds < minTTL || req.ExpiresAfter.Seconds > maxTTL {
			return uploadResponse{}, invalidRequest(
				fmt.Sprintf("expires_after.seconds must be between %d and %d", minTTL, maxTTL),
				"expires_after.seconds")
		}
	}
	ttl := int64(s.uploadTTL / time.Second)
	if req.ExpiresAfter != nil {
		ttl = req.ExpiresAfter.Seconds
	}
	now := time.Now().Unix()
	rec := &uploadRecord{
		ID:        randomID("upload_"),
		Filename:  req.Filename,
		Bytes:     req.Bytes,
		CreatedAt: now,
		ExpiresAt: now + ttl,
		MimeType:  req.MimeType,
		Purpose:   req.Purpose,
		SHA256Sum: req.SHA256Sum,
		Status:    uploadPending,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// sha 命中：直接创建文件对象并标记上传完成。
	if req.SHA256Sum != nil {
		if st, err := os.Stat(s.blobPath(*req.SHA256Sum)); err == nil && st.Mode().IsRegular() {
			if st.Size() != req.Bytes {
				return uploadResponse{}, invalidRequestCode("upload_size_mismatch",
					"Declared size does not match the cached file", "bytes")
			}
			rec.Status = uploadCompleted
			rec.FileID = s.registerBlobFileLocked(req.Filename, *req.SHA256Sum, st.Size())
		}
	}
	s.uploadsBy[rec.ID] = rec
	return s.uploadResponseLocked(rec, baseURL, true), nil
}

func (s *Store) registerBlobFileLocked(filename, sha string, size int64) string {
	now := time.Now().Unix()
	rec := &fileRecord{
		ID:        randomID("file-"),
		Filename:  filename,
		Bytes:     size,
		CreatedAt: now,
		Purpose:   "parse",
		SHA256:    sha,
		ExpiresAt: int64Ptr(now + int64(s.retention/time.Second)),
	}
	s.files[rec.ID] = rec
	return rec.ID
}

func (s *Store) getUploadLocked(id string) (*uploadRecord, error) {
	rec, ok := s.uploadsBy[id]
	if !ok {
		return nil, notFound("upload_not_found", "Upload "+id+" not found")
	}
	if time.Now().Unix() >= rec.ExpiresAt {
		rec.Status = uploadExpired
		_ = os.Remove(filepath.Join(s.uploads, id))
		return nil, notFound("upload_not_found", "Upload "+id+" expired")
	}
	return rec, nil
}

func (s *Store) GetUpload(id string) (uploadResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.getUploadLocked(id)
	if err != nil {
		return uploadResponse{}, err
	}
	return s.uploadResponseLocked(rec, "", false), nil
}

func (s *Store) uploadTempPath(id string) string {
	return filepath.Join(s.uploads, id)
}

// StoreUploadStream 流式保存待完成上传的原始字节并校验声明大小。
func (s *Store) StoreUploadStream(id string, r io.Reader) error {
	s.mu.Lock()
	rec, err := s.getUploadLocked(id)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if rec.Status != uploadPending {
		s.mu.Unlock()
		return conflict("upload_already_terminal", "Upload is "+rec.Status)
	}
	expected := rec.Bytes
	s.mu.Unlock()

	f, err := os.Create(s.uploadTempPath(id))
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, expected+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(s.uploadTempPath(id))
		return err
	}
	if n != expected {
		_ = os.Remove(s.uploadTempPath(id))
		return newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error", "upload_size_mismatch",
			"Upload expects "+strconv.FormatInt(expected, 10)+" bytes, received "+strconv.FormatInt(n, 10), "")
	}
	return nil
}

// CompleteUpload 校验大小/哈希，写入 blob 并创建文件对象。
func (s *Store) CompleteUpload(id string, shaOpt *string) (uploadResponse, error) {
	if shaOpt != nil && !sha256Re.MatchString(*shaOpt) {
		return uploadResponse{}, invalidRequest("sha256sum must be 64 lowercase hex characters", "sha256sum")
	}
	s.mu.Lock()
	rec, err := s.getUploadLocked(id)
	if err != nil {
		s.mu.Unlock()
		return uploadResponse{}, err
	}
	if rec.Status != uploadPending {
		s.mu.Unlock()
		return uploadResponse{}, conflict("upload_already_terminal", "Upload is "+rec.Status)
	}
	expected := rec.Bytes
	s.mu.Unlock()

	data, err := os.ReadFile(s.uploadTempPath(id))
	if err != nil {
		return uploadResponse{}, conflict("upload_not_ready", "Upload bytes not yet received")
	}
	if int64(len(data)) != expected {
		return uploadResponse{}, newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error",
			"upload_size_mismatch", "Upload expects "+strconv.FormatInt(expected, 10)+
				" bytes, received "+strconv.FormatInt(int64(len(data)), 10), "")
	}
	actual := sha256Hex(data)
	if shaOpt != nil && *shaOpt != actual {
		return uploadResponse{}, invalidRequestCode("file_hash_mismatch", "SHA-256 mismatch", "sha256sum")
	}
	if rec.SHA256Sum != nil && *rec.SHA256Sum != actual {
		return uploadResponse{}, invalidRequestCode("file_hash_mismatch", "SHA-256 mismatch", "sha256sum")
	}
	if err := s.writeBlob(actual, data); err != nil {
		return uploadResponse{}, err
	}
	_ = os.Remove(s.uploadTempPath(id))

	s.mu.Lock()
	defer s.mu.Unlock()
	rec.Status = uploadCompleted
	rec.SHA256Sum = strPtr(actual)
	rec.FileID = s.registerBlobFileLocked(rec.Filename, actual, rec.Bytes)
	return s.uploadResponseLocked(rec, "", false), nil
}

func (s *Store) CancelUpload(id string) (uploadResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.getUploadLocked(id)
	if err != nil {
		return uploadResponse{}, err
	}
	if rec.Status != uploadPending {
		return uploadResponse{}, conflict("upload_already_terminal", "Upload is "+rec.Status)
	}
	rec.Status = uploadCancelled
	_ = os.Remove(s.uploadTempPath(id))
	return s.uploadResponseLocked(rec, "", false), nil
}

// CollectExpired 清理过期的文件/上传记录与无引用 blob。
func (s *Store) CollectExpired() int {
	now := time.Now().Unix()
	removed := 0
	s.mu.Lock()
	for id, rec := range s.files {
		if rec.ExpiresAt != nil && *rec.ExpiresAt <= now {
			delete(s.files, id)
			removed++
		}
	}
	for id, rec := range s.uploadsBy {
		if rec.ExpiresAt <= now && rec.Status != uploadCompleted {
			delete(s.uploadsBy, id)
			_ = os.Remove(s.uploadTempPath(id))
			removed++
		}
	}
	referenced := make(map[string]struct{}, len(s.files))
	for _, rec := range s.files {
		if rec.SHA256 != "" {
			referenced[rec.SHA256] = struct{}{}
		}
	}
	s.mu.Unlock()

	// 无引用且超过保留期的 blob 删除。
	cutoff := time.Now().Add(-s.retention)
	_ = filepath.WalkDir(s.blobs, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		rel, err := filepath.Rel(s.blobs, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 2 {
			return nil
		}
		if _, ok := referenced[parts[0]+parts[1]]; !ok {
			_ = os.Remove(path)
			removed++
		}
		return nil
	})
	return removed
}
