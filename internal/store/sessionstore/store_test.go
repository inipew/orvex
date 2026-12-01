package sessionstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gotd/td/session"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, keySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return k
}

func writeKeyFile(t *testing.T, dir, name string, key []byte, mode os.FileMode) string {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(hex.EncodeToString(key)), mode); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return p
}

func TestFileStoreRoundTripAndPermissions(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	sessDir := filepath.Join(base, "sessions")
	sessPath := filepath.Join(sessDir, "user.session")
	k1 := randomKey(t)

	st, err := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: k1})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	if _, err := st.LoadSession(ctx); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on fresh store, got %v", err)
	}

	want := []byte(`{"Version":1,"Data":{"DC":2,"AuthKey":"AQID"}}`)
	if err := st.StoreSession(ctx, want); err != nil {
		t.Fatalf("StoreSession: %v", err)
	}

	// Verify directory 0700 and file 0600.
	dInfo, err := os.Stat(sessDir)
	if err != nil || dInfo.Mode().Perm() != 0o700 {
		t.Fatalf("session dir perm = %#o, want 0700 (err=%v)", dInfo.Mode().Perm(), err)
	}
	fInfo, err := os.Stat(sessPath)
	if err != nil || fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("session file perm = %#o, want 0600 (err=%v)", fInfo.Mode().Perm(), err)
	}

	// Verify file on disk is encrypted, not plaintext.
	raw, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte("AuthKey")) {
		t.Fatal("session file on disk contains plaintext")
	}

	got, err := st.LoadSession(ctx)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("LoadSession got %q, want %q", got, want)
	}

	// Loosen permissions on existing file and verify LoadSession corrects to 0600.
	if err := os.Chmod(sessPath, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if _, err := st.LoadSession(ctx); err != nil {
		t.Fatalf("LoadSession after chmod: %v", err)
	}
	fInfo, _ = os.Stat(sessPath)
	if fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected LoadSession to enforce 0600, got %#o", fInfo.Mode().Perm())
	}
}

func TestFileStoreTamperWrongKeyAndUnsupportedVersion(t *testing.T) {
	ctx := context.Background()
	sessPath := filepath.Join(t.TempDir(), "s.session")
	k1 := randomKey(t)
	k2 := randomKey(t)

	st1, _ := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: k1})
	if err := st1.StoreSession(ctx, []byte("secret-session")); err != nil {
		t.Fatalf("StoreSession: %v", err)
	}

	// Wrong key rejected.
	st2, _ := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: k2})
	if _, err := st2.LoadSession(ctx); !errors.Is(err, ErrSessionDecryptFailed) {
		t.Fatalf("expected ErrSessionDecryptFailed for wrong key, got %v", err)
	}

	// Tampered ciphertext rejected.
	raw, _ := os.ReadFile(sessPath)
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 0xff
	_ = os.WriteFile(sessPath, tampered, 0o600)
	if _, err := st1.LoadSession(ctx); !errors.Is(err, ErrSessionDecryptFailed) {
		t.Fatalf("expected ErrSessionDecryptFailed for tampered ciphertext, got %v", err)
	}

	// Unsupported version rejected.
	badVer := append([]byte(nil), raw...)
	badVer[0] = 0x99
	_ = os.WriteFile(sessPath, badVer, 0o600)
	if _, err := st1.LoadSession(ctx); !errors.Is(err, ErrUnsupportedEnvelope) {
		t.Fatalf("expected ErrUnsupportedEnvelope, got %v", err)
	}
}

func TestFileStoreKeyRotationFromEnv(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "keys")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sessPath := filepath.Join(dir, "sess", "bot.session")

	kOld := randomKey(t)
	kNew := randomKey(t)
	oldKeyFile := writeKeyFile(t, keyDir, "old.key", kOld, 0o600)
	newKeyFile := writeKeyFile(t, keyDir, "new.key", kNew, 0o600)

	// Store under old key.
	stOld, err := NewFileStoreFromEnv(sessPath, func(k string) (string, bool) {
		if k == EnvSessionKeyFile {
			return oldKeyFile, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("NewFileStoreFromEnv(old): %v", err)
	}
	payload := []byte("session-rotation-payload")
	if err := stOld.StoreSession(ctx, payload); err != nil {
		t.Fatalf("StoreSession(old): %v", err)
	}

	// Rotate using ORVEX_SESSION_KEY_FILE=new and ORVEX_SESSION_PREV_KEY_FILE=old.
	stRot, err := NewFileStoreFromEnv(sessPath, func(k string) (string, bool) {
		switch k {
		case EnvSessionKeyFile:
			return newKeyFile, true
		case EnvSessionPrevKeyFile:
			return oldKeyFile, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("NewFileStoreFromEnv(rot): %v", err)
	}
	got, err := stRot.LoadSession(ctx)
	if err != nil {
		t.Fatalf("LoadSession(rot): %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("rotated payload mismatch: got %q, want %q", got, payload)
	}

	// Now loading with ONLY the new key must succeed (file was re-encrypted).
	stNewOnly, _ := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: kNew})
	got2, err := stNewOnly.LoadSession(ctx)
	if err != nil || !bytes.Equal(got2, payload) {
		t.Fatalf("LoadSession(newOnly) = (%q, %v), want (%q, nil)", got2, err, payload)
	}
}

func TestFileStoreRejectsSymlinksAndPermissiveKeyFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	k1 := randomKey(t)

	// Symlink session file rejected.
	realFile := filepath.Join(dir, "real.session")
	_ = os.WriteFile(realFile, []byte("x"), 0o600)
	symFile := filepath.Join(dir, "link.session")
	if err := os.Symlink(realFile, symFile); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	st, _ := NewFileStore(Options{SessionPath: symFile, PrimaryKey: k1})
	if err := st.StoreSession(ctx, []byte("data")); !errors.Is(err, ErrSymlinkRejected) {
		t.Fatalf("expected ErrSymlinkRejected on StoreSession, got %v", err)
	}
	if _, err := st.LoadSession(ctx); !errors.Is(err, ErrSymlinkRejected) {
		t.Fatalf("expected ErrSymlinkRejected on LoadSession, got %v", err)
	}

	// Permissive keyfile (0644) rejected.
	keyDir := filepath.Join(dir, "kdir")
	_ = os.MkdirAll(keyDir, 0o700)
	badKey := writeKeyFile(t, keyDir, "bad.key", k1, 0o644)
	if _, err := LoadKeyFromFile(badKey); err == nil {
		t.Fatal("expected error for 0644 key file, got nil")
	}

	// Symlink keyfile rejected.
	goodKey := writeKeyFile(t, keyDir, "good.key", k1, 0o600)
	symKey := filepath.Join(keyDir, "sym.key")
	if err := os.Symlink(goodKey, symKey); err == nil {
		if _, err := LoadKeyFromFile(symKey); !errors.Is(err, ErrSymlinkRejected) {
			t.Fatalf("expected ErrSymlinkRejected for key symlink, got %v", err)
		}
	}

	// Symlink session directory rejected.
	realSessDir := filepath.Join(dir, "real_sess_dir")
	_ = os.MkdirAll(realSessDir, 0o700)
	symSessDir := filepath.Join(dir, "sym_sess_dir")
	if err := os.Symlink(realSessDir, symSessDir); err == nil {
		stDir, _ := NewFileStore(Options{SessionPath: filepath.Join(symSessDir, "u.session"), PrimaryKey: k1})
		if _, err := stDir.LoadSession(ctx); !errors.Is(err, ErrSymlinkRejected) {
			t.Fatalf("expected ErrSymlinkRejected for symlink session dir, got %v", err)
		}
		if err := stDir.StoreSession(ctx, []byte("x")); !errors.Is(err, ErrSymlinkRejected) {
			t.Fatalf("expected ErrSymlinkRejected on StoreSession in symlink dir, got %v", err)
		}
	}

	// Parent path containing a symlink rejected.
	parentSym := filepath.Join(dir, "parent_sym")
	if err := os.Symlink(realSessDir, parentSym); err == nil {
		stParent, _ := NewFileStore(Options{SessionPath: filepath.Join(parentSym, "nested", "u.session"), PrimaryKey: k1})
		if _, err := stParent.LoadSession(ctx); !errors.Is(err, ErrSymlinkRejected) {
			t.Fatalf("expected ErrSymlinkRejected for symlink in parent path, got %v", err)
		}
	}
}

func TestFileStoreLoadEnforcesDirPermissions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sess_0755")
	sessPath := filepath.Join(sessDir, "user.session")
	k1 := randomKey(t)

	st, _ := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: k1})
	if err := st.StoreSession(ctx, []byte("data-0700")); err != nil {
		t.Fatalf("StoreSession: %v", err)
	}

	// Loosen session directory to 0755; LoadSession must enforce 0700.
	if err := os.Chmod(sessDir, 0o755); err != nil {
		t.Fatalf("Chmod dir: %v", err)
	}
	got, err := st.LoadSession(ctx)
	if err != nil || string(got) != "data-0700" {
		t.Fatalf("LoadSession = (%q, %v), want ('data-0700', nil)", got, err)
	}
	dInfo, err := os.Stat(sessDir)
	if err != nil || dInfo.Mode().Perm() != 0o700 {
		t.Fatalf("expected LoadSession to enforce 0700 on session dir, got %#o (err=%v)", dInfo.Mode().Perm(), err)
	}
}

func TestFileStoreConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	sessPath := filepath.Join(t.TempDir(), "concurrent.session")
	st, _ := NewFileStore(Options{SessionPath: sessPath, PrimaryKey: randomKey(t)})
	if err := st.StoreSession(ctx, []byte("initial")); err != nil {
		t.Fatalf("initial StoreSession: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := st.StoreSession(ctx, []byte("concurrent-data")); err != nil {
				t.Errorf("StoreSession: %v", err)
			}
			if _, err := st.LoadSession(ctx); err != nil {
				t.Errorf("LoadSession: %v", err)
			}
		}()
	}
	wg.Wait()
}
