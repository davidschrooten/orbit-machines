// Package storage provides S3/MinIO object storage and AES-256-GCM + zstd
// encrypted user profile archives for Orbit Machines.
package storage

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/davidschrooten/orbit-machines/internal/domain"
	"github.com/klauspost/compress/zstd"
)

// Sentinel errors for object storage and encrypted archives.
var (
	ErrObjectNotFound       = errors.New("s3 object not found")
	ErrObjectTooLarge       = errors.New("s3 object exceeds maximum download size")
	ErrDecryptionFailed     = errors.New("profile archive decryption failed")
	ErrUnsafeArchiveEntry   = errors.New("archive entry attempts path traversal")
	ErrArchiveLimitExceeded = errors.New("archive exceeds extraction limits")
)

const (
	magicHeader = "ORBM"

	// DefaultMaxObjectDownloadBytes bounds HTTP GET downloads from S3/MinIO (256 MiB).
	DefaultMaxObjectDownloadBytes int64 = 256 << 20
	// DefaultZstdDecoderMaxMemory bounds zstd decompression memory usage (64 MiB).
	DefaultZstdDecoderMaxMemory uint64 = 64 << 20
	// DefaultMaxTarEntries bounds the maximum number of tar headers extracted per archive.
	DefaultMaxTarEntries = 10_000
	// DefaultMaxExtractBytes bounds cumulative extracted bytes per archive (256 MiB).
	DefaultMaxExtractBytes int64 = 256 << 20
)

// DefaultProfileWhitelist lists user home relative paths synced across ephemeral Pods.
var DefaultProfileWhitelist = []string{
	".ssh",
	".gitconfig",
	".git-credentials",
	".bash_history",
	".config/orbit",
	".config/orbit-machine",
	".config/gh",
	".config/antigravity",
	".config/antigravity-cli",
	".claude",
	".claude.json",
	".config/opencode",
	".local/share/opencode",
	".local/state/opencode",
	".opencode",
	".codex",
	".cursor",
	".aider",
	".aider.conf.yml",
	".gemini",
	".antigravity",
	".antigravity-cli",
	".local/bin",
}

// ObjectStore abstracts S3/MinIO bucket operations.
type ObjectStore interface {
	GetObject(ctx context.Context, bucket, key string) ([]byte, error)
	PutObject(ctx context.Context, bucket, key string, data []byte) error
	DeleteObject(ctx context.Context, bucket, key string) error
	ListObjects(ctx context.Context, bucket, prefix string) ([]string, error)
}

// MemoryObjectStore is an in-memory ObjectStore for unit and integration tests.
type MemoryObjectStore struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

// NewMemoryObjectStore creates an empty MemoryObjectStore.
func NewMemoryObjectStore() *MemoryObjectStore {
	return &MemoryObjectStore{
		objects: make(map[string][]byte),
	}
}

// GetObject retrieves an object by bucket and key.
func (m *MemoryObjectStore) GetObject(_ context.Context, bucket, key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.objects[bucket+"/"+key]
	if !ok {
		return nil, ErrObjectNotFound
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

// PutObject stores a copy of data under bucket and key.
func (m *MemoryObjectStore) PutObject(_ context.Context, bucket, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	buf := make([]byte, len(data))
	copy(buf, data)
	m.objects[bucket+"/"+key] = buf
	return nil
}

// DeleteObject removes an object by bucket and key.
func (m *MemoryObjectStore) DeleteObject(_ context.Context, bucket, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, bucket+"/"+key)
	return nil
}

// ListObjects returns all object keys in bucket matching prefix in sorted order.
func (m *MemoryObjectStore) ListObjects(_ context.Context, bucket, prefix string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	bPrefix := bucket + "/"
	var keys []string
	for fullKey := range m.objects {
		if strings.HasPrefix(fullKey, bPrefix) {
			key := strings.TrimPrefix(fullKey, bPrefix)
			if strings.HasPrefix(key, prefix) {
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// HTTPObjectStore is a path-style S3/MinIO HTTP client.
type HTTPObjectStore struct {
	endpoint         string
	client           *http.Client
	maxDownloadBytes int64
}

// NewHTTPObjectStore validates endpoint and constructs an HTTPObjectStore.
func NewHTTPObjectStore(endpoint string, client *http.Client) (*HTTPObjectStore, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: invalid s3 endpoint %q", domain.ErrInvalidConfig, endpoint)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &HTTPObjectStore{
		endpoint:         trimmed,
		client:           client,
		maxDownloadBytes: DefaultMaxObjectDownloadBytes,
	}, nil
}

// SetMaxDownloadBytes overrides the per-object HTTP download size limit (primarily for testing).
func (s *HTTPObjectStore) SetMaxDownloadBytes(limit int64) {
	if limit > 0 {
		s.maxDownloadBytes = limit
	}
}

// GetObject fetches an object over HTTP GET /{bucket}/{key}.
func (s *HTTPObjectStore) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.objectURL(bucket, key), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 GET %s/%s returned status %d", bucket, key, resp.StatusCode)
	}
	limit := s.maxDownloadBytes
	if limit <= 0 {
		limit = DefaultMaxObjectDownloadBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: s3 GET %s/%s exceeded %d bytes", ErrObjectTooLarge, bucket, key, limit)
	}
	return data, nil
}

// PutObject uploads data over HTTP PUT /{bucket}/{key}.
func (s *HTTPObjectStore) PutObject(ctx context.Context, bucket, key string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(bucket, key), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 PUT %s/%s returned status %d", bucket, key, resp.StatusCode)
	}
	return nil
}

// DeleteObject deletes an object over HTTP DELETE /{bucket}/{key}.
func (s *HTTPObjectStore) DeleteObject(ctx context.Context, bucket, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.objectURL(bucket, key), nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 DELETE %s/%s returned status %d", bucket, key, resp.StatusCode)
	}
	return nil
}

type listBucketResult struct {
	Contents []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
}

// ListObjects lists object keys matching prefix via GET /{bucket}?list-type=2&prefix={prefix}.
func (s *HTTPObjectStore) ListObjects(ctx context.Context, bucket, prefix string) ([]string, error) {
	u := fmt.Sprintf("%s/%s?list-type=2&prefix=%s", s.endpoint, url.PathEscape(bucket), url.QueryEscape(prefix))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 LIST %s returned status %d", bucket, resp.StatusCode)
	}
	var parsed listBucketResult
	if err := xml.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decoding s3 list xml: %w", err)
	}
	keys := make([]string, 0, len(parsed.Contents))
	for _, item := range parsed.Contents {
		keys = append(keys, item.Key)
	}
	sort.Strings(keys)
	return keys, nil
}

func (s *HTTPObjectStore) objectURL(bucket, key string) string {
	return fmt.Sprintf("%s/%s/%s", s.endpoint, strings.TrimPrefix(bucket, "/"), strings.TrimPrefix(key, "/"))
}

// ProfileVault encrypts, compresses, and syncs whitelisted user profile directories
// (and arbitrary encrypted blobs) to S3/MinIO using AES-256-GCM and zstd.
type ProfileVault struct {
	store           ObjectStore
	bucket          string
	aead            cipher.AEAD
	encoder         *zstd.Encoder
	decoder         *zstd.Decoder
	whitelist       []string
	maxTarEntries   int
	maxExtractBytes int64
}

// NewProfileVault validates dependencies and constructs a ProfileVault with a 32-byte AES-256 key.
func NewProfileVault(store ObjectStore, bucket string, key []byte) (*ProfileVault, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: ObjectStore is required", domain.ErrInvalidConfig)
	}
	if strings.TrimSpace(bucket) == "" {
		return nil, fmt.Errorf("%w: profile bucket is required", domain.ErrInvalidConfig)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%w: AES-256 key must be 32 bytes, got %d", domain.ErrInvalidConfig, len(key))
	}

	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(DefaultZstdDecoderMaxMemory))

	wl := make([]string, len(DefaultProfileWhitelist))
	copy(wl, DefaultProfileWhitelist)

	return &ProfileVault{
		store:           store,
		bucket:          strings.TrimSpace(bucket),
		aead:            aead,
		encoder:         enc,
		decoder:         dec,
		whitelist:       wl,
		maxTarEntries:   DefaultMaxTarEntries,
		maxExtractBytes: DefaultMaxExtractBytes,
	}, nil
}

// SetExtractLimits overrides the maximum tar entry count and cumulative extracted bytes cap.
func (v *ProfileVault) SetExtractLimits(maxEntries int, maxBytes int64) {
	if maxEntries > 0 {
		v.maxTarEntries = maxEntries
	}
	if maxBytes > 0 {
		v.maxExtractBytes = maxBytes
	}
}

// SetWhitelist overrides the allowed home-relative paths for profile snapshot and hydration.
func (v *ProfileVault) SetWhitelist(paths []string) {
	wl := make([]string, len(paths))
	copy(wl, paths)
	v.whitelist = wl
}

// Store returns the underlying ObjectStore.
func (v *ProfileVault) Store() ObjectStore { return v.store }

// Bucket returns the configured S3 bucket name.
func (v *ProfileVault) Bucket() string { return v.bucket }

// EncryptBlob encrypts plaintext with AES-256-GCM binding aad as authenticated associated data.
func (v *ProfileVault) EncryptBlob(plaintext []byte, aad string) ([]byte, error) {
	nonce := make([]byte, v.aead.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	header := append([]byte(magicHeader), nonce...)
	return v.aead.Seal(header, nonce, plaintext, []byte(aad)), nil
}

// DecryptBlob verifies the magic header and decrypts ciphertext with AES-256-GCM and aad.
func (v *ProfileVault) DecryptBlob(ciphertext []byte, aad string) ([]byte, error) {
	minLen := len(magicHeader) + v.aead.NonceSize() + v.aead.Overhead()
	if len(ciphertext) < minLen || string(ciphertext[:len(magicHeader)]) != magicHeader {
		return nil, ErrDecryptionFailed
	}
	nonceStart := len(magicHeader)
	nonceEnd := nonceStart + v.aead.NonceSize()
	nonce := ciphertext[nonceStart:nonceEnd]
	sealed := ciphertext[nonceEnd:]

	plain, err := v.aead.Open(nil, nonce, sealed, []byte(aad))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDecryptionFailed, err)
	}
	return plain, nil
}

// SnapshotProfile archives, zstd-compresses, and AES-256-GCM-encrypts whitelisted paths
// under homeDir and uploads the blob to mid.ProfileObjectKey().
func (v *ProfileVault) SnapshotProfile(ctx context.Context, mid domain.MachineID, homeDir string) error {
	cleanHome := filepath.Clean(homeDir)
	if resolvedHome, err := filepath.EvalSymlinks(cleanHome); err == nil {
		cleanHome = filepath.Clean(resolvedHome)
	}

	whitelist := v.whitelist
	if len(whitelist) == 0 {
		whitelist = DefaultProfileWhitelist
	}

	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)

	for _, relRoot := range whitelist {
		absRoot := filepath.Join(homeDir, relRoot)
		evalRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			continue
		}
		if !isPathWithinDir(cleanHome, evalRoot) {
			continue
		}
		info, err := os.Stat(evalRoot)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() {
			if isBlockedProfileEntry(filepath.ToSlash(relRoot)) {
				continue
			}
			data, err := os.ReadFile(evalRoot)
			if err != nil {
				return err
			}
			_ = tw.WriteHeader(&tar.Header{
				Name:     filepath.ToSlash(relRoot),
				Mode:     int64(info.Mode().Perm()),
				Size:     int64(len(data)),
				ModTime:  info.ModTime(),
				Typeflag: tar.TypeReg,
			})
			_, _ = tw.Write(data)
			continue
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(evalRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			var (
				fileInfo fs.FileInfo
				readPath = path
			)
			if d.Type()&os.ModeSymlink != 0 {
				resolved, rErr := filepath.EvalSymlinks(path)
				if rErr != nil || !isPathWithinDir(cleanHome, resolved) {
					return nil
				}
				st, sErr := os.Stat(resolved)
				if sErr != nil || !st.Mode().IsRegular() {
					return nil
				}
				fileInfo = st
				readPath = resolved
			} else if d.Type().IsRegular() {
				fileInfo, _ = d.Info()
			} else {
				return nil
			}
			if fileInfo == nil {
				return nil
			}
			subRel, relErr := filepath.Rel(evalRoot, path)
			if relErr != nil || subRel == "." {
				return relErr
			}
			archiveName := filepath.ToSlash(filepath.Join(relRoot, subRel))
			if isBlockedProfileEntry(archiveName) {
				return nil
			}
			data, err := os.ReadFile(readPath)
			if err != nil {
				return err
			}
			_ = tw.WriteHeader(&tar.Header{
				Name:     archiveName,
				Mode:     int64(fileInfo.Mode().Perm()),
				Size:     int64(len(data)),
				ModTime:  fileInfo.ModTime(),
				Typeflag: tar.TypeReg,
			})
			_, _ = tw.Write(data)
			return nil
		})
		if err != nil {
			return err
		}
	}
	_ = tw.Close()

	compressed := v.encoder.EncodeAll(tarBuf.Bytes(), nil)
	objectKey := mid.ProfileObjectKey()
	encrypted, _ := v.EncryptBlob(compressed, objectKey)
	return v.store.PutObject(ctx, v.bucket, objectKey, encrypted)
}

func isPathWithinDir(baseDir, candidate string) bool {
	cleanBase := filepath.Clean(baseDir)
	cleanCand := filepath.Clean(candidate)
	if cleanCand == cleanBase {
		return true
	}
	rel, err := filepath.Rel(cleanBase, cleanCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func isBlockedProfileEntry(slashRel string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(slashRel)))
	return cleaned == ".ssh/authorized_keys" || cleaned == ".ssh/authorized_keys2"
}

func isAllowedProfileEntry(entryName string, whitelist []string) bool {
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(entryName)))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
		return false
	}
	if isBlockedProfileEntry(cleanRel) {
		return false
	}
	for _, allowed := range whitelist {
		cleanAllowed := filepath.ToSlash(filepath.Clean(filepath.FromSlash(allowed)))
		if cleanRel == cleanAllowed || strings.HasPrefix(cleanRel, cleanAllowed+"/") {
			return true
		}
	}
	return false
}

// ResolveSafeExtractPath validates that entryName resolves strictly inside baseDir.
func ResolveSafeExtractPath(baseDir, entryName string) (string, error) {
	cleanBase := filepath.Clean(baseDir)
	cleanRel := filepath.Clean(filepath.FromSlash(entryName))
	if cleanRel == "." || filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafeArchiveEntry, entryName)
	}
	return filepath.Join(cleanBase, cleanRel), nil
}

// VerifyNoSymlinksInPath checks every existing path component between baseDir and targetPath
// (inclusive of targetPath itself) via os.Lstat, rejecting any symlink to prevent symlink escapes.
func VerifyNoSymlinksInPath(baseDir, targetPath string) error {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: %q escapes base directory", ErrUnsafeArchiveEntry, targetPath)
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	cur := cleanBase
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, lErr := os.Lstat(cur)
		if errors.Is(lErr, os.ErrNotExist) {
			return nil
		}
		if lErr != nil {
			return lErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing to traverse or overwrite symlink %q", ErrUnsafeArchiveEntry, cur)
		}
	}
	return nil
}

// HydrateProfile downloads, decrypts, decompresses, and extracts a user's profile archive into homeDir.
// Returns (false, nil) when no profile archive exists yet in S3.
func (v *ProfileVault) HydrateProfile(ctx context.Context, mid domain.MachineID, homeDir string) (bool, error) {
	objectKey := mid.ProfileObjectKey()
	encrypted, err := v.store.GetObject(ctx, v.bucket, objectKey)
	if errors.Is(err, ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	compressed, err := v.DecryptBlob(encrypted, objectKey)
	if err != nil {
		return false, err
	}

	tarBytes, err := v.decoder.DecodeAll(compressed, nil)
	if err != nil {
		return false, fmt.Errorf("decompressing profile archive: %w", err)
	}

	whitelist := v.whitelist
	if len(whitelist) == 0 {
		whitelist = DefaultProfileWhitelist
	}
	maxEntries := v.maxTarEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxTarEntries
	}
	maxBytes := v.maxExtractBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxExtractBytes
	}

	var (
		entryCount int
		totalBytes int64
	)

	tr := tar.NewReader(bytes.NewReader(tarBytes))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, err
		}
		entryCount++
		if entryCount > maxEntries {
			return false, fmt.Errorf("%w: tar entry count exceeds limit %d", ErrArchiveLimitExceeded, maxEntries)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		targetPath, err := ResolveSafeExtractPath(homeDir, hdr.Name)
		if err != nil {
			return false, err
		}
		if !isAllowedProfileEntry(hdr.Name, whitelist) {
			return false, fmt.Errorf("%w: %q is not in profile whitelist", ErrUnsafeArchiveEntry, hdr.Name)
		}
		if hdr.Size < 0 || totalBytes+hdr.Size > maxBytes {
			return false, fmt.Errorf("%w: cumulative extracted size exceeds limit %d bytes", ErrArchiveLimitExceeded, maxBytes)
		}

		remaining := maxBytes - totalBytes
		content, readErr := io.ReadAll(io.LimitReader(tr, remaining+1))
		if readErr != nil {
			return false, readErr
		}
		if int64(len(content)) > remaining {
			return false, fmt.Errorf("%w: cumulative extracted size exceeds limit %d bytes", ErrArchiveLimitExceeded, maxBytes)
		}
		totalBytes += int64(len(content))

		if err := VerifyNoSymlinksInPath(homeDir, targetPath); err != nil {
			return false, err
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return false, err
		}
		if strings.HasPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(hdr.Name))), ".ssh/") {
			_ = os.Chmod(filepath.Join(homeDir, ".ssh"), 0o700)
		}
		mode := fs.FileMode(hdr.Mode) & 0o777
		if mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(targetPath, content, mode); err != nil {
			return false, err
		}
		_ = os.Chmod(targetPath, mode)
	}
	return true, nil
}
