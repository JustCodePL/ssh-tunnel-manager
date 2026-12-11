package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"time"

	"github.com/pkg/sftp"
)

// NewSFTPSessionOn wraps an SFTP client on a connection the session does not
// own: closing the session closes only the SFTP client.
func NewSFTPSessionOn(sftpc *sftp.Client) *SFTPSession {
	home, err := sftpc.Getwd()
	if err != nil || home == "" {
		home = "/"
	}
	return &SFTPSession{sftpc: sftpc, home: home}
}

// ResolvePath makes a remote path absolute against the home directory.
func (s *SFTPSession) ResolvePath(p string) string {
	if p == "" || p == "~" {
		return s.home
	}
	if len(p) > 1 && p[:2] == "~/" {
		return path.Join(s.home, p[2:])
	}
	if !path.IsAbs(p) {
		return path.Join(s.home, p)
	}
	return path.Clean(p)
}

// Stat describes one remote entry. A symbolic link is described as itself.
func (s *SFTPSession) Stat(remotePath string) (FileEntry, error) {
	info, err := s.sftpc.Lstat(remotePath)
	if err != nil {
		return FileEntry{}, fmt.Errorf("stat %s: %w", remotePath, err)
	}
	entry := FileEntry{
		Name:    info.Name(),
		Path:    remotePath,
		Size:    info.Size(),
		Mode:    info.Mode().String(),
		IsDir:   info.IsDir(),
		IsLink:  info.Mode()&os.ModeSymlink != 0,
		ModTime: info.ModTime(),
	}
	if entry.IsLink {
		if target, err := s.sftpc.Stat(remotePath); err == nil {
			entry.IsDir = target.IsDir()
		}
	}
	return entry, nil
}

// Exists reports whether a remote path exists.
func (s *SFTPSession) Exists(remotePath string) (bool, error) {
	_, err := s.sftpc.Lstat(remotePath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("stat %s: %w", remotePath, err)
}

// FileRange is part of a remote file.
type FileRange struct {
	Data []byte
	Size int64
	// Binary is true when the file's first bytes contain a NUL byte.
	Binary bool
	// MimeType is the content type guessed from the first bytes.
	MimeType string
	ModTime  time.Time
}

// ReadRange reads at most limit bytes from offset, and sniffs the beginning
// of the file to tell text from binary data. A binary file is not read.
func (s *SFTPSession) ReadRange(remotePath string, offset, limit int64) (FileRange, error) {
	f, err := s.sftpc.Open(remotePath)
	if err != nil {
		return FileRange{}, fmt.Errorf("opening %s: %w", remotePath, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return FileRange{}, fmt.Errorf("stat %s: %w", remotePath, err)
	}
	if info.IsDir() {
		return FileRange{}, fmt.Errorf("%s is a directory", remotePath)
	}
	out := FileRange{Size: info.Size(), ModTime: info.ModTime()}
	head := make([]byte, binarySniffBytes)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return FileRange{}, fmt.Errorf("reading %s: %w", remotePath, err)
	}
	head = head[:n]
	out.MimeType = http.DetectContentType(head)
	if looksBinary(head) {
		out.Binary = true
		return out, nil
	}
	// Files in /proc and /sys report size 0 and still have content.
	if out.Size > 0 && offset >= out.Size {
		return out, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return FileRange{}, fmt.Errorf("seeking in %s: %w", remotePath, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return FileRange{}, fmt.Errorf("reading %s: %w", remotePath, err)
	}
	out.Data = data
	return out, nil
}

// UploadTo copies a local file to remotePath through a temporary file beside
// it, so a failed copy never leaves half a file in place. It returns the
// bytes copied.
func (s *SFTPSession) UploadTo(ctx context.Context, localPath, remotePath string) (int64, error) {
	src, err := os.Open(localPath)
	if err != nil {
		return 0, fmt.Errorf("opening local %s: %w", localPath, err)
	}
	defer src.Close()
	if info, err := src.Stat(); err == nil && info.IsDir() {
		return 0, fmt.Errorf("%s is a directory", localPath)
	}
	mode := os.FileMode(0o644)
	if st, err := s.sftpc.Stat(remotePath); err == nil {
		if st.IsDir() {
			return 0, fmt.Errorf("%s is a directory", remotePath)
		}
		mode = st.Mode().Perm()
	}
	tmp := fmt.Sprintf("%s.stm-%d.tmp", remotePath, time.Now().UnixNano())
	dst, err := s.sftpc.Create(tmp)
	if err != nil {
		return 0, fmt.Errorf("creating remote %s: %w", tmp, err)
	}
	n, err := io.Copy(dst, &ctxReader{ctx: ctx, r: src})
	closeErr := dst.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = s.sftpc.Remove(tmp)
		return 0, fmt.Errorf("copying to %s: %w", remotePath, err)
	}
	_ = s.sftpc.Chmod(tmp, mode)
	if err := s.RenameReplace(tmp, remotePath); err != nil {
		_ = s.sftpc.Remove(tmp)
		return 0, err
	}
	return n, nil
}

// RenameReplace renames oldPath to newPath, replacing a file at newPath in
// one step. Only a server without the posix-rename extension gets the
// remove-then-rename fallback: removing first after a failed rename, such as
// one across filesystems, would lose the target.
func (s *SFTPSession) RenameReplace(oldPath, newPath string) error {
	if _, ok := s.sftpc.HasExtension("posix-rename@openssh.com"); ok {
		if err := s.sftpc.PosixRename(oldPath, newPath); err != nil {
			return fmt.Errorf("renaming %s -> %s: %w", oldPath, newPath, err)
		}
		return nil
	}
	if err := s.sftpc.Rename(oldPath, newPath); err == nil {
		return nil
	}
	if err := s.sftpc.Remove(newPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replacing %s: %w", newPath, err)
	}
	if err := s.sftpc.Rename(oldPath, newPath); err != nil {
		return fmt.Errorf("renaming %s -> %s: %w", oldPath, newPath, err)
	}
	return nil
}
