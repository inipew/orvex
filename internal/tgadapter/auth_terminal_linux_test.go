//go:build linux

package tgadapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("unable to open /dev/ptmx in this environment: %v", err)
	}
	n, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = ptmx.Close()
		t.Skipf("TIOCGPTN failed: %v", err)
	}
	unlock := 0
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, unlock); err != nil {
		_ = ptmx.Close()
		t.Skipf("TIOCSPTLCK failed: %v", err)
	}
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR, 0)
	if err != nil {
		_ = ptmx.Close()
		t.Skipf("open pts failed: %v", err)
	}
	t.Cleanup(func() {
		_ = pts.Close()
		_ = ptmx.Close()
	})
	return ptmx, pts
}

func TestTerminalInputLinuxPTYReadSecretAndCancel(t *testing.T) {
	master, slave := openTestPTY(t)
	var out bytes.Buffer
	ti, err := NewTerminalInput(int(slave.Fd()), &out)
	if err != nil {
		t.Fatalf("NewTerminalInput(pty): %v", err)
	}

	// 1. Non-secret read.
	if _, err := master.WriteString("12345\n"); err != nil {
		t.Fatalf("write master: %v", err)
	}
	line, err := ti.ReadLine(context.Background(), "Code: ", false)
	if err != nil || line != "12345" {
		t.Fatalf("ReadLine(plain) = (%q, %v), want (%q, nil)", line, err, "12345")
	}

	// 2. Secret read disables ECHO during read and restores ECHO on return.
	if _, err := master.WriteString("s3cr3t\n"); err != nil {
		t.Fatalf("write master secret: %v", err)
	}
	sec, err := ti.ReadLine(context.Background(), "Pass: ", true)
	if err != nil || sec != "s3cr3t" {
		t.Fatalf("ReadLine(secret) = (%q, %v), want (%q, nil)", sec, err, "s3cr3t")
	}
	attrs, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS after secret read: %v", err)
	}
	if attrs.Lflag&unix.ECHO == 0 {
		t.Fatal("expected ECHO to be restored after secret ReadLine")
	}

	// 3. Cancellation while waiting for secret input aborts promptly, restores ECHO,
	// and leaves no extra blocked goroutine.
	beforeG := runtime.NumGoroutine()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = ti.ReadLine(ctx, "Pass: ", true)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled ReadLine = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("canceled ReadLine took too long: %v", elapsed)
	}
	attrs, err = unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS after cancel: %v", err)
	}
	if attrs.Lflag&unix.ECHO == 0 {
		t.Fatal("expected ECHO to be restored after canceled secret ReadLine")
	}
	if afterG := runtime.NumGoroutine(); afterG > beforeG {
		t.Fatalf("goroutine count increased from %d to %d after canceled ReadLine", beforeG, afterG)
	}
}
