package cloudweb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	capAttachmentHandles = "attachment_handles_v1"

	defaultInlineAttachmentLimit = int64(2 * 1024 * 1024)
	defaultMaxHandleFileBytes    = int64(32 * 1024 * 1024)
	defaultMaxHandleTotalBytes   = int64(64 * 1024 * 1024)
	maxAttachmentHandlesPerMsg   = 16
	handleSubdir                 = "web-handles"
)

type wireAttachmentHandle struct {
	AttachmentID string `json:"attachment_id"`
	LocalPath    string `json:"local_path"`
	Name         string `json:"name"`
	Mime         string `json:"mime"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

type attachmentHandleSetter interface {
	setAttachmentHandles(enabled bool)
}

func validAttachmentID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func validSHA256Hex(sum string) bool {
	if len(sum) != 64 {
		return false
	}
	for i := 0; i < len(sum); i++ {
		c := sum[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validAttachmentMeta(name, mime string) bool {
	if name == "" || len(name) > 255 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == ':' {
			return false
		}
	}
	if len(mime) > 128 {
		return false
	}
	for i := 0; i < len(mime); i++ {
		b := mime[i]
		if b < 0x20 || b >= 0x7f {
			return false
		}
	}
	return true
}

func sanitizeHandleFileName(name, fallback string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = fallback
	}
	if len(cleaned) > 255 {
		cleaned = cleaned[:255]
		for !validAttachmentMeta(cleaned, "") && len(cleaned) > 0 {
			cleaned = cleaned[:len(cleaned)-1]
		}
		if cleaned == "" {
			cleaned = fallback
		}
	}
	return cleaned
}

func sanitizeHandleMime(mime, fallback string) string {
	trimmed := strings.TrimSpace(mime)
	if trimmed == "" || len(trimmed) > 128 {
		return fallback
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] >= 0x7f {
			return fallback
		}
	}
	return trimmed
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func outboundAttachmentID(replyCtx, kind, name, mime, dataSHA string) string {
	h := sha256.New()
	for _, field := range []string{replyCtx, kind, name, mime, dataSHA} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return "out-" + hex.EncodeToString(h.Sum(nil))
}

func canonicalAttachRoot(attachDir string, create bool) (absDir string, canonicalDir string, err error) {
	trimmed := strings.TrimSpace(attachDir)
	if trimmed == "" {
		return "", "", fmt.Errorf("cloud_web: attachment_dir is empty")
	}
	absDir, err = filepath.Abs(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("cloud_web: abs attachment_dir: %w", err)
	}
	if create {
		if err := os.MkdirAll(absDir, 0o755); err != nil {
			return "", "", fmt.Errorf("cloud_web: create attachment_dir: %w", err)
		}
	}
	lfi, err := os.Lstat(absDir)
	if err != nil {
		return "", "", fmt.Errorf("cloud_web: stat attachment_dir: %w", err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return "", "", fmt.Errorf("cloud_web: attachment_dir must be a real directory")
	}
	canonicalDir, err = filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", "", fmt.Errorf("cloud_web: canonicalize attachment_dir: %w", err)
	}
	return absDir, canonicalDir, nil
}

func validateRelSegments(raw string) ([]string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return nil, fmt.Errorf("cloud_web: invalid relative attachment path")
	}
	parts := strings.Split(raw, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("cloud_web: disallowed attachment path segment %q", part)
		}
		out = append(out, part)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("cloud_web: empty relative attachment path")
	}
	return out, nil
}

func resolveHandleSegments(absRoot, canonicalRoot, localPath, attachmentID string) ([]string, error) {
	if !validAttachmentID(attachmentID) {
		return nil, fmt.Errorf("cloud_web: invalid attachment_id")
	}
	if localPath == "" || strings.ContainsRune(localPath, '\x00') || strings.ContainsRune(localPath, '\\') {
		return nil, fmt.Errorf("cloud_web: invalid attachment local_path")
	}
	for _, seg := range strings.Split(localPath, "/") {
		if seg == ".." || seg == "." {
			return nil, fmt.Errorf("cloud_web: path traversal segment in local_path")
		}
	}

	var rel string
	if filepath.IsAbs(localPath) {
		cleaned := filepath.Clean(localPath)
		switch {
		case strings.HasPrefix(cleaned, canonicalRoot+string(filepath.Separator)):
			r, err := filepath.Rel(canonicalRoot, cleaned)
			if err != nil {
				return nil, fmt.Errorf("cloud_web: rel attachment path: %w", err)
			}
			rel = filepath.ToSlash(r)
		case strings.HasPrefix(cleaned, absRoot+string(filepath.Separator)):
			r, err := filepath.Rel(absRoot, cleaned)
			if err != nil {
				return nil, fmt.Errorf("cloud_web: rel attachment path: %w", err)
			}
			rel = filepath.ToSlash(r)
		default:
			return nil, fmt.Errorf("cloud_web: local_path escapes attachment_dir")
		}
	} else {
		rel = filepath.ToSlash(localPath)
	}

	segments, err := validateRelSegments(rel)
	if err != nil {
		return nil, err
	}
	if segments[len(segments)-1] != attachmentID {
		return nil, fmt.Errorf("cloud_web: attachment local_path basename mismatch")
	}
	return segments, nil
}

func openNoSymlinkSubdir(parent *os.Root, dirName string, create bool) (*os.Root, error) {
	lfi, err := parent.Lstat(dirName)
	if err != nil {
		if create && os.IsNotExist(err) {
			if mkErr := parent.Mkdir(dirName, 0o700); mkErr != nil && !os.IsExist(mkErr) {
				return nil, fmt.Errorf("cloud_web: mkdir %q: %w", dirName, mkErr)
			}
			lfi, err = parent.Lstat(dirName)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cloud_web: stat %q: %w", dirName, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return nil, fmt.Errorf("cloud_web: %q is not a real directory", dirName)
	}
	sub, err := parent.OpenRoot(dirName)
	if err != nil {
		return nil, fmt.Errorf("cloud_web: open dir %q: %w", dirName, err)
	}
	return sub, nil
}

func readAttachmentHandle(attachDir string, h wireAttachmentHandle, maxBytes int64) ([]byte, error) {
	if !validAttachmentID(h.AttachmentID) {
		return nil, fmt.Errorf("cloud_web: invalid attachment_id")
	}
	if !validAttachmentMeta(h.Name, h.Mime) {
		return nil, fmt.Errorf("cloud_web: invalid attachment metadata")
	}
	if !validSHA256Hex(h.SHA256) {
		return nil, fmt.Errorf("cloud_web: invalid attachment sha256")
	}
	if h.Size < 0 || h.Size > maxBytes {
		return nil, fmt.Errorf("cloud_web: attachment size %d exceeds limit %d", h.Size, maxBytes)
	}

	absRoot, canonicalRoot, err := canonicalAttachRoot(attachDir, false)
	if err != nil {
		return nil, err
	}
	segments, err := resolveHandleSegments(absRoot, canonicalRoot, h.LocalPath, h.AttachmentID)
	if err != nil {
		return nil, err
	}

	curRoot, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return nil, fmt.Errorf("cloud_web: open attachment root: %w", err)
	}
	defer func() { _ = curRoot.Close() }()

	for _, seg := range segments[:len(segments)-1] {
		nextRoot, err := openNoSymlinkSubdir(curRoot, seg, false)
		if err != nil {
			return nil, err
		}
		_ = curRoot.Close()
		curRoot = nextRoot
	}

	base := segments[len(segments)-1]
	lfi, err := curRoot.Lstat(base)
	if err != nil {
		return nil, fmt.Errorf("cloud_web: lstat attachment file: %w", err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("cloud_web: attachment target is not a regular file")
	}

	f, err := curRoot.Open(base)
	if err != nil {
		return nil, fmt.Errorf("cloud_web: open attachment file: %w", err)
	}
	defer func() { _ = f.Close() }()

	sfi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cloud_web: stat attachment fd: %w", err)
	}
	if !sfi.Mode().IsRegular() || !os.SameFile(lfi, sfi) {
		return nil, fmt.Errorf("cloud_web: attachment file changed or is non-regular")
	}
	if sfi.Size() != h.Size {
		return nil, fmt.Errorf("cloud_web: attachment size mismatch: got %d want %d", sfi.Size(), h.Size)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cloud_web: read attachment file: %w", err)
	}
	if int64(len(data)) != h.Size {
		return nil, fmt.Errorf("cloud_web: attachment read length mismatch: got %d want %d", len(data), h.Size)
	}
	if gotSHA := sha256Hex(data); gotSHA != h.SHA256 {
		return nil, fmt.Errorf("cloud_web: attachment sha256 mismatch")
	}
	return data, nil
}

func decodeAttachmentHandles(attachDir string, handles []wireAttachmentHandle, maxFileBytes, maxTotalBytes int64) ([]core.ImageAttachment, []core.FileAttachment, error) {
	if len(handles) > maxAttachmentHandlesPerMsg {
		return nil, nil, fmt.Errorf("cloud_web: too many attachment handles (%d)", len(handles))
	}
	var images []core.ImageAttachment
	var files []core.FileAttachment
	var totalBytes int64
	for _, h := range handles {
		if h.Size < 0 || h.Size > maxFileBytes {
			return nil, nil, fmt.Errorf("cloud_web: attachment handle %q exceeds per-file limit", h.AttachmentID)
		}
		if totalBytes+h.Size > maxTotalBytes {
			return nil, nil, fmt.Errorf("cloud_web: attachment handles exceed total message limit")
		}
		totalBytes += h.Size

		data, err := readAttachmentHandle(attachDir, h, maxFileBytes)
		if err != nil {
			return nil, nil, err
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Mime)), "image/") {
			images = append(images, core.ImageAttachment{
				MimeType: h.Mime,
				Data:     data,
				FileName: h.Name,
			})
		} else {
			files = append(files, core.FileAttachment{
				MimeType: h.Mime,
				Data:     data,
				FileName: h.Name,
			})
		}
	}
	return images, files, nil
}

func writeOutboundAttachmentHandle(attachDir, replyCtx, kind, name, mime string, data []byte, maxFileBytes int64) (wireAttachmentHandle, error) {
	if int64(len(data)) > maxFileBytes {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: outbound attachment size %d exceeds limit %d", len(data), maxFileBytes)
	}
	safeName := sanitizeHandleFileName(name, kind)
	safeMime := sanitizeHandleMime(mime, "application/octet-stream")
	if !validAttachmentMeta(safeName, safeMime) {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: invalid outbound attachment metadata")
	}

	dataSHA := sha256Hex(data)
	attachmentID := outboundAttachmentID(replyCtx, kind, safeName, safeMime, dataSHA)

	_, canonicalRoot, err := canonicalAttachRoot(attachDir, true)
	if err != nil {
		return wireAttachmentHandle{}, err
	}
	root, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: open attachment root: %w", err)
	}
	defer func() { _ = root.Close() }()

	whRoot, err := openNoSymlinkSubdir(root, handleSubdir, true)
	if err != nil {
		return wireAttachmentHandle{}, err
	}
	defer func() { _ = whRoot.Close() }()

	outRoot, err := openNoSymlinkSubdir(whRoot, "out", true)
	if err != nil {
		return wireAttachmentHandle{}, err
	}
	defer func() { _ = outRoot.Close() }()

	localPath := filepath.Join(canonicalRoot, handleSubdir, "out", attachmentID)
	handle := wireAttachmentHandle{
		AttachmentID: attachmentID,
		LocalPath:    localPath,
		Name:         safeName,
		Mime:         safeMime,
		Size:         int64(len(data)),
		SHA256:       dataSHA,
	}

	if existing, err := outRoot.Lstat(attachmentID); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 || !existing.Mode().IsRegular() {
			return wireAttachmentHandle{}, fmt.Errorf("cloud_web: existing outbound target is not a regular file")
		}
		if _, err := readAttachmentHandle(canonicalRoot, handle, maxFileBytes); err != nil {
			return wireAttachmentHandle{}, err
		}
		return handle, nil
	} else if !os.IsNotExist(err) {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: stat outbound handle: %w", err)
	}

	tmpName := fmt.Sprintf(".tmp-%s-%d", attachmentID, time.Now().UnixNano())
	f, err := outRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: create staging handle: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = outRoot.Remove(tmpName)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: write outbound handle: %w", err)
	}
	if err := f.Close(); err != nil {
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: close outbound handle: %w", err)
	}

	if err := outRoot.Rename(tmpName, attachmentID); err != nil {
		if _, verifyErr := readAttachmentHandle(canonicalRoot, handle, maxFileBytes); verifyErr == nil {
			slog.Debug("cloud_web: reused concurrent outbound handle", "id", attachmentID)
			return handle, nil
		}
		return wireAttachmentHandle{}, fmt.Errorf("cloud_web: finalize outbound handle: %w", err)
	}
	cleanupTmp = false
	return handle, nil
}
