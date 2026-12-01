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

type failOnSecondWrite struct {
	fail bool
	err  error
}

func (w *failOnSecondWrite) Write(p []byte) (int, error) {
	if w.fail {
		return 0, w.err
	}
	return len(p), nil
}

func TestTerminalInputSecretRestoreAndNewlineErrorsPropagated(t *testing.T) {
	readSecretLine := func(buf []byte, ops *linuxTermOps) {
		idx := 0
		ops.poll = func(fds []unix.PollFd, _ int) (int, error) {
			fds[0].Revents = unix.POLLIN
			return 1, nil
		}
		ops.read = func(_ int, p []byte) (int, error) {
			p[0] = buf[idx]
			idx++
			return 1, nil
		}
	}

	t.Run("termios restore failure is propagated", func(t *testing.T) {
		restoreErr := errors.New("restore failed")
		setCalls := 0
		var out bytes.Buffer
		ops := linuxTermOps{
			getTermios: func(int) (*unix.Termios, error) {
				return &unix.Termios{Lflag: unix.ECHO}, nil
			},
			setTermios: func(int, *unix.Termios) error {
				setCalls++
				if setCalls == 2 {
					return restoreErr
				}
				return nil
			},
		}
		readSecretLine([]byte("secret\n"), &ops)

		ti := &TerminalInput{fd: 0, out: &out, ops: ops}
		got, err := ti.ReadLine(context.Background(), "Pass: ", true)
		if !errors.Is(err, restoreErr) || got != "" {
			t.Fatalf("ReadLine = (%q, %v), want empty string and %v", got, err, restoreErr)
		}
	})

	t.Run("newline write failure after secret read is propagated", func(t *testing.T) {
		writeErr := errors.New("newline write failed")
		w := &failOnSecondWrite{err: writeErr}
		ops := linuxTermOps{
			getTermios: func(int) (*unix.Termios, error) {
				return &unix.Termios{Lflag: unix.ECHO}, nil
			},
			setTermios: func(int, *unix.Termios) error {
				return nil
			},
		}
		idx := 0
		data := []byte("secret\n")
		ops.poll = func(fds []unix.PollFd, _ int) (int, error) {
			fds[0].Revents = unix.POLLIN
			return 1, nil
		}
		ops.read = func(_ int, p []byte) (int, error) {
			p[0] = data[idx]
			idx++
			if idx == len(data) {
				w.fail = true
			}
			return 1, nil
		}

		ti := &TerminalInput{fd: 0, out: w, ops: ops}
		got, err := ti.ReadLine(context.Background(), "Pass: ", true)
		if !errors.Is(err, writeErr) || got != "" {
			t.Fatalf("ReadLine = (%q, %v), want empty string and %v", got, err, writeErr)
		}
	})
}
