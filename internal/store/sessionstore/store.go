// Package sessionstore implements a versioned, AES-256-GCM encrypted,
// atomic and durable session.Storage adapter for gotd/td.
package sessionstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gotd/td/session"
)

const (
	envelopeVersion byte = 0x01
	keySize              = 32
	keyIDSize            = 8
	nonceSize            = 12
	headerSize           = 1 + keyIDSize + nonceSize

	// EnvSessionKeyFile specifies the path to the primary 32-byte session key file.
	EnvSessionKeyFile = "ORVEX_SESSION_KEY_FILE"
	// EnvSessionPrevKeyFile specifies the optional previous key file for rotation.
	EnvSessionPrevKeyFile = "ORVEX_SESSION_PREV_KEY_FILE"
)

var (
	// ErrSessionKeyMissing indicates no valid primary session key was provided.
	ErrSessionKeyMissing = errors.New("sessionstore: primary session key is missing")
	// ErrSessionDecryptFailed indicates ciphertext authentication or key matching failed.
	ErrSessionDecryptFailed = errors.New("sessionstore: decryption failed")
	// ErrUnsupportedEnvelope indicates an unknown or malformed ciphertext envelope version.
	ErrUnsupportedEnvelope = errors.New("sessionstore: unsupported envelope version")
	// ErrSymlinkRejected indicates a symlink was encountered in a security-sensitive path.
	ErrSymlinkRejected = errors.New("sessionstore: symlink path is rejected")
)

var _ session.Storage = (*FileStore)(nil)

// Options configures FileStore.
type Options struct {
	SessionPath string
	PrimaryKey  []byte
	PrevKey     []byte
}

// FileStore implements session.Storage with AES-256-GCM encryption, atomic
// O_EXCL temp-file replacement, fsync durability, symlink rejection, and
// 0700 directory / 0600 file permission enforcement.
type FileStore struct {
	path       string
	primaryKey [keySize]byte
	primaryID  [keyIDSize]byte
	hasPrev    bool
	prevKey    [keySize]byte
	prevID     [keyIDSize]byte
	mux        sync.Mutex
}

// NewFileStore constructs a FileStore using explicit primary/optional previous keys.
func NewFileStore(opts Options) (*FileStore, error) {
	if opts.SessionPath == "" {
		return nil, errors.New("sessionstore: session path must not be empty")
	}
	if len(opts.PrimaryKey) != keySize {
		return nil, ErrSessionKeyMissing
	}

	fs := &FileStore{
		path: opts.SessionPath,
	}
	copy(fs.primaryKey[:], opts.PrimaryKey)
	fs.primaryID = computeKeyID(fs.primaryKey[:])

	if len(opts.PrevKey) > 0 {
		if len(opts.PrevKey) != keySize {
			return nil, errors.New("sessionstore: previous key must be 32 bytes")
		}
		fs.hasPrev = true
		copy(fs.prevKey[:], opts.PrevKey)
		fs.prevID = computeKeyID(fs.prevKey[:])
	}
	return fs, nil
}

// LoadKeyFromFile reads a 32-byte key (raw 32 bytes or 64-char hex) from path,
// rejecting symlinks and overly permissive file/directory modes.
func LoadKeyFromFile(path string) ([]byte, error) {
	if path == "" {
		return nil, ErrSessionKeyMissing
	}
	dir := filepath.Dir(path)
	if err := checkPathNoSymlinks(dir, false); err != nil {
		return nil, fmt.Errorf("sessionstore: key directory %q: %w", dir, err)
	}
	if err := checkDirNotSymlinkAndMode(dir); err != nil {
		return nil, fmt.Errorf("sessionstore: key directory %q: %w", dir, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrSessionKeyMissing, path)
		}
		return nil, fmt.Errorf("sessionstore: stat key file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrSymlinkRejected, path)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("sessionstore: key path must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("sessionstore: key file permissions %#o too permissive (require 0600)", info.Mode().Perm())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sessionstore: read key file: %w", err)
	}
	if len(raw) == keySize {
		return raw, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == keySize*2 {
		decoded, err := hex.DecodeString(trimmed)
		if err == nil && len(decoded) == keySize {
			return decoded, nil
		}
	}
	return nil, errors.New("sessionstore: key file must contain 32 raw bytes or 64 hex characters")
}

// NewFileStoreFromEnv loads primary (and optional previous) keys from
// ORVEX_SESSION_KEY_FILE and ORVEX_SESSION_PREV_KEY_FILE.
func NewFileStoreFromEnv(sessionPath string, lookup func(string) (string, bool)) (*FileStore, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	keyPath, ok := lookup(EnvSessionKeyFile)
	if !ok || strings.TrimSpace(keyPath) == "" {
		return nil, ErrSessionKeyMissing
	}
	primary, err := LoadKeyFromFile(strings.TrimSpace(keyPath))
	if err != nil {
		return nil, err
	}
	var prev []byte
	if prevPath, ok := lookup(EnvSessionPrevKeyFile); ok && strings.TrimSpace(prevPath) != "" {
		prev, err = LoadKeyFromFile(strings.TrimSpace(prevPath))
		if err != nil {
			return nil, fmt.Errorf("sessionstore: load previous key: %w", err)
		}
	}
	return NewFileStore(Options{
		SessionPath: sessionPath,
		PrimaryKey:  primary,
		PrevKey:     prev,
	})
}

// LoadSession loads, authenticates, and decrypts the session envelope.
// If encrypted with the configured previous key, it re-encrypts under the
// primary key atomically.
func (s *FileStore) LoadSession(ctx context.Context) ([]byte, error) {
	if s == nil {
		return nil, errors.New("sessionstore: nil FileStore")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mux.Lock()
	defer s.mux.Unlock()

	dir := filepath.Dir(s.path)
	if err := checkPathNoSymlinks(dir, true); err != nil {
		return nil, err
	}
	if dirInfo, err := os.Lstat(dir); err == nil {
		if dirInfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %s", ErrSymlinkRejected, dir)
		}
		if !dirInfo.IsDir() {
			return nil, fmt.Errorf("sessionstore: %s is not a directory", dir)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			if err := os.Chmod(dir, 0o700); err != nil {
				return nil, fmt.Errorf("sessionstore: enforce 0700 on session directory: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("sessionstore: stat session directory: %w", err)
	}
	info, err := os.Lstat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, session.ErrNotFound
		}
		return nil, fmt.Errorf("sessionstore: stat session: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrSymlinkRejected, s.path)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("sessionstore: session path must be a regular file")
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(s.path, 0o600); err != nil {
			return nil, fmt.Errorf("sessionstore: enforce 0600 on existing session: %w", err)
		}
	}

	envelope, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("sessionstore: read session: %w", err)
	}

	plaintext, usedPrev, err := s.decryptEnvelope(envelope)
	if err != nil {
		return nil, err
	}
	if usedPrev {
		if err := s.storeLocked(plaintext); err != nil {
			return nil, fmt.Errorf("sessionstore: rotate session to primary key: %w", err)
		}
	}
	return plaintext, nil
}

// StoreSession encrypts data with AES-256-GCM and persists it atomically.
func (s *FileStore) StoreSession(ctx context.Context, data []byte) error {
	if s == nil {
		return errors.New("sessionstore: nil FileStore")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mux.Lock()
	defer s.mux.Unlock()

	return s.storeLocked(data)
}

func (s *FileStore) storeLocked(plaintext []byte) error {
	dir := filepath.Dir(s.path)
	if err := ensureSecureDir(dir); err != nil {
		return err
	}

	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkRejected, s.path)
		}
		if !info.Mode().IsRegular() {
			return errors.New("sessionstore: target session path is not a regular file")
		}
		if info.Mode().Perm() != 0o600 {
			if err := os.Chmod(s.path, 0o600); err != nil {
				return fmt.Errorf("sessionstore: enforce 0600 on target: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("sessionstore: stat target: %w", err)
	}

	envelope, err := s.encryptEnvelope(plaintext)
	if err != nil {
		return err
	}

	tmpPath, f, err := createExclusiveTemp(dir, filepath.Base(s.path))
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("sessionstore: chmod temp: %w", err)
	}
	if _, err := f.Write(envelope); err != nil {
		return fmt.Errorf("sessionstore: write temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sessionstore: sync temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("sessionstore: close temp: %w", err)
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("sessionstore: rename temp: %w", err)
	}
	cleanup = false

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sessionstore: sync dir: %w", err)
	}
	return nil
}

func (s *FileStore) encryptEnvelope(plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(s.primaryKey[:])
	if err != nil {
		return nil, fmt.Errorf("sessionstore: cipher init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sessionstore: gcm init: %w", err)
	}

	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("sessionstore: nonce generation: %w", err)
	}

	aad := make([]byte, 1+keyIDSize)
	aad[0] = envelopeVersion
	copy(aad[1:], s.primaryID[:])

	out := make([]byte, 0, headerSize+len(plaintext)+gcm.Overhead())
	out = append(out, aad...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, aad)
	return out, nil
}

func (s *FileStore) decryptEnvelope(envelope []byte) ([]byte, bool, error) {
	if len(envelope) < headerSize+16 {
		return nil, false, ErrUnsupportedEnvelope
	}
	if envelope[0] != envelopeVersion {
		return nil, false, ErrUnsupportedEnvelope
	}

	keyID := envelope[1 : 1+keyIDSize]
	nonce := envelope[1+keyIDSize : headerSize]
	ciphertext := envelope[headerSize:]
	aad := envelope[:1+keyIDSize]

	if bytes.Equal(keyID, s.primaryID[:]) {
		pt, err := decryptGCM(s.primaryKey[:], nonce, ciphertext, aad)
		if err != nil {
			return nil, false, ErrSessionDecryptFailed
		}
		return pt, false, nil
	}
	if s.hasPrev && bytes.Equal(keyID, s.prevID[:]) {
		pt, err := decryptGCM(s.prevKey[:], nonce, ciphertext, aad)
		if err != nil {
			return nil, false, ErrSessionDecryptFailed
		}
		return pt, true, nil
	}
	return nil, false, ErrSessionDecryptFailed
}

func decryptGCM(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ciphertext, aad)
}

func computeKeyID(key []byte) [keyIDSize]byte {
	sum := sha256.Sum256(key)
	var id [keyIDSize]byte
	copy(id[:], sum[:keyIDSize])
	return id
}

func checkPathNoSymlinks(p string, allowNotExist bool) error {
	clean := filepath.Clean(p)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return err
	}
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	parts := strings.Split(strings.TrimPrefix(rest, string(filepath.Separator)), string(filepath.Separator))
	cur := vol + string(filepath.Separator)
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) && allowNotExist {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkRejected, cur)
		}
	}
	return nil
}

func checkDirNotSymlink(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkRejected, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("sessionstore: %s is not a directory", dir)
	}
	return nil
}

func checkDirNotSymlinkAndMode(dir string) error {
	if err := checkDirNotSymlink(dir); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("sessionstore: directory %s permissions %#o too permissive (require 0700)", dir, info.Mode().Perm())
	}
	return nil
}

func ensureSecureDir(dir string) error {
	if err := checkPathNoSymlinks(dir, true); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sessionstore: mkdir %q: %w", dir, err)
	}
	if err := checkPathNoSymlinks(dir, false); err != nil {
		return err
	}
	if err := checkDirNotSymlink(dir); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("sessionstore: chmod dir %q: %w", dir, err)
	}
	return nil
}

func createExclusiveTemp(dir, base string) (string, *os.File, error) {
	var rnd [8]byte
	if _, err := io.ReadFull(rand.Reader, rnd[:]); err != nil {
		return "", nil, fmt.Errorf("sessionstore: temp suffix: %w", err)
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%s", base, hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("sessionstore: create temp: %w", err)
	}
	return tmpPath, f, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
